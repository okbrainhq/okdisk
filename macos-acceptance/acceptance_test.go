package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func makeValidServerBundle(t *testing.T) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), "OKDisk Server.app")
	dirs := sortedKeys(ServerDirs)
	sort.Slice(dirs, func(i, j int) bool {
		ci, cj := strings.Count(dirs[i], "/"), strings.Count(dirs[j], "/")
		if ci != cj {
			return ci < cj
		}
		return dirs[i] < dirs[j]
	})
	for _, p := range dirs {
		if err := os.MkdirAll(filepath.Join(app, filepath.FromSlash(p)), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}
	for _, p := range sortedKeys(ServerFiles) {
		if err := os.WriteFile(filepath.Join(app, filepath.FromSlash(p)), nil, 0o644); err != nil {
			t.Fatalf("touch %s: %v", p, err)
		}
	}
	return app
}

func TestServerLayoutExact(t *testing.T) {
	app := makeValidServerBundle(t)
	if err := VerifyServerLayout(app); err != nil {
		t.Fatalf("expected valid layout, got error: %v", err)
	}
}

func TestServerLayoutRejectsStaleItems(t *testing.T) {
	stalePaths := []string{
		"Contents/PlugIns",
		"Contents/Frameworks",
		"Contents/Helpers/okdisk-client",
		"Contents/Resources/legacy.js",
		"Contents/embedded.provisionprofile",
	}
	app := makeValidServerBundle(t)
	for _, rel := range stalePaths {
		t.Run(rel, func(t *testing.T) {
			entry := filepath.Join(app, filepath.FromSlash(rel))
			if err := os.WriteFile(entry, nil, 0o644); err != nil {
				t.Fatalf("create stale entry %s: %v", rel, err)
			}
			t.Cleanup(func() { _ = os.Remove(entry) })

			err := VerifyServerLayout(app)
			if err == nil {
				t.Fatalf("expected error for stale entry %s, got nil", rel)
			}
			if !strings.Contains(err.Error(), "unexpected Server bundle entry") {
				t.Fatalf("expected 'unexpected Server bundle entry', got: %v", err)
			}
		})
	}
}

func TestServerLayoutRejectsSymlinksEvenToInternalFiles(t *testing.T) {
	app := makeValidServerBundle(t)
	helper := filepath.Join(app, "Contents", "Helpers", "okdisk-native")
	if err := os.Remove(helper); err != nil {
		t.Fatalf("remove helper: %v", err)
	}
	if err := os.Symlink("../MacOS/OKDiskServer", helper); err != nil {
		t.Fatalf("symlink helper: %v", err)
	}
	err := VerifyServerLayout(app)
	if err == nil {
		t.Fatal("expected error for symlinked helper, got nil")
	}
	if !strings.Contains(err.Error(), "expected a regular file") {
		t.Fatalf("expected 'expected a regular file', got: %v", err)
	}
}

func TestSummarizeAccessIgnoresOtherLogsAndKeepsUnavailableSizesNull(t *testing.T) {
	line := []byte("2026 127.0.0.1 \"GET /v1/dirs/a/files/x HTTP/1.1\" 206 18\n")
	data := append([]byte(nil), line...)
	data = append(data, []byte("\"GET /api/status HTTP/1.1\" 200 510\n")...)

	got1 := SummarizeAccess(data)
	if got1.UpstreamReportedResponseBytes == nil || *got1.UpstreamReportedResponseBytes != 18 {
		t.Fatalf("expected reported bytes 18, got %+v", got1.UpstreamReportedResponseBytes)
	}

	data = append(data, []byte("\"GET /v1/dirs/a/browse?path=x HTTP/1.1\" 200 -\n\"GET /v1x HTTP/1.1\" 200 1\n")...)
	got2 := SummarizeAccess(data)
	expectedCounts := map[string]int{"GET file 206": 1, "GET browse 200": 1}
	if got2.UpstreamLoggedRequests != 2 || !reflect.DeepEqual(got2.UpstreamByRouteStatus, expectedCounts) || got2.UpstreamReportedResponseBytes != nil {
		t.Fatalf("unexpected summary: %+v", got2)
	}

	gotEmpty := SummarizeAccess(nil)
	if gotEmpty.UpstreamReportedResponseBytes != nil || gotEmpty.UpstreamLoggedRequests != 0 {
		t.Fatalf("expected nil reported bytes for empty log, got %+v", gotEmpty)
	}

	gotZero := SummarizeAccess([]byte("\"GET /v1/dirs/a/files/empty HTTP/1.1\" 200 0\n"))
	if gotZero.UpstreamReportedResponseBytes == nil || *gotZero.UpstreamReportedResponseBytes != 0 {
		t.Fatalf("expected non-nil 0 for reported 0-byte response, got %+v", gotZero.UpstreamReportedResponseBytes)
	}
}

func TestRangeReadsVerifyAndAccountForPartialOrFullHTTPDelivery(t *testing.T) {
	data := []byte("abcdefghijkl")
	cases := []struct {
		code        int
		transferred int64
	}{
		{code: 200, transferred: 24},
		{code: 206, transferred: 8},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("code_%d", tc.code), func(t *testing.T) {
			origMediaSize, origProbe := MediaSize, Probe
			MediaSize, Probe = len(data), 4
			t.Cleanup(func() {
				MediaSize, Probe = origMediaSize, origProbe
			})

			var seenRanges []string
			callIdx := 0
			offsets := []int{0, 8}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seenRanges = append(seenRanges, r.Header.Get("Range"))
				offset := offsets[callIdx]
				callIdx++

				if tc.code == 206 {
					chunk := data[offset : offset+4]
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/12", offset, offset+3))
					w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(chunk)
				} else {
					w.Header().Set("Content-Length", strconv.Itoa(len(data)))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(data)
				}
			}))
			t.Cleanup(srv.Close)

			ep := &Endpoint{
				baseURL:  srv.URL,
				client:   srv.Client(),
				skipOwns: true,
			}
			arm := NewBrowserHTTP(ep, "/v1/dirs/test", "root")
			arm.RangeFileDigest = sha256Hex(data)

			chunks, err := arm.Ranges()
			if err != nil {
				t.Fatalf("Ranges() failed: %v", err)
			}
			if len(chunks) != 2 || !bytes.Equal(chunks[0], []byte("abcd")) || !bytes.Equal(chunks[1], []byte("ijkl")) {
				t.Fatalf("unexpected chunks: %q", chunks)
			}
			if arm.BodyBytes != tc.transferred || arm.Requests != 2 || !reflect.DeepEqual(arm.RangeCodes, []int{tc.code, tc.code}) {
				t.Fatalf("unexpected accounting: body=%d reqs=%d codes=%v", arm.BodyBytes, arm.Requests, arm.RangeCodes)
			}
			wantRanges := []string{"bytes=0-3", "bytes=8-11"}
			if !reflect.DeepEqual(seenRanges, wantRanges) {
				t.Fatalf("unexpected Range headers: got %v, want %v", seenRanges, wantRanges)
			}
		})
	}
}
