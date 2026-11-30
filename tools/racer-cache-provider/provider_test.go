// Copyright (c) KAITO authors.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func config(endpoint string) map[string]string {
	return map[string]string{"KAITO_RACER_ENDPOINT": endpoint, "KAITO_RACER_ACCOUNT": "account123", "KAITO_RACER_CONTAINER": "models-test", "KAITO_RACER_MAX_ATTEMPTS": "3"}
}
func testProvider(t *testing.T, endpoint string, overrides map[string]string) *provider {
	t.Helper()
	values := config(endpoint)
	for k, v := range overrides {
		values[k] = v
	}
	p, err := newProvider(func(k string) string { return values[k] })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.client.CloseIdleConnections)
	return p
}
func reply(w http.ResponseWriter, start int, data []byte) {
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+len(data)-1, start+len(data)+100))
	w.WriteHeader(206)
	_, _ = w.Write(data)
}

// serveBlob answers a single Range request from blob, cutting the range short
// at the end of the blob as Racer does.
func serveBlob(t *testing.T, w http.ResponseWriter, r *http.Request, blob []byte) {
	var start, end int
	if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil || start > end {
		t.Errorf("bad range %q", r.Header.Get("Range"))
		w.WriteHeader(400)
		return
	}
	if start >= len(blob) {
		w.WriteHeader(416)
		return
	}
	end = min(end, len(blob)-1)
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(blob)))
	w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
	w.WriteHeader(206)
	_, _ = w.Write(blob[start : end+1])
}

func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// bothModes runs a test with page-aligned reads disabled and enabled.
func bothModes(t *testing.T, f func(t *testing.T, mode map[string]string)) {
	for _, pages := range []string{"0", ""} {
		name := "unaligned"
		if pages == "" {
			name = "paged"
		}
		t.Run(name, func(t *testing.T) { f(t, map[string]string{"KAITO_RACER_PAGE_CACHE_PAGES": pages}) })
	}
}

func with(mode map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range mode {
		out[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func TestConfiguration(t *testing.T) {
	for _, address := range []string{"https://127.0.0.1:80", "http://localhost:80", "http://169.254.169.254:80", "http://127.0.0.1", "http://127.0.0.1:0", "http://127.0.0.1:65536", "http://user:secret@127.0.0.1:80", "http://127.0.0.1:80/a", "http://127.0.0.1:80?token=x", "http://127.0.0.1:80?", "http://127.0.0.1:80#secret", "http://127.0.0.1:80/%2e"} {
		t.Run(address, func(t *testing.T) {
			v := config(address)
			if _, err := newProvider(func(k string) string { return v[k] }); err == nil {
				t.Fatal("accepted unsafe endpoint")
			}
		})
	}
	for _, kv := range [][2]string{{"KAITO_RACER_ACCOUNT", ""}, {"KAITO_RACER_CONTAINER", "../x"}, {"KAITO_RACER_TIMEOUT_MS", "0"}, {"KAITO_RACER_MAX_ATTEMPTS", "6"}, {"KAITO_RACER_MAX_CONCURRENCY", "65"}, {"KAITO_RACER_MAX_CONCURRENCY", "0"}, {"KAITO_RACER_PAGE_CACHE_PAGES", "-1"}, {"KAITO_RACER_PAGE_CACHE_PAGES", "1025"}, {"KAITO_RACER_PAGE_CACHE_PAGES", "x"}} {
		v := config("http://127.0.0.1:18080")
		v[kv[0]] = kv[1]
		if _, err := newProvider(func(k string) string { return v[k] }); err == nil {
			t.Fatalf("accepted %v", kv)
		}
	}
	for _, address := range []string{"http://127.0.0.1:80/", "http://[::1]:8080"} {
		testProvider(t, address, nil)
	}
	if p := testProvider(t, "http://127.0.0.1:80", nil); p.pages == nil || p.pages.pageBytes != 16<<20 || p.pages.capacity != 64 {
		t.Fatal("page-aligned reads are not on by default with 16 MiB pages")
	}
	if p := testProvider(t, "http://127.0.0.1:80", map[string]string{"KAITO_RACER_PAGE_CACHE_PAGES": "0"}); p.pages != nil {
		t.Fatal("KAITO_RACER_PAGE_CACHE_PAGES=0 did not turn off page-aligned reads")
	}
	if p := testProvider(t, "http://127.0.0.1:80", map[string]string{"KAITO_RACER_PAGE_CACHE_PAGES": "1024"}); p.pages == nil || p.pages.capacity != 1024 {
		t.Fatal("page cache size not applied")
	}
}

func TestRangeAndEscaping(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.URL.EscapedPath() != "/models-test/model/a%20b%3F%23%25%E4%B8%AD.safetensors" {
			t.Errorf("wrong path: %s", r.URL.EscapedPath())
		}
		if r.Header.Get("Range") != "bytes=16777214-16777217" {
			t.Error("wrong range")
		}
		if r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" || r.Header.Get("Cookie") != "" {
			t.Error("credential forwarded")
		}
		reply(w, 16777214, []byte("abcd"))
	}))
	defer server.Close()
	// Proxy environment is deliberately ignored, not used even for loopback.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	p := testProvider(t, server.URL, map[string]string{"KAITO_RACER_PAGE_CACHE_PAGES": "0"})
	buf := make([]byte, 4)
	if err := p.read("account123", "models-test", "model/a b?#%\u4e2d.safetensors", 16777214, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "abcd" || count.Load() != 1 {
		t.Fatal("bad result")
	}
}

