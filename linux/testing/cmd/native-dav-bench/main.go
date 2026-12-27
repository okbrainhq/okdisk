package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"time"

	"okdisk/testing/cmd/internal/davbench"
)

type sampleFn func(conn *davbench.Conn) (*davbench.Reply, int, error)

type workload struct {
	name string
	run  sampleFn
}

func makeSpans(fixture *davbench.Fixture) ([]workload, error) {
	defs := []struct {
		name  string
		first int64
		last  int64
	}{
		{"range-cross", davbench.CrossStart, davbench.CrossEnd},
		{"range-tail", fixture.Size - 4096, fixture.Size - 1},
	}
	out := make([]workload, 0, len(defs))
	for _, d := range defs {
		expected, err := fixture.Span(d.first, d.last)
		if err != nil {
			return nil, err
		}
		first, last := d.first, d.last
		hdr := fmt.Sprintf("bytes=%d-%d", first, last)
		out = append(out, workload{
			name: d.name,
			run: func(conn *davbench.Conn) (*davbench.Reply, int, error) {
				reply, err := conn.Do("GET", davbench.MediaURL, nil, map[string]string{"Range": hdr}, 4*davbench.MiB)
				if err != nil {
					return nil, -1, err
				}
				if err := davbench.VerifyRange(reply, fixture, first, last, expected); err != nil {
					return nil, -1, err
				}
				return reply, -1, nil
			},
		})
	}
	return out, nil
}

func timedTrials(fixture *davbench.Fixture, nativeBin string, trials, warmups int) error {
	spans, err := makeSpans(fixture)
	if err != nil {
		return err
	}
	cases := append([]workload{{
		name: "list-depth1",
		run: func(conn *davbench.Conn) (*davbench.Reply, int, error) {
			reply, err := conn.Propfind(davbench.FolderURL, "1", nil)
			if err != nil {
				return nil, -1, err
			}
			count, err := davbench.VerifyListing(reply, fixture.FolderListing)
			if err != nil {
				return nil, -1, err
			}
			return reply, count, nil
		},
	}}, spans...)

	fmt.Printf("%-14s %-8s %18s %12s %6s %11s\n",
		"workload", "backend", "body_first_p50_ms", "total_p50_ms", "hrefs", "body_bytes")

	srv, err := davbench.StartServer(nativeBin, fixture.Root, fixture.State, davbench.ServerOpts{Label: "native"})
	if err != nil {
		return err
	}
	defer srv.Stop()

	for _, c := range cases {
		firsts := make([]float64, 0, trials)
		totals := make([]float64, 0, trials)
		var expectedCount, expectedSize int
		haveRef := false

		for trial := 0; trial < warmups+trials; trial++ {
			conn, err := davbench.Dial(srv.Port, 30*time.Second)
			if err != nil {
				return err
			}
			reply, count, err := c.run(conn)
			conn.Close()
			if err != nil {
				return fmt.Errorf("%s trial %d: %w", c.name, trial, err)
			}
			if trial >= warmups {
				if !haveRef {
					expectedCount = count
					expectedSize = len(reply.Body)
					haveRef = true
				} else if count != expectedCount || len(reply.Body) != expectedSize {
					return fmt.Errorf("inconsistent samples for %s: count=%d/%d size=%d/%d",
						c.name, count, expectedCount, len(reply.Body), expectedSize)
				}
				firsts = append(firsts, reply.FirstMS)
				totals = append(totals, reply.TotalMS)
			}
		}

		hrefStr := "-"
		if expectedCount >= 0 {
			hrefStr = strconv.Itoa(expectedCount)
		}
		fmt.Printf("%-14s %-8s %18.3f %12.3f %6s %11d\n",
			c.name, "native", davbench.Median(firsts), davbench.Median(totals), hrefStr, expectedSize)
	}
	return nil
}

func nativeEvidence(fixture *davbench.Fixture, nativeBin string) error {
	const capBytes = int64(1 * davbench.MiB)
	srv, err := davbench.StartServer(nativeBin, fixture.Root, fixture.State, davbench.ServerOpts{
		Label:    "native-cap-evidence",
		MaxBytes: capBytes,
	})
	if err != nil {
		return err
	}
	defer srv.Stop()

	conn, err := davbench.Dial(srv.Port, 30*time.Second)
	if err != nil {
		return err
	}
	head, err := conn.Do("HEAD", davbench.MediaURL, nil, nil, 4*davbench.MiB)
	conn.Close()
	if err != nil {
		return err
	}
	if err := davbench.ExpectStatus(head, 200); err != nil {
		return err
	}
	if head.Header("Content-Length") != strconv.FormatInt(fixture.Size, 10) || len(head.Body) != 0 {
		return fmt.Errorf("cap affected HEAD: cl=%q body=%d", head.Header("Content-Length"), len(head.Body))
	}

	conn, err = davbench.Dial(srv.Port, 30*time.Second)
	if err != nil {
		return err
	}
	full, err := conn.Do("GET", davbench.MediaURL, nil, nil, 4*davbench.MiB)
	conn.Close()
	if err != nil {
		return err
	}
	if err := davbench.ExpectStatus(full, 413, 507); err != nil {
		return err
	}

	spans, err := makeSpans(fixture)
	if err != nil {
		return err
	}
	for _, s := range spans {
		conn, err := davbench.Dial(srv.Port, 30*time.Second)
		if err != nil {
			return err
		}
		reply, _, err := s.run(conn)
		conn.Close()
		if err != nil {
			return err
		}
		fmt.Printf("native %s: HTTP body=%d bytes; succeeds with --max-bytes %d (full GET status %d); exact staged/read bytes not observed\n",
			s.name, len(reply.Body), capBytes, full.Status)
	}
	return nil
}

func run() error {
	cliFlag := flag.String("cli", davbench.DefaultCLI(), "path to okdiskctl")
	nativeFlag := flag.String("native", davbench.DefaultDAV(), "path to okdisk-dav")
	entriesFlag := flag.Int("entries", 48, "small files; three other children are added (16-512)")
	mediaMiBFlag := flag.Int("media-mib", 32, "WAV size, including header (32-96 MiB)")
	trialsFlag := flag.Int("trials", 7, "measured samples per workload")
	warmupsFlag := flag.Int("warmups", 2, "excluded warm-up samples per workload")
	noEvidence := flag.Bool("no-evidence", false, "omit separate staging-evidence probes")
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

	tmpDir, err := os.MkdirTemp("", "okd-dav-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	fixture, err := davbench.NewFixture(tmpDir, cliBin, *entriesFlag, *mediaMiBFlag)
	if err != nil {
		return err
	}
	fmt.Printf("%s/%s / %s; warm loopback HTTP/1.1, %d trials, %d warmups each\n",
		runtime.GOOS, runtime.GOARCH, runtime.Version(), *trialsFlag, *warmupsFlag)
	fmt.Printf("fixture: two replicas, %d listing responses, %d media bytes, sha256=%s\n",
		len(fixture.FolderListing), fixture.Size, fixture.SHA)
	probeJSON, _ := json.Marshal(fixture.CoreProbe)
	fmt.Printf("direct fixture get-range evidence (not HTTP/native telemetry): %s\n", string(probeJSON))

	if err := timedTrials(fixture, nativeBin, *trialsFlag, *warmupsFlag); err != nil {
		return err
	}
	if !*noEvidence {
		if err := nativeEvidence(fixture, nativeBin); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
