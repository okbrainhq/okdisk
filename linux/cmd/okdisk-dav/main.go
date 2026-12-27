package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"okdisk/dav"
)

const (
	defaultMaxBytes = uint64(1) << 30
	drainTimeout    = 5 * time.Second
)

func usage() {
	fmt.Fprint(os.Stderr,
		"usage: okdisk-dav --state PATH [--ctl PATH] [--max-bytes N] [--writable]\n"+
			"       [--host IP --port PORT | --listen-fd N --control-fd M]\n")
	os.Exit(2)
}

func resolveCtl(configured string) error {
	target := configured
	if target == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		realExe, err := filepath.EvalSymlinks(exe)
		if err != nil {
			return err
		}
		target = filepath.Join(filepath.Dir(realExe), "okdiskctl")
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	st, err := os.Stat(realTarget)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || (st.Mode().Perm()&0o111) == 0 {
		return fmt.Errorf("not executable: %s", realTarget)
	}
	return nil
}

func describeListener(addr net.Addr) (host string, port int, loopback bool, ipv6 bool, err error) {
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		return "", 0, false, false, fmt.Errorf("listener is not TCP")
	}
	ip, ok := netip.AddrFromSlice(tcpAddr.IP)
	if !ok {
		return "", 0, false, false, fmt.Errorf("invalid listener IP")
	}
	ip = ip.Unmap()
	if ip.IsUnspecified() {
		return "", 0, false, false, fmt.Errorf("wildcard bind is refused")
	}
	return ip.String(), tcpAddr.Port, ip.IsLoopback(), ip.Is6(), nil
}

