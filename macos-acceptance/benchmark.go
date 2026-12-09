package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Controlled reads through the packaged client HTTP proxy, without browser rendering.
var (
	MediaSize   = 8*1024*1024 + 17
	BenchChunk  = 256 * 1024
	Probe       = 64 * 1024
	BenchMTime  = int64(1_600_123_456) * 1_000_000_000
	BenchList   = "listing"
	BenchRange  = "range source/media.bin"
	BenchStream = "stream source/media.bin"
	BenchDirs   = []string{BenchList, BenchList + "/subfolder", "range source", "stream source"}
	BenchAttrs  = buildBenchAttrs()

	accessRegex = regexp.MustCompile(`"([A-Z]+) (/v1(?:[/?][^ ]*)?) HTTP/\d+\.\d+" (\d{3}) (\d+|-)(?:\s|$)`)
)

type BenchAttr struct {
	Kind  string
	Size  *int64
	Mode  int64
	MTime int64
}

func int64Ptr(v int64) *int64 { return &v }

func buildBenchAttrs() map[string]BenchAttr {
	attrs := make(map[string]BenchAttr, 17)
	for i := 0; i < 16; i++ {
		name := fmt.Sprintf("entry %02d.bin", i)
		attrs[name] = BenchAttr{
			Kind:  "file",
			Size:  int64Ptr(int64(19 * i)),
			Mode:  0o640,
			MTime: BenchMTime + int64(i)*1_000_000_000,
		}
	}
	attrs["subfolder"] = BenchAttr{
		Kind:  "folder",
		Size:  nil,
		Mode:  0o750,
		MTime: BenchMTime,
	}
	return attrs
}

func benchAttrsEqual(a, b map[string]BenchAttr) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok {
			return false
		}
		if va.Kind != vb.Kind || va.Mode != vb.Mode || va.MTime != vb.MTime {
			return false
		}
		if (va.Size == nil) != (vb.Size == nil) {
			return false
		}
		if va.Size != nil && *va.Size != *vb.Size {
			return false
		}
	}
	return true
}