func TestPagedRangeAndEscaping(t *testing.T) {
	var mu sync.Mutex
	var ranges []string
	blob := pattern(40 << 20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		if r.URL.EscapedPath() != "/models-test/model/a%20b%3F%23%25%E4%B8%AD.safetensors" {
			t.Errorf("wrong path: %s", r.URL.EscapedPath())
		}
		if r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" || r.Header.Get("Cookie") != "" {
			t.Error("credential forwarded")
		}
		serveBlob(t, w, r, blob)
	}))
	defer server.Close()
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	p := testProvider(t, server.URL, nil)
	buf := make([]byte, 4)
	if err := p.read("account123", "models-test", "model/a b?#%\u4e2d.safetensors", 16777214, buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, blob[16777214:16777218]) {
		t.Fatal("bad data")
	}
	// The last page of the blob is short; Racer ends the range at the blob end.
	tail := make([]byte, 100)
	if err := p.read("account123", "models-test", "model/a b?#%\u4e2d.safetensors", 40<<20-100, tail); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(tail, blob[40<<20-100:]) {
		t.Fatal("bad tail data")
	}
	want := []string{"bytes=0-16777215", "bytes=16777216-33554431", "bytes=33554432-50331647"}
	if fmt.Sprint(ranges) != fmt.Sprint(want) {
		t.Fatalf("ranges %v, want %v", ranges, want)
	}
}

func TestRejectedRequestsDoNotAccessNetwork(t *testing.T) {
	bothModes(t, func(t *testing.T, mode map[string]string) {
		var count atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { count.Add(1) }))
		defer s.Close()
		p := testProvider(t, s.URL, mode)
		for _, args := range [][3]string{{"wrong", "models-test", "a"}, {"account123", "wrong", "a"}, {"account123", "models-test", "../a"}, {"account123", "models-test", "a/./b"}, {"account123", "models-test", ""}, {"account123", "models-test", strings.Repeat("x", 1025)}} {
			if err := p.read(args[0], args[1], args[2], 0, make([]byte, 4)); err == nil {
				t.Fatalf("accepted %v", args)
			}
		}
		if err := p.read("account123", "models-test", "a", 1<<63-1, make([]byte, 2)); err == nil {
			t.Fatal("overflow accepted")
		}
		if err := p.read("account123", "models-test", "a", 0, nil); err != nil {
			t.Fatal(err)
		}
		if count.Load() != 0 {
			t.Fatal("unexpected network access")
		}
	})
}

func TestBadResponses(t *testing.T) {
	cases := []struct {
		name                   string
		status                 int
		contentRange, encoding string
		body                   string
		chunked                bool
	}{
		{"full200", 200, "", "", "abcd", false}, {"auth", 403, "", "", "denied", false}, {"missing", 404, "", "", "missing", false}, {"redirect", 302, "", "", "", false},
		{"missing-range", 206, "", "", "abcd", false}, {"wrong-start", 206, "bytes 1-4/10", "", "abcd", false}, {"wrong-total", 206, "bytes 0-3/3", "", "abcd", false}, {"wildcard", 206, "bytes 0-3/*", "", "abcd", false},
		{"short", 206, "bytes 0-3/10", "", "abc", false}, {"long", 206, "bytes 0-3/10", "", "abcde", false},
		{"chunked-short", 206, "bytes 0-3/10", "", "abc", true}, {"chunked-long", 206, "bytes 0-3/10", "", "abcde", true},
		{"compressed", 206, "bytes 0-3/10", "gzip", "abcd", false},
	}
	bothModes(t, func(t *testing.T, mode map[string]string) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var count atomic.Int32
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					count.Add(1)
					if tc.contentRange != "" {
						w.Header().Set("Content-Range", tc.contentRange)
					}
					if tc.encoding != "" {
						w.Header().Set("Content-Encoding", tc.encoding)
					}
					w.Header().Set("Location", "http://169.254.169.254/latest/")
					w.WriteHeader(tc.status)
					if tc.chunked {
						w.(http.Flusher).Flush()
					}
					_, _ = w.Write([]byte(tc.body))
				}))
				defer s.Close()
				p := testProvider(t, s.URL, mode)
				if err := p.read("account123", "models-test", "a", 0, make([]byte, 4)); err == nil {
					t.Fatal("accepted invalid response")
				}
				if count.Load() != 1 {
					t.Fatalf("retried protocol/auth error: %d", count.Load())
				}
			})
		}
	})
}