func main() {
	var (
		state     string
		host      = "127.0.0.1"
		ctl       string
		port      = uint64(8773)
		maxBytes  = defaultMaxBytes
		writable  = false
		listenFD  = -1
		controlFD = -1
		seen      = 0
	)

	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		opt := args[i]
		var bit int
		if opt == "--writable" {
			bit = 16
			writable = true
		} else {
			if i+1 >= len(args) {
				usage()
			}
			i++
			val := args[i]
			switch opt {
			case "--state":
				bit = 1
				state = val
			case "--host":
				bit = 2
				host = val
			case "--port":
				bit = 4
				v, ok := dav.ParseStrictUint64(val, 65535)
				if !ok {
					usage()
				}
				port = v
			case "--max-bytes":
				bit = 8
				v, ok := dav.ParseStrictUint64(val, (uint64(1)<<63)-1)
				if !ok || v == 0 {
					usage()
				}
				maxBytes = v
			case "--ctl":
				bit = 32
				if val == "" {
					usage()
				}
				ctl = val
			case "--listen-fd":
				bit = 64
				v, ok := dav.ParseStrictUint64(val, 1<<30)
				if !ok || v < 3 {
					usage()
				}
				listenFD = int(v)
			case "--control-fd":
				bit = 128
				v, ok := dav.ParseStrictUint64(val, 1<<30)
				if !ok || v < 3 {
					usage()
				}
				controlFD = int(v)
			default:
				usage()
			}
		}
		if (seen & bit) != 0 {
			usage()
		}
		seen |= bit
	}

	managed := listenFD >= 0 || controlFD >= 0
	if state == "" || (listenFD >= 0) != (controlFD >= 0) || (managed && (listenFD == controlFD || (seen&6) != 0)) {
		usage()
	}

	syscall.Umask(0o077)

	if st, err := os.Lstat(state); err != nil || !st.IsDir() {
		fmt.Fprintf(os.Stderr, "DAV invalid state directory: %s\n", state)
		os.Exit(1)
	}
	realState, err := filepath.EvalSymlinks(state)
	if err != nil {
		fmt.Fprintf(os.Stderr, "DAV state path: %v\n", err)
		os.Exit(1)
	}
	if err := resolveCtl(ctl); err != nil {
		fmt.Fprintf(os.Stderr, "DAV okdiskctl path: %v\n", err)
		os.Exit(1)
	}

	var ln net.Listener
	var ctrlConn net.Conn

	if managed {
		if err := dav.ValidateInheritedFDs(listenFD, controlFD); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		lf := os.NewFile(uintptr(listenFD), "listen")
		ln, err = net.FileListener(lf)
		_ = lf.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "DAV inherited sockets: %v\n", err)
			os.Exit(1)
		}
		cf := os.NewFile(uintptr(controlFD), "control")
		ctrlConn, err = net.FileConn(cf)
		_ = cf.Close()
		if err != nil {
			_ = ln.Close()
			fmt.Fprintf(os.Stderr, "DAV inherited sockets: %v\n", err)
			os.Exit(1)
		}
	} else {
		ip, err := netip.ParseAddr(host)
		if err != nil || ip.IsUnspecified() || ip.Is4In6() {
			usage()
		}
		network := "tcp4"
		if ip.Is6() {
			network = "tcp6"
		}
		addrStr := net.JoinHostPort(ip.String(), strconv.FormatUint(port, 10))
		ln, err = net.Listen(network, addrStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "DAV bind: %v\n", err)
			os.Exit(1)
		}
	}

	actualHost, actualPort, loopback, ipv6, err := describeListener(ln.Addr())
	if err != nil {
		_ = ln.Close()
		if ctrlConn != nil {
			_ = ctrlConn.Close()
		}
		fmt.Fprintf(os.Stderr, "DAV listener address: %v\n", err)
		os.Exit(1)
	}

	davSrv, err := dav.NewServer(realState, loopback, maxBytes, writable)
	if err != nil {
		_ = ln.Close()
		if ctrlConn != nil {
			_ = ctrlConn.Close()
		}
		fmt.Fprintf(os.Stderr, "DAV init: %v\n", err)
		os.Exit(1)
	}

	if err := davSrv.CheckCatalog(); err != nil {
		fmt.Fprintf(os.Stderr, "DAV store initialization failed: %v\n", err)
		_ = ln.Close()
		if ctrlConn != nil {
			_ = ctrlConn.Close()
		}
		davSrv.Cleanup()
		os.Exit(1)
	}

	httpSrv := &http.Server{
		Handler:           davSrv,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 * 1024,
	}

	stopCh := make(chan struct{}, 2)
	ackDrain := false

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		select {
		case stopCh <- struct{}{}:
		default:
		}
	}()

	serveErr := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if err != nil && err != http.ErrServerClosed {
			serveErr <- err
		} else {
			serveErr <- nil
		}
	}()

	if ctrlConn != nil {
		if _, err := ctrlConn.Write([]byte{'!'}); err != nil {
			davSrv.BeginDrain()
			_ = httpSrv.Close()
			_ = ctrlConn.Close()
			davSrv.Cleanup()
			os.Exit(1)
		}
		go func() {
			var b [1]byte
			for {
				n, err := ctrlConn.Read(b[:])
				if n == 0 || err != nil {
					if err != nil && err != io.EOF {
						// Controller vanished
					}
					select {
					case stopCh <- struct{}{}:
					default:
					}
					return
				}
				switch b[0] {
				case 'R':
					davSrv.SetWritable(false)
					if _, werr := ctrlConn.Write([]byte{'='}); werr != nil {
						select {
						case stopCh <- struct{}{}:
						default:
						}
						return
					}
				case 'W':
					davSrv.SetWritable(true)
					if _, werr := ctrlConn.Write([]byte{'='}); werr != nil {
						select {
						case stopCh <- struct{}{}:
						default:
						}
						return
					}
				case 'D':
					ackDrain = true
					select {
					case stopCh <- struct{}{}:
					default:
					}
					return
				default:
					fmt.Fprintln(os.Stderr, "invalid DAV control byte")
					select {
					case stopCh <- struct{}{}:
					default:
					}
					return
				}
			}
		}()
	}

	if ipv6 {
		fmt.Fprintf(os.Stderr, "DAV listening on [%s]:%d\n", actualHost, actualPort)
	} else {
		fmt.Fprintf(os.Stderr, "DAV listening on %s:%d\n", actualHost, actualPort)
	}

	var exitCode int
	select {
	case <-stopCh:
	case err := <-serveErr:
		if err != nil {
			fmt.Fprintf(os.Stderr, "DAV serve error: %v\n", err)
			exitCode = 1
		}
	}

	davSrv.BeginDrain()
	_ = ln.Close()
	if ctrlConn != nil {
		if ackDrain {
			_, _ = ctrlConn.Write([]byte{'='})
		}
		_ = ctrlConn.Close()
	}

	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	_ = httpSrv.Shutdown(ctx)
	cancel()

	davSrv.Cleanup()
	os.Exit(exitCode)
}