// deterministicBytes generates size deterministic bytes using a SHA-256 counter stream.
func deterministicBytes(seed string, size int) []byte {
	out := make([]byte, size)
	seedBytes := []byte(seed)
	var ctr [8]byte
	h := sha256.New()
	for off, i := 0, uint64(0); off < size; i++ {
		binary.BigEndian.PutUint64(ctr[:], i)
		h.Reset()
		h.Write(seedBytes)
		h.Write(ctr[:])
		sum := h.Sum(nil)
		off += copy(out[off:], sum)
	}
	return out
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func benchPayload(trial, name string, size int) []byte {
	return deterministicBytes(fmt.Sprintf("OKDisk packaged benchmark %s/%s", trial, name), size)
}

// BenchExpected holds the expected SHA-256 digests for a seeded benchmark tree.
type BenchExpected struct {
	RangeFile string
	Head      string
	Tail      string
	Stream    string
}

// Seed creates a fresh benchmark fixture tree directly against upstream outside timed intervals.
func Seed(upstream *Endpoint, base, parent, trial string) (BenchExpected, error) {
	mkdir := func(path, attrs string) error {
		body := map[string]any{"path": path}
		if attrs != "" {
			body["attrs"] = attrs
		}
		_, err := upstream.JSON("POST", base+"/folders", RequestOpts{
			JSONBody: body,
			Statuses: []int{201},
		})
		return err
	}

	put := func(name string, data []byte, mode, mtime int64) (string, error) {
		digest := sha256Hex(data)
		route := base + "/files/" + percentEncode(parent+"/"+name, true)
		_, err := upstream.JSON("PUT", route, RequestOpts{
			Body:     data,
			Statuses: []int{201},
			Headers: map[string]string{
				"Content-Type":     "application/octet-stream",
				"If-None-Match":    "*",
				"X-Content-SHA256": digest,
				"X-OKDisk-Attrs":   fmt.Sprintf("%d:-1:%d", mode, mtime),
			},
		})
		return digest, err
	}

	if err := mkdir(parent, ""); err != nil {
		return BenchExpected{}, err
	}
	for _, name := range BenchDirs {
		attrs := ""
		if name == BenchList+"/subfolder" {
			attrs = fmt.Sprintf("%d:-1:%d", BenchAttrs["subfolder"].Mode, BenchMTime)
		}
		if err := mkdir(parent+"/"+name, attrs); err != nil {
			return BenchExpected{}, err
		}
	}

	attrNames := make([]string, 0, len(BenchAttrs))
	for name := range BenchAttrs {
		attrNames = append(attrNames, name)
	}
	sort.Strings(attrNames)
	for _, name := range attrNames {
		attr := BenchAttrs[name]
		if attr.Kind == "file" {
			if _, err := put(BenchList+"/"+name, benchPayload(trial, name, int(*attr.Size)), attr.Mode, attr.MTime); err != nil {
				return BenchExpected{}, err
			}
		}
	}

	rangeData := benchPayload(trial, BenchRange, MediaSize)
	if _, err := put(BenchRange, rangeData, 0o640, BenchMTime); err != nil {
		return BenchExpected{}, err
	}
	streamDigest, err := put(BenchStream, benchPayload(trial, BenchStream, MediaSize), 0o640, BenchMTime)
	if err != nil {
		return BenchExpected{}, err
	}

	return BenchExpected{
		RangeFile: sha256Hex(rangeData),
		Head:      sha256Hex(rangeData[:Probe]),
		Tail:      sha256Hex(rangeData[len(rangeData)-Probe:]),
		Stream:    streamDigest,
	}, nil
}

// BrowserHTTP issues the browser's same-origin requests through the real packaged client.
type BrowserHTTP struct {
	Name            string
	Endpoint        *Endpoint
	Base            string
	Parent          string
	Requests        int
	BodyBytes       int64
	RangeCodes      []int
	RangeFileDigest string
}

func NewBrowserHTTP(endpoint *Endpoint, base, parent string) *BrowserHTTP {
	return &BrowserHTTP{
		Name:     "browser_http",
		Endpoint: endpoint,
		Base:     base,
		Parent:   parent,
	}
}

func (b *BrowserHTTP) get(route string, codes []int, headers map[string]string) (*http.Response, error) {
	// Listener ownership is checked outside the timed workload. Never send
	// another request after detecting owner exit; no redirect or ambient proxy.
	ep := b.Endpoint
	if !ep.skipOwns {
		if ep.Owner == nil || ep.Owner.Exited() || ep.Upstream == nil || ep.Upstream.Owner == nil || ep.Upstream.Owner.Exited() {
			return nil, fmt.Errorf("packaged listener exited during benchmark")
		}
	}

	ctx := ep.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	client := ep.httpClient()
	reqURL := ep.urlFor(route)
	req, err := http.NewRequestWithContext(ctx, "GET", reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cache-Control", "no-store")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	b.Requests++
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if !intInSlice(resp.StatusCode, codes) {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: expected HTTP %v, got %d", route, codes, resp.StatusCode)
	}
	return resp, nil
}

func (b *BrowserHTTP) Files(name string) string {
	return b.Base + "/files/" + percentEncode(b.Parent+"/"+name, true)
}

func (b *BrowserHTTP) Listing() (map[string]BenchAttr, int64, error) {
	folder := b.Parent + "/" + BenchList
	route := b.Base + "/browse?path=" + percentEncode(folder, false)
	resp, err := b.get(route, []int{200}, nil)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	if mediaType(resp.Header.Get("Content-Type")) != "application/json" {
		return nil, 0, fmt.Errorf("expected JSON browse")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024+1))
	if err != nil {
		return nil, 0, err
	}
	b.BodyBytes += int64(len(body))
	if len(body) > 1024*1024 {
		return nil, 0, fmt.Errorf("unexpectedly large browse body")
	}

	var doc struct {
		Dir     string `json:"dir"`
		Path    string `json:"path"`
		Entries []struct {
			Name  string `json:"name"`
			Path  string `json:"path"`
			Kind  string `json:"kind"`
			Size  int64  `json:"size"`
			Attrs struct {
				Mode  int64 `json:"mode"`
				MTime struct {
					Seconds     int64 `json:"seconds"`
					Nanoseconds int64 `json:"nanoseconds"`
				} `json:"mtime"`
			} `json:"attrs"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, 0, err
	}
	parts := strings.Split(b.Base, "/")
	expectedDir := parts[len(parts)-1]
	if doc.Dir != expectedDir || doc.Path != folder {
		return nil, 0, fmt.Errorf("wrong browse selection")
	}

	entries := make(map[string]BenchAttr, len(doc.Entries))
	for _, e := range doc.Entries {
		if _, dup := entries[e.Name]; dup || e.Path != folder+"/"+e.Name {
			return nil, 0, fmt.Errorf("invalid browse entry")
		}
		var sz *int64
		if e.Kind == "file" {
			v := e.Size
			sz = &v
		}
		entries[e.Name] = BenchAttr{
			Kind:  e.Kind,
			Size:  sz,
			Mode:  e.Attrs.Mode,
			MTime: e.Attrs.MTime.Seconds*1_000_000_000 + e.Attrs.MTime.Nanoseconds,
		}
	}
	return entries, int64(len(body)), nil
}

func (b *BrowserHTTP) rangesTimed() (head, tail []byte, headFinished, finished time.Time, err error) {
	b.RangeCodes = nil
	offsets := []int{0, MediaSize - Probe}
	chunks := make([][]byte, 0, 2)

	for i, offset := range offsets {
		last := offset + Probe - 1
		resp, reqErr := b.get(b.Files(BenchRange), []int{206, 200}, map[string]string{
			"Range": fmt.Sprintf("bytes=%d-%d", offset, last),
		})
		if reqErr != nil {
			return nil, nil, time.Time{}, time.Time{}, reqErr
		}
		chunk, readErr := func() ([]byte, error) {
			defer resp.Body.Close()
			b.RangeCodes = append(b.RangeCodes, resp.StatusCode)
			if resp.StatusCode == 206 {
				expectedCR := fmt.Sprintf("bytes %d-%d/%d", offset, last, MediaSize)
				if resp.Header.Get("Content-Range") != expectedCR || resp.Header.Get("Content-Length") != strconv.Itoa(Probe) {
					return nil, fmt.Errorf("bad byte-range response")
				}
				data, rErr := io.ReadAll(io.LimitReader(resp.Body, int64(Probe)))
				if rErr != nil {
					return nil, rErr
				}
				b.BodyBytes += int64(len(data))
				return data, nil
			}
			// Current packaged browser proxy drops Range. Observe the real
			// full response to the same request, not an out-of-band ranged GET.
			if _, hasCR := resp.Header["Content-Range"]; hasCR || resp.Header.Get("Content-Length") != strconv.Itoa(MediaSize) {
				return nil, fmt.Errorf("bad full-file range response")
			}
			full, rErr := io.ReadAll(io.LimitReader(resp.Body, int64(MediaSize)))
			if rErr != nil {
				return nil, rErr
			}
			b.BodyBytes += int64(len(full))
			if len(full) != MediaSize || sha256Hex(full) != b.RangeFileDigest {
				return nil, fmt.Errorf("wrong bytes in full-file response to Range")
			}
			return full[offset : last+1], nil
		}()
		if readErr != nil {
			return nil, nil, time.Time{}, time.Time{}, readErr
		}
		if i == 0 {
			headFinished = time.Now()
		}
		chunks = append(chunks, chunk)
	}
	finished = time.Now()
	return chunks[0], chunks[1], headFinished, finished, nil
}

// Ranges issues the head and tail range requests and returns the verified byte slices.
func (b *BrowserHTTP) Ranges() ([][]byte, error) {
	head, tail, _, _, err := b.rangesTimed()
	if err != nil {
		return nil, err
	}
	return [][]byte{head, tail}, nil
}

// Stream opens the sequential stream response after verifying its Content-Length header.
func (b *BrowserHTTP) Stream() (*http.Response, error) {
	resp, err := b.get(b.Files(BenchStream), []int{200}, nil)
	if err != nil {
		return nil, err
	}
	if resp.Header.Get("Content-Length") != strconv.Itoa(MediaSize) {
		resp.Body.Close()
		return nil, fmt.Errorf("bad stream length header")
	}
	return resp, nil
}

// AccessSummary summarizes upstream access-log lines for /v1 requests.
type AccessSummary struct {
	UpstreamLoggedRequests        int            `json:"upstream_logged_requests"`
	UpstreamByRouteStatus         map[string]int `json:"upstream_by_route_status"`
	UpstreamReportedResponseBytes *int64         `json:"upstream_reported_response_bytes"`
}

// SummarizeAccess parses /v1 access log lines without fabricating unavailable response sizes.
func SummarizeAccess(data []byte) AccessSummary {
	// The packaged server currently logs status with '-' in the size column.
	// Do not manufacture bytes from requested ranges or treat unavailable as zero.
	counts := make(map[string]int)
	var advertised int64
	allSizes := true

	for _, m := range accessRegex.FindAllSubmatch(data, -1) {
		method := string(m[1])
		route := m[2]
		status := string(m[3])
		sizeBytes := m[4]

		path, _, _ := bytes.Cut(route, []byte("?"))
		kind := "other"
		if bytes.HasSuffix(path, []byte("/browse")) {
			kind = "browse"
		} else if bytes.Contains(path, []byte("/files/")) {
			kind = "file"
		}
		key := method + " " + kind + " " + status
		counts[key]++

		if bytes.Equal(sizeBytes, []byte("-")) {
			allSizes = false
		} else {
			n, _ := strconv.ParseInt(string(sizeBytes), 10, 64)
			advertised += n
		}
	}

	total := 0
	for _, c := range counts {
		total += c
	}

	var reported *int64
	if total > 0 && allSizes {
		v := advertised
		reported = &v
	}

	return AccessSummary{
		UpstreamLoggedRequests:        total,
		UpstreamByRouteStatus:         counts,
		UpstreamReportedResponseBytes: reported,
	}
}

func ms(d time.Duration) float64 {
	return math.Round(d.Seconds()*1000*1000) / 1000
}

// Measure runs each benchmark phase twice (first and repeat) and verifies results and upstream logs.
func Measure(arm *BrowserHTTP, expected BenchExpected, logPath string) ([]map[string]any, error) {
	var rows []map[string]any
	arm.RangeFileDigest = expected.RangeFile

	accessLog, err := os.Open(logPath)
	if err != nil {
		return nil, err
	}
	defer accessLog.Close()
	if _, err := accessLog.Seek(0, io.SeekEnd); err != nil {
		return nil, err
	}

	for _, phase := range []string{"list_attrs", "header_tail", "sequential"} {
		for _, cache := range []string{"first", "repeat"} {
			reqBefore := arm.Requests
			bodyBefore := arm.BodyBytes
			detail := make(map[string]any)
			var size int64
			started := time.Now()
			var finished time.Time

			switch phase {
			case "list_attrs":
				entries, bodyLen, err := arm.Listing()
				if err != nil {
					return nil, err
				}
				finished = time.Now()
				if !benchAttrsEqual(entries, BenchAttrs) {
					return nil, fmt.Errorf("%s: incorrect listing attributes: %+v", arm.Name, entries)
				}
				size = bodyLen
				detail["entries"] = len(entries)

			case "header_tail":
				head, tail, headFinished, rangeFinished, err := arm.rangesTimed()
				if err != nil {
					return nil, err
				}
				finished = rangeFinished
				detail["header_ms"] = ms(headFinished.Sub(started))
				detail["tail_ms"] = ms(finished.Sub(headFinished))
				size = int64(len(head) + len(tail))
				if len(head) != Probe || len(tail) != Probe ||
					sha256Hex(head) != expected.Head || sha256Hex(tail) != expected.Tail {
					return nil, fmt.Errorf("wrong header/tail bytes")
				}

			default:
				resp, err := arm.Stream()
				if err != nil {
					return nil, err
				}
				digest := sha256.New()
				buf := make([]byte, BenchChunk)
				readErr := func() error {
					defer resp.Body.Close()
					for {
						n, rErr := resp.Body.Read(buf)
						if n > 0 {
							if size == 0 {
								detail["first_chunk_ms"] = ms(time.Since(started))
							}
							size += int64(n)
							if size > int64(MediaSize) {
								return fmt.Errorf("stream exceeded fixture size")
							}
							digest.Write(buf[:n])
						}
						if rErr == io.EOF {
							return nil
						}
						if rErr != nil {
							return rErr
						}
					}
				}()
				if readErr != nil {
					return nil, readErr
				}
				finished = time.Now()
				if size != int64(MediaSize) || hex.EncodeToString(digest.Sum(nil)) != expected.Stream {
					return nil, fmt.Errorf("wrong stream bytes")
				}
				arm.BodyBytes += size
			}

			logBytes, err := io.ReadAll(accessLog)
			if err != nil {
				return nil, err
			}
			observed := SummarizeAccess(logBytes)

			var expectedKey string
			var expectedCount int
			if phase == "header_tail" {
				codes := arm.RangeCodes
				if len(codes) != 2 || (codes[0] != codes[1]) || (codes[0] != 200 && codes[0] != 206) {
					return nil, fmt.Errorf("inconsistent Range support: %v", codes)
				}
				expectedKey = fmt.Sprintf("GET file %d", codes[0])
				expectedCount = 2
				if codes[0] == 206 {
					detail["range_delivery"] = "partial_206"
				} else {
					detail["range_delivery"] = "full_200_per_range"
				}
			} else if phase == "list_attrs" {
				expectedKey = "GET browse 200"
				expectedCount = 1
			} else {
				expectedKey = "GET file 200"
				expectedCount = 1
			}

			if observed.UpstreamLoggedRequests > 0 && (len(observed.UpstreamByRouteStatus) != 1 || observed.UpstreamByRouteStatus[expectedKey] != expectedCount) {
				return nil, fmt.Errorf("unexpected packaged upstream access log during %s: %+v", phase, observed)
			}

			detail["local_http_body_bytes"] = arm.BodyBytes - bodyBefore
			row := map[string]any{
				"arm":                              arm.Name,
				"phase":                            phase,
				"sample":                           cache,
				"elapsed_ms":                       ms(finished.Sub(started)),
				"application_body_bytes":           size,
				"local_http_requests":              arm.Requests - reqBefore,
				"upstream_logged_requests":         observed.UpstreamLoggedRequests,
				"upstream_by_route_status":         observed.UpstreamByRouteStatus,
				"upstream_reported_response_bytes": observed.UpstreamReportedResponseBytes,
			}
			for k, v := range detail {
				row[k] = v
			}
			rows = append(rows, row)
		}
	}

	return rows, nil
}