// A page response may stop early only at the end of the blob, and must then
// still cover the bytes the caller asked for.
func TestPagedBadResponses(t *testing.T) {
	cases := []struct {
		name, contentRange string
		body               int
	}{
		{"short-not-eof", "bytes 0-9/100", 10},
		{"body-shorter-than-range", "bytes 0-15/16", 10},
		{"past-request", "bytes 0-31/100", 32},
		{"empty-total", "bytes 0-15/0", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				w.Header().Set("Content-Range", tc.contentRange)
				w.WriteHeader(206)
				_, _ = w.Write(pattern(tc.body))
			}))
			defer s.Close()
			p := testProvider(t, s.URL, nil)
			p.pages = newPageCache(16, 4)
			if err := p.read("account123", "models-test", "a", 2, make([]byte, 4)); err == nil {
				t.Fatal("accepted invalid response")
			}
			if count.Load() != 1 {
				t.Fatalf("retried protocol error: %d", count.Load())
			}
			if len(p.pages.pages) != 0 {
				t.Fatal("cached a failed page")
			}
		})
	}
}

func TestRetryTransientAndRetryAfter(t *testing.T) {
	blob := pattern(104)
	bothModes(t, func(t *testing.T, mode map[string]string) {
		for _, retryAfter := range []bool{false, true} {
			t.Run(fmt.Sprint(retryAfter), func(t *testing.T) {
				var count atomic.Int32
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if count.Add(1) == 1 {
						if retryAfter {
							w.Header().Set("Retry-After", "60")
						}
						w.WriteHeader(503)
						return
					}
					serveBlob(t, w, r, blob)
				}))
				defer s.Close()
				p := testProvider(t, s.URL, mode)
				buf := make([]byte, 4)
				err := p.read("account123", "models-test", "a", 0, buf)
				if retryAfter {
					if err == nil || count.Load() != 1 {
						t.Fatal("Retry-After ignored")
					}
				} else if err != nil || count.Load() != 2 || !bytes.Equal(buf, blob[:4]) {
					t.Fatalf("transient retry failed: %v / %d", err, count.Load())
				}
			})
		}
	})
}

func TestConcurrentReads(t *testing.T) {
	blob := pattern(104)
	bothModes(t, func(t *testing.T, mode map[string]string) {
		var active, max atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := active.Add(1)
			defer active.Add(-1)
			for {
				m := max.Load()
				if n <= m || max.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			serveBlob(t, w, r, blob)
		}))
		defer s.Close()
		p := testProvider(t, s.URL, with(mode, "KAITO_RACER_MAX_CONCURRENCY", "2"))
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				b := make([]byte, 4)
				if err := p.read("account123", "models-test", "a", 0, b); err != nil || !bytes.Equal(b, blob[:4]) {
					t.Errorf("read: %v", err)
				}
			}()
		}
		wg.Wait()
		if max.Load() > 2 {
			t.Fatalf("concurrency not bounded: %d", max.Load())
		}
	})
}

func TestDeadlineIncludesQueue(t *testing.T) {
	bothModes(t, func(t *testing.T, mode map[string]string) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		defer s.Close()
		p := testProvider(t, s.URL, with(mode, "KAITO_RACER_TIMEOUT_MS", "50", "KAITO_RACER_MAX_CONCURRENCY", "1"))
		start := time.Now()
		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// Different pages, so that paged reads queue for the one slot
				// rather than share one fetch.
				if p.read("account123", "models-test", "a", uint64(i)*racerPageBytes, make([]byte, 4)) == nil {
					t.Error("expected timeout")
				}
			}()
		}
		wg.Wait()
		if time.Since(start) > time.Second {
			t.Fatal("deadline not bounded")
		}
	})
}

