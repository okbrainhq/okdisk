package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"okdisk/testing/cmd/internal/davbench"
)

const (
	writeFolder = "Write bench"
	batchSize   = 32 // At most 65 requests/connection (native closes at 100).
)

var writeCases = []string{"put-create", "put-replace", "finder-save"}

func payload(caseName string, index int) []byte {
	return davbench.Blob(fmt.Sprintf("okdisk-dav-write-v1:%s:%d", caseName, index), davbench.MiB)
}

func filename(caseName string, index int) string {
	return fmt.Sprintf("%s-%04d.bin", caseName, index)
}

func prepare(fixture *davbench.Fixture, count int) error {
	if _, err := fixture.Core("folder-create", fixture.DirID, writeFolder); err != nil {
		return err
	}
	seed := filepath.Join(fixture.Root, "old.bin")
	if err := os.WriteFile(seed, payload("seed", 0), 0o600); err != nil {
		return err
	}
	for _, caseName := range writeCases[1:] {
		for i := 0; i < count; i++ {
			if _, err := fixture.Core("put", fixture.DirID, writeFolder+"/"+filename(caseName, i), seed); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeSample(conn *davbench.Conn, port int, caseName string, index int) (float64, error) {
	name := filename(caseName, index)
	dest := davbench.TargetURL(false, davbench.Dir, writeFolder, name)
	body := payload(caseName, index)

	if caseName != "finder-save" {
		reply, err := conn.Do("PUT", dest, body, nil, 4*davbench.MiB)
		if err != nil {
			return 0, err
		}
		want := 204
		if caseName == "put-create" {
			want = 201
		}
		if err := davbench.ExpectStatus(reply, want); err != nil {
			return 0, err
		}
		if reply.WillClose {
			return 0, fmt.Errorf("server closed connection after %s", caseName)
		}
		return reply.TotalMS, nil
	}

	temp := davbench.TargetURL(false, davbench.Dir, writeFolder, fmt.Sprintf(".%s temporary", name))
	hdrs := map[string]string{
		"Destination": fmt.Sprintf("http://%s:%d%s", davbench.Host, port, dest),
		"Overwrite":   "T",
	}
	started := time.Now()
	put, err := conn.Do("PUT", temp, body, nil, 4*davbench.MiB)
	if err != nil {
		return 0, err
	}
	if put.WillClose {
		return 0, fmt.Errorf("server closed connection between Finder requests")
	}
	move, err := conn.Do("MOVE", temp, nil, hdrs, 4*davbench.MiB)
	if err != nil {
		return 0, err
	}
	elapsed := float64(time.Since(started).Nanoseconds()) / 1e6
	if err := davbench.ExpectStatus(put, 201); err != nil {
		return 0, err
	}
	if err := davbench.ExpectStatus(move, 204); err != nil {
		return 0, err
	}
	if move.WillClose {
		return 0, fmt.Errorf("server closed connection after MOVE")
	}
	return elapsed, nil
}

func measure(port, count, warmups int, sample func(conn *davbench.Conn, index int) (float64, error)) (float64, error) {
	times := make([]float64, 0, count-warmups)
	for start := 0; start < count; start += batchSize {
		conn, err := davbench.Dial(port, 30*time.Second)
		if err != nil {
			return 0, err
		}
		probe, err := conn.Do("OPTIONS", "/", nil, nil, 4*davbench.MiB)
		if err != nil {
			conn.Close()
			return 0, err
		}
		if err := davbench.ExpectStatus(probe, 200, 204); err != nil {
			conn.Close()
			return 0, err
		}
		if !probe.HTTP11 || probe.WillClose {
			conn.Close()
			return 0, fmt.Errorf("need persistent HTTP/1.1 connection")
		}
		end := min(start+batchSize, count)
		for idx := start; idx < end; idx++ {
			elapsed, err := sample(conn, idx)
			if err != nil {
				conn.Close()
				return 0, err
			}
			if idx >= warmups {
				times = append(times, elapsed)
			}
		}
		conn.Close()
	}
	return davbench.Median(times), nil
}

func verifyWrites(fixture *davbench.Fixture, port, count int) error {
	outPath := filepath.Join(fixture.Root, "verify.out")
	for _, caseName := range writeCases {
		for start := 0; start < count; start += batchSize {
			conn, err := davbench.Dial(port, 30*time.Second)
			if err != nil {
				return err
			}
			end := min(start+batchSize, count)
			for idx := start; idx < end; idx++ {
				name := filename(caseName, idx)
				expected := payload(caseName, idx)
				dest := davbench.TargetURL(false, davbench.Dir, writeFolder, name)

				reply, err := conn.Do("GET", dest, nil, nil, 4*davbench.MiB)
				if err != nil {
					conn.Close()
					return err
				}
				if err := davbench.ExpectStatus(reply, 200); err != nil {
					conn.Close()
					return err
				}
				if !bytes.Equal(reply.Body, expected) {
					conn.Close()
					return fmt.Errorf("HTTP bytes mismatch: %s", dest)
				}
				if caseName == "finder-save" {
					temp := davbench.TargetURL(false, davbench.Dir, writeFolder, fmt.Sprintf(".%s temporary", name))
					tr, err := conn.Do("GET", temp, nil, nil, 4*davbench.MiB)
					if err != nil {
						conn.Close()
						return err
					}
					if err := davbench.ExpectStatus(tr, 404); err != nil {
						conn.Close()
						return err
					}
				}

				if _, err := fixture.Core("get", fixture.DirID, writeFolder+"/"+name, outPath); err != nil {
					conn.Close()
					return err
				}
				coreData, err := os.ReadFile(outPath)
				if err != nil {
					conn.Close()
					return err
				}
				_ = os.Remove(outPath)
				if !bytes.Equal(coreData, expected) {
					conn.Close()
					return fmt.Errorf("core bytes mismatch: %s", dest)
				}

				sha := davbench.SHA256Hex(expected)
				for replica := 0; replica < 2; replica++ {
					obj := filepath.Join(fixture.Root, fmt.Sprintf("replica-%d", replica), "objects", sha[:2], sha)
					repData, err := os.ReadFile(obj)
					if err != nil || !bytes.Equal(repData, expected) {
						conn.Close()
						return fmt.Errorf("replica %d bytes mismatch: %s (err=%v)", replica, dest, err)
					}
				}
			}
			conn.Close()
		}
	}
	return nil
}

func run() error {
	cliFlag := flag.String("cli", davbench.DefaultCLI(), "path to okdiskctl")
	nativeFlag := flag.String("native", davbench.DefaultDAV(), "path to okdisk-dav")
	entriesFlag := flag.Int("entries", 48, "small files; three other children are added (16-512)")
	mediaMiBFlag := flag.Int("media-mib", 32, "WAV size, including header (32-96 MiB)")
	trialsFlag := flag.Int("trials", 11, "measured samples per workload")
	warmupsFlag := flag.Int("warmups", 3, "excluded samples per workload")
	flag.Parse()

	if *entriesFlag < 16 || *entriesFlag > 512 || *mediaMiBFlag < 32 || *mediaMiBFlag > 96 {
		return fmt.Errorf("need 16-512 --entries and 32-96 --media-mib")
	}
	if *trialsFlag < 1 || *warmupsFlag < 0 {
		return fmt.Errorf("--trials must be positive and --warmups nonnegative")
	}
	cliBin, err := davbench.RequireExecutable(*cliFlag)
	if err != nil {
		return err
	}
	nativeBin, err := davbench.RequireExecutable(*nativeFlag)
	if err != nil {
		return err
	}

	fmt.Printf("%s/%s / %s; persistent loopback HTTP/1.1; %d samples + %d warmups per workload\n",
		runtime.GOOS, runtime.GOARCH, runtime.Version(), *trialsFlag, *warmupsFlag)
	fmt.Printf("Fixture: two replicas, %d listing hrefs, %d MiB indexed media / 4 KiB range, 1 MiB per PUT\n",
		*entriesFlag+4, *mediaMiBFlag)
	fmt.Printf("%-8s %-14s %9s\n", "backend", "workload", "p50_ms")

	tmpDir, err := os.MkdirTemp("", "okd-dav-write-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	fixture, err := davbench.NewFixture(tmpDir, cliBin, *entriesFlag, *mediaMiBFlag)
	if err != nil {
		return err
	}
	count := *warmupsFlag + *trialsFlag
	if err := prepare(fixture, count); err != nil {
		return err
	}
	span, err := fixture.Span(davbench.CrossStart, davbench.CrossEnd)
	if err != nil {
		return err
	}

	srv, err := davbench.StartServer(nativeBin, fixture.Root, fixture.State, davbench.ServerOpts{
		Label:    "native-writable",
		Writable: true,
	})
	if err != nil {
		return err
	}
	defer srv.Stop()

	type row struct {
		name string
		p50  float64
	}
	var results []row

	for _, caseName := range writeCases {
		cn := caseName
		p50, err := measure(srv.Port, count, *warmupsFlag, func(conn *davbench.Conn, idx int) (float64, error) {
			return writeSample(conn, srv.Port, cn, idx)
		})
		if err != nil {
			return fmt.Errorf("%s: %w", cn, err)
		}
		results = append(results, row{cn, p50})
	}

	listP50, err := measure(srv.Port, count, *warmupsFlag, func(conn *davbench.Conn, _ int) (float64, error) {
		reply, err := conn.Propfind(davbench.FolderURL, "1", nil)
		if err != nil {
			return 0, err
		}
		if reply.WillClose {
			return 0, fmt.Errorf("server closed connection after PROPFIND")
		}
		if _, err := davbench.VerifyListing(reply, fixture.FolderListing); err != nil {
			return 0, err
		}
		return reply.TotalMS, nil
	})
	if err != nil {
		return fmt.Errorf("list-depth1: %w", err)
	}
	results = append(results, row{"list-depth1", listP50})

	rangeHdr := fmt.Sprintf("bytes=%d-%d", davbench.CrossStart, davbench.CrossEnd)
	rangeP50, err := measure(srv.Port, count, *warmupsFlag, func(conn *davbench.Conn, _ int) (float64, error) {
		reply, err := conn.Do("GET", davbench.MediaURL, nil, map[string]string{"Range": rangeHdr}, 4*davbench.MiB)
		if err != nil {
			return 0, err
		}
		if reply.WillClose {
			return 0, fmt.Errorf("server closed connection after range GET")
		}
		if err := davbench.VerifyRange(reply, fixture, davbench.CrossStart, davbench.CrossEnd, span); err != nil {
			return 0, err
		}
		return reply.TotalMS, nil
	})
	if err != nil {
		return fmt.Errorf("range-4k: %w", err)
	}
	results = append(results, row{"range-4k", rangeP50})

	if err := verifyWrites(fixture, srv.Port, count); err != nil {
		return fmt.Errorf("verifyWrites: %w", err)
	}
	for _, r := range results {
		fmt.Printf("%-8s %-14s %9.3f\n", "native", r.name, r.p50)
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