// recordingServer serves blob and records every requested range.
type recordingServer struct {
	*httptest.Server
	mu     sync.Mutex
	ranges []string
	delay  time.Duration
}

func newRecordingServer(t *testing.T, blob []byte) *recordingServer {
	rs := &recordingServer{}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		rs.ranges = append(rs.ranges, r.Header.Get("Range"))
		delay := rs.delay
		rs.mu.Unlock()
		time.Sleep(delay)
		serveBlob(t, w, r, blob)
	}))
	t.Cleanup(rs.Close)
	return rs
}

func (rs *recordingServer) take() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	out := rs.ranges
	rs.ranges = nil
	return out
}

func pagedProvider(t *testing.T, endpoint string, pageBytes uint64, capacity int) *provider {
	p := testProvider(t, endpoint, nil)
	p.pages = newPageCache(pageBytes, capacity)
	return p
}

func TestPagedReadsUseWholePages(t *testing.T) {
	blob := pattern(100)
	cases := []struct {
		name         string
		offset, size uint64
		want         []string
	}{
		{"inside-one-page", 3, 5, []string{"bytes=0-15"}},
		{"across-boundary", 14, 4, []string{"bytes=0-15", "bytes=16-31"}},
		{"whole-pages-direct", 16, 32, []string{"bytes=16-47"}},
		{"partial-whole-partial", 4, 40, []string{"bytes=0-15", "bytes=16-31", "bytes=32-47"}},
		{"partial-then-whole", 8, 40, []string{"bytes=0-15", "bytes=16-47"}},
		{"whole-then-partial", 16, 20, []string{"bytes=16-31", "bytes=32-47"}},
		{"short-last-page", 90, 10, []string{"bytes=80-95", "bytes=96-111"}},
		{"whole-blob", 0, 100, []string{"bytes=0-95", "bytes=96-111"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rs := newRecordingServer(t, blob)
			p := pagedProvider(t, rs.URL, 16, 8)
			buf := make([]byte, tc.size)
			if err := p.read("account123", "models-test", "a", tc.offset, buf); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(buf, blob[tc.offset:tc.offset+tc.size]) {
				t.Fatal("bad data")
			}
			if got := rs.take(); fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("ranges %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPagedReadsShareFetches(t *testing.T) {
	blob := pattern(100)
	rs := newRecordingServer(t, blob)
	p := pagedProvider(t, rs.URL, 16, 8)
	// Tensor-sized reads back to back, as the Model Streamer issues them.
	for offset := uint64(0); offset < 100; offset += 6 {
		size := min(6, 100-offset)
		buf := make([]byte, size)
		if err := p.read("account123", "models-test", "a", offset, buf); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(buf, blob[offset:offset+size]) {
			t.Fatalf("bad data at %d", offset)
		}
	}
	got := rs.take()
	want := []string{"bytes=0-15", "bytes=16-31", "bytes=32-47", "bytes=48-63", "bytes=64-79", "bytes=80-95", "bytes=96-111"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("ranges %v, want %v", got, want)
	}
	// Pages are keyed by blob as well as index.
	if err := p.read("account123", "models-test", "b", 0, make([]byte, 4)); err != nil {
		t.Fatal(err)
	}
	if got := rs.take(); len(got) != 1 {
		t.Fatalf("other blob served from cache: %v", got)
	}
}

func TestPagedConcurrentReadersShareOneFetch(t *testing.T) {
	blob := pattern(100)
	rs := newRecordingServer(t, blob)
	rs.delay = 20 * time.Millisecond
	p := pagedProvider(t, rs.URL, 16, 8)
	var wg sync.WaitGroup
	for i := uint64(0); i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b := make([]byte, 1)
			if err := p.read("account123", "models-test", "a", i, b); err != nil || b[0] != blob[i] {
				t.Errorf("read %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if got := rs.take(); len(got) != 1 {
		t.Fatalf("expected one fetch, got %v", got)
	}
}

func TestPagedReadPastEnd(t *testing.T) {
	rs := newRecordingServer(t, pattern(100))
	p := pagedProvider(t, rs.URL, 16, 8)
	if err := p.read("account123", "models-test", "a", 96, make([]byte, 8)); err == nil {
		t.Fatal("read past the end of the blob succeeded")
	}
	if err := p.read("account123", "models-test", "a", 112, make([]byte, 4)); err == nil {
		t.Fatal("read of a page past the end of the blob succeeded")
	}
	if err := p.read("account123", "models-test", "a", 98, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
}

func TestPagedFailureIsNotCached(t *testing.T) {
	blob := pattern(100)
	var count atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) == 1 {
			w.WriteHeader(403)
			return
		}
		serveBlob(t, w, r, blob)
	}))
	defer s.Close()
	p := pagedProvider(t, s.URL, 16, 8)
	if err := p.read("account123", "models-test", "a", 0, make([]byte, 4)); err == nil {
		t.Fatal("expected failure")
	}
	buf := make([]byte, 4)
	if err := p.read("account123", "models-test", "a", 0, buf); err != nil || !bytes.Equal(buf, blob[:4]) {
		t.Fatalf("read after failure: %v", err)
	}
	if count.Load() != 2 {
		t.Fatalf("expected a fresh fetch after failure, got %d requests", count.Load())
	}
}

func TestPageCacheEvictsAndReusesBuffers(t *testing.T) {
	c := newPageCache(16, 2)
	ctx := context.Background()
	fill := func(b byte) func([]byte) (int, error) {
		return func(buf []byte) (int, error) {
			for i := range buf {
				buf[i] = b
			}
			return len(buf), nil
		}
	}
	held, err := c.acquire(ctx, pageKey{"a", 0}, fill(1))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[*byte]bool{&held.buf[0]: true}
	get := func(i uint64) *page {
		t.Helper()
		pg, err := c.acquire(ctx, pageKey{"a", i}, fill(byte(i+1)))
		if err != nil {
			t.Fatal(err)
		}
		c.release(pg)
		return pg
	}
	for i := uint64(1); i <= 2; i++ {
		seen[&get(i).buf[0]] = true
	}
	// Page 0 is evicted but still held: its buffer must not be reused.
	if _, ok := c.pages[pageKey{"a", 0}]; ok {
		t.Fatal("least recently used page not evicted")
	}
	if len(c.free) != 0 || held.buf == nil {
		t.Fatal("recycled a buffer that is still being read")
	}
	// Page 3 evicts page 1, which nobody holds, and takes its buffer.
	if pg := get(3); !seen[&pg.buf[0]] {
		t.Fatal("evicted buffer not reused")
	}
	if held.buf[0] != 1 || held.buf[15] != 1 {
		t.Fatal("held page was overwritten")
	}
	c.release(held)
	if len(c.free) != 1 || held.buf != nil {
		t.Fatalf("released buffer not recycled: %d free", len(c.free))
	}
	if pg := get(4); !seen[&pg.buf[0]] {
		t.Fatal("allocated a new buffer while one was free")
	}
	c.clear()
	if len(c.pages) != 0 || c.lru.Len() != 0 || len(c.free) != 0 {
		t.Fatal("clear kept pages")
	}
}

func TestPageCacheWaiterDeadline(t *testing.T) {
	c := newPageCache(16, 2)
	release := make(chan struct{})
	started := make(chan struct{})
	go func() {
		pg, err := c.acquire(context.Background(), pageKey{"a", 0}, func(buf []byte) (int, error) {
			close(started)
			<-release
			return len(buf), nil
		})
		if err == nil {
			c.release(pg)
		}
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.acquire(ctx, pageKey{"a", 0}, nil); err == nil {
		t.Fatal("waiter ignored its deadline")
	}
	close(release)
}

func TestContentRangeParser(t *testing.T) {
	for _, s := range []string{"bytes +0-3/10", "bytes 0-3/+10", "bytes 0-3/10 garbage", "bytes 0-3/18446744073709551616", "bytes 0-3/10/11", "bytes 0-3/10, bytes 0-3/10"} {
		for _, toEOF := range []bool{false, true} {
			if _, ok := validContentRange(s, 0, 3, toEOF); ok {
				t.Fatal("accepted", s)
			}
		}
	}
	if n, ok := validContentRange("bytes 0-3/10", 0, 3, false); !ok || n != 4 {
		t.Fatal("rejected valid range")
	}
	// Only a range that ends at the last byte of the blob may stop early.
	for _, tc := range []struct {
		value string
		toEOF bool
		n     uint64
		ok    bool
	}{
		{"bytes 16-19/20", true, 4, true},
		{"bytes 16-19/20", false, 0, false},
		{"bytes 16-19/30", true, 0, false},
		{"bytes 16-31/32", true, 16, true},
		{"bytes 16-32/40", true, 0, false},
		{"bytes 17-19/20", true, 0, false},
	} {
		if n, ok := validContentRange(tc.value, 16, 31, tc.toEOF); n != tc.n || ok != tc.ok {
			t.Fatalf("%s toEOF=%v: got %d %v", tc.value, tc.toEOF, n, ok)
		}
	}
}
