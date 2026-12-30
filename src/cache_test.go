/*

Copyright (c) 2026, Ctrl IQ, Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

*/

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ── clearCacheDirectory ─────────────────────────────────────────────

func TestClearCacheDirectory(t *testing.T) {
	g := newTestProxy(t)

	// Create some files and subdirectories
	subdir := filepath.Join(g.cacheDir, "abc")
	if err := os.MkdirAll(subdir, 0700); err != nil {
		t.Fatalf("MkdirAll(%q) error: %v", subdir, err)
	}
	if err := os.WriteFile(filepath.Join(g.cacheDir, "file1.json"), []byte("data"), 0600); err != nil {
		t.Fatalf("WriteFile error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subdir, "file2.json"), []byte("data"), 0600); err != nil {
		t.Fatalf("WriteFile error: %v", err)
	}

	if err := g.clearCacheDirectory(); err != nil {
		t.Fatalf("clearCacheDirectory() error: %v", err)
	}

	entries, err := os.ReadDir(g.cacheDir)
	if err != nil {
		t.Fatalf("ReadDir error: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("expected empty cache dir, got %d entries", len(entries))
	}
}

func TestClearCacheDirectory_NonExistent(t *testing.T) {
	g := newTestProxy(t)
	g.cacheDir = filepath.Join(t.TempDir(), "nonexistent")

	if err := g.clearCacheDirectory(); err != nil {
		t.Errorf("clearCacheDirectory() should not error for non-existent dir: %v", err)
	}
}

// ── fetchAndCache ───────────────────────────────────────────────────

func TestFetchAndCache_DiskCacheHit(t *testing.T) {
	g := newTestProxy(t)

	// Pre-populate disk cache
	fhash := "abcd1234abcd1234"
	fdir := filepath.Join(g.cacheDir, fhash[0:3])
	if err := os.MkdirAll(fdir, 0700); err != nil {
		t.Fatalf("MkdirAll(%q) error: %v", fdir, err)
	}
	fname := filepath.Join(fdir, fhash+".json")

	cached := GalaxyResponse{
		Code: 200,
		Url:  "https://galaxy.ansible.com/api/v1/roles/",
		Headers: http.Header{
			"Content-Type": {"application/json"},
		},
		Body:    RawBytes(`{"cached":true}`),
		Fetched: time.Now().Format(time.RFC3339),
	}
	data, err := json.Marshal(cached)
	if err != nil {
		t.Fatalf("json.Marshal error: %v", err)
	}
	if err := os.WriteFile(fname, data, 0600); err != nil {
		t.Fatalf("WriteFile(%q) error: %v", fname, err)
	}

	result := g.fetchAndCache("https://galaxy.ansible.com/api/v1/roles/", fhash, fdir, fname)

	if result.Code != 200 {
		t.Errorf("Code = %d, want 200", result.Code)
	}
	if !strings.Contains(string(result.Body), `"cached":true`) {
		t.Errorf("unexpected body: %s", string(result.Body))
	}
}

// A disk hit must not give the memory copy a fresh lifetime: it should
// expire when the disk entry does, not queryCacheExpire after the read.
func TestFetchAndCache_DiskCacheHitKeepsDiskAge(t *testing.T) {
	g := newTestProxy(t)
	g.queryCacheExpire = 24 * time.Hour

	fhash := "abcd1234abcd1234"
	fdir := filepath.Join(g.cacheDir, fhash[0:3])
	if err := os.MkdirAll(fdir, 0700); err != nil {
		t.Fatalf("MkdirAll(%q) error: %v", fdir, err)
	}
	fname := filepath.Join(fdir, fhash+".json")

	data, err := json.Marshal(GalaxyResponse{Code: 200, Url: "https://galaxy.ansible.com/api/v1/roles/", Body: RawBytes(`{"cached":true}`)})
	if err != nil {
		t.Fatalf("json.Marshal error: %v", err)
	}
	if err := os.WriteFile(fname, data, 0600); err != nil {
		t.Fatalf("WriteFile(%q) error: %v", fname, err)
	}
	// Disk entry is 23h old: still valid on disk, with 1h of life left.
	age := 23 * time.Hour
	mtime := time.Now().Add(-age)
	if err := os.Chtimes(fname, mtime, mtime); err != nil {
		t.Fatalf("Chtimes(%q) error: %v", fname, err)
	}

	g.fetchAndCache("https://galaxy.ansible.com/api/v1/roles/", fhash, fdir, fname)

	if _, ok := g.memCache.Get(fhash, g.queryCacheExpire); !ok {
		t.Fatalf("memory cache miss right after disk hit")
	}
	// Rather than advancing the clock, shrink maxAge to 59m: an entry stamped
	// with the disk age (23h) is past that, one stamped at read time is not.
	if _, ok := g.memCache.Get(fhash, g.queryCacheExpire-age-time.Minute); ok {
		t.Errorf("memory entry outlives its disk entry: cachedAt was reset to the read time")
	}
}

func TestFetchAndCache_DiskCacheExpired(t *testing.T) {
	var callCount atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = fmt.Fprintf(w, `{"fresh":true}`)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	g.queryCacheExpire = 0 // Expire immediately

	// Pre-populate disk cache with old data
	fhash := "expire12345abcde"
	fdir := filepath.Join(g.cacheDir, fhash[0:3])
	if err := os.MkdirAll(fdir, 0700); err != nil {
		t.Fatalf("MkdirAll(%q) error: %v", fdir, err)
	}
	fname := filepath.Join(fdir, fhash+".json")

	cached := GalaxyResponse{
		Code: 200,
		Body: RawBytes(`{"old":true}`),
	}
	data, err := json.Marshal(cached)
	if err != nil {
		t.Fatalf("json.Marshal error: %v", err)
	}
	if err := os.WriteFile(fname, data, 0600); err != nil {
		t.Fatalf("WriteFile(%q) error: %v", fname, err)
	}

	// Set mod time to past to ensure expiration
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(fname, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes error: %v", err)
	}

	result := g.fetchAndCache(upstream.URL+"/api/v1/roles/", fhash, fdir, fname)

	if result.Code != 200 {
		t.Errorf("Code = %d, want 200", result.Code)
	}
	if !strings.Contains(string(result.Body), `"fresh":true`) {
		t.Errorf("expected fresh data, got: %s", string(result.Body))
	}
	if callCount.Load() != 1 {
		t.Errorf("upstream called %d times, want 1", callCount.Load())
	}
}

func TestFetchAndCache_UpstreamDown(t *testing.T) {
	// Suppress expected ERROR log from hitting an unreachable upstream
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(orig)

	g := newTestProxy(t)
	g.httpClient = &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("connection refused")
		}),
	}

	fhash := "downtest12345abc"
	fdir := filepath.Join(g.cacheDir, fhash[0:3])
	if err := os.MkdirAll(fdir, 0700); err != nil {
		t.Fatalf("MkdirAll(%q) error: %v", fdir, err)
	}
	fname := filepath.Join(fdir, fhash+".json")

	result := g.fetchAndCache(g.upstreamBaseURL+"/api/v1/", fhash, fdir, fname)

	if result.Code != 502 {
		t.Errorf("Code = %d, want 502 for unreachable upstream", result.Code)
	}
}

// ── cached entry URL validation ─────────────────────────────────────

// newCountingUpstream serves a fixed body for every request and counts calls.
func newCountingUpstream(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"name":"current"}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A memory cache entry recorded for a different URL is treated as a miss.
func TestGetUpstreamURL_MemoryCacheURLMismatchIsMiss(t *testing.T) {
	var calls atomic.Int32
	upstream := newCountingUpstream(t, &calls)
	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())

	const path = "/api/v3/collections/community/general/versions/11.0.0/"
	reqURL := upstream.URL + path
	g.memCache.Put(cacheKey(reqURL), GalaxyResponse{
		Code: 200,
		Url:  upstream.URL + "/api/v3/collections/other/collection/versions/1.0.0/",
		Body: RawBytes(`{"name":"stale"}`),
	})

	resp := g.getUpstreamURL("http://proxy", path, nil)
	if strings.Contains(string(resp.Body), "stale") {
		t.Fatalf("served memory entry for a different URL: %s", resp.Body)
	}
	if calls.Load() != 1 {
		t.Errorf("upstream calls = %d, want 1", calls.Load())
	}
	// The current response replaces the mismatched one.
	if cached, ok := g.memCache.Get(cacheKey(reqURL), g.queryCacheExpire); !ok || cached.Url != reqURL {
		t.Errorf("memory cache not updated: ok=%v url=%q", ok, cached.Url)
	}
}

// A disk cache entry recorded for a different URL is treated as a miss.
func TestGetUpstreamURL_DiskCacheURLMismatchIsMiss(t *testing.T) {
	var calls atomic.Int32
	upstream := newCountingUpstream(t, &calls)
	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())

	const path = "/api/v3/collections/community/general/versions/11.0.0/"
	reqURL := upstream.URL + path
	key := cacheKey(reqURL)
	fdir := filepath.Join(g.cacheDir, key[:3])
	if err := os.MkdirAll(fdir, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(GalaxyResponse{
		Code: 200,
		Url:  upstream.URL + "/api/v3/collections/other/collection/versions/1.0.0/",
		Body: RawBytes(`{"name":"stale"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	fname := filepath.Join(fdir, key+".json")
	if err := os.WriteFile(fname, data, 0600); err != nil {
		t.Fatal(err)
	}

	resp := g.getUpstreamURL("http://proxy", path, nil)
	if strings.Contains(string(resp.Body), "stale") {
		t.Fatalf("served disk entry for a different URL: %s", resp.Body)
	}
	if calls.Load() != 1 {
		t.Errorf("upstream calls = %d, want 1", calls.Load())
	}
	// The disk file is rewritten with the current response.
	raw, err := os.ReadFile(fname)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk GalaxyResponse
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk.Url != reqURL || strings.Contains(string(onDisk.Body), "stale") {
		t.Errorf("disk cache not updated: url=%q body=%s", onDisk.Url, onDisk.Body)
	}
}

// Requests with different query strings use separate cache entries.
func TestGetUpstreamURL_QueryParamsIsolateEntries(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"q":%q}`, r.URL.RawQuery)
	}))
	defer upstream.Close()
	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())

	const path = "/api/v3/collections/community/general/versions/11.0.0/"
	g.getUpstreamURL("http://proxy", path, map[string][]string{"a": {"x"}})
	resp := g.getUpstreamURL("http://proxy", path, nil)
	if string(resp.Body) != `{"q":""}` {
		t.Errorf("body = %s, want response for the URL without query", resp.Body)
	}
	if calls.Load() != 2 {
		t.Errorf("upstream calls = %d, want 2", calls.Load())
	}
}

// ── expired entries and upstream failures ───────────────────────────

// writeExpiredEntry stores a cached response on disk and ages its file past
// queryCacheExpire, as if it had been fetched two days ago.
func writeExpiredEntry(t *testing.T, g *GalaxyProxy, upstreamURL, fhash string) (fdir, fname string, raw []byte) {
	t.Helper()
	fdir = filepath.Join(g.cacheDir, fhash[0:3])
	if err := os.MkdirAll(fdir, 0700); err != nil {
		t.Fatalf("MkdirAll(%q) error: %v", fdir, err)
	}
	fname = filepath.Join(fdir, fhash+".json")
	raw, err := json.Marshal(GalaxyResponse{
		Code:    200,
		Url:     upstreamURL,
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body:    RawBytes(`{"old":true}`),
	})
	if err != nil {
		t.Fatalf("json.Marshal error: %v", err)
	}
	if err := os.WriteFile(fname, raw, 0600); err != nil {
		t.Fatalf("WriteFile(%q) error: %v", fname, err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(fname, old, old); err != nil {
		t.Fatalf("Chtimes(%q) error: %v", fname, err)
	}
	return fdir, fname, raw
}

// upstreamStub returns a client whose every request fails with the given
// status, or with a transport error when status is 0.
func upstreamStub(status int) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if status == 0 {
			return nil, fmt.Errorf("connection refused")
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": {"text/html"}},
			Body:       io.NopCloser(strings.NewReader("<html>maintenance</html>")),
			Request:    r,
		}, nil
	})}
}

// A failed upstream fetch must not destroy an expired entry: the file is only
// replaced after a successful response.
func TestFetchAndCache_ExpiredEntryKeptWhenUpstreamFails(t *testing.T) {
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(orig)

	cases := []struct {
		name     string
		status   int // 0 = transport error
		wantCode int
	}{
		{"transport error", 0, 502},
		{"500", 500, 500},
		{"502", 502, 502},
		{"503", 503, 503},
		{"504", 504, 504},
		{"429", 429, 429},
		{"404", 404, 404},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestProxy(t)
			g.httpClient = upstreamStub(tc.status)
			upstreamURL := g.upstreamBaseURL + "/api/v1/roles/"
			fhash := "keepme1234abcdef"
			fdir, fname, raw := writeExpiredEntry(t, g, upstreamURL, fhash)

			result := g.fetchAndCache(upstreamURL, fhash, fdir, fname)

			if result.Code != tc.wantCode {
				t.Errorf("Code = %d, want %d", result.Code, tc.wantCode)
			}
			got, err := os.ReadFile(fname)
			if err != nil {
				t.Fatalf("expired entry was removed after a failed fetch: %v", err)
			}
			if string(got) != string(raw) {
				t.Errorf("expired entry was modified after a failed fetch")
			}
		})
	}
}

// A successful upstream response replaces the expired entry.
func TestFetchAndCache_ExpiredEntryReplacedOnSuccess(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"fresh":true}`)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	upstreamURL := upstream.URL + "/api/v1/roles/"
	fhash := "replace1234abcde"
	fdir, fname, _ := writeExpiredEntry(t, g, upstreamURL, fhash)

	result := g.fetchAndCache(upstreamURL, fhash, fdir, fname)
	if result.Code != 200 || !strings.Contains(string(result.Body), `"fresh":true`) {
		t.Fatalf("result = %d %s, want fresh 200", result.Code, result.Body)
	}
	got, err := os.ReadFile(fname)
	if err != nil {
		t.Fatalf("cache file missing after a successful fetch: %v", err)
	}
	if !strings.Contains(string(got), "fresh") || strings.Contains(string(got), "old") {
		t.Errorf("cache file was not replaced: %s", got)
	}
	info, err := os.Stat(fname)
	if err != nil || time.Since(info.ModTime()) > time.Minute {
		t.Errorf("replaced entry should have a fresh mtime, got %v (err %v)", info.ModTime(), err)
	}
}

// ── serve stale on upstream failure ─────────────────────────────────

// With SERVE_STALE_ON_ERROR on, a failed fetch is answered from the expired entry.
func TestFetchAndCache_ServeStaleOnUpstreamFailure(t *testing.T) {
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(orig)

	cases := []struct {
		name      string
		status    int // 0 = transport error
		wantStale bool
		wantCode  int // when not stale
	}{
		{"transport error", 0, true, 0},
		{"500", 500, true, 0},
		{"502", 502, true, 0},
		{"503", 503, true, 0},
		{"504", 504, true, 0},
		{"429", 429, true, 0},
		{"404 is an answer, not a failure", 404, false, 404},
		{"403 is an answer, not a failure", 403, false, 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestProxy(t)
			g.serveStaleOnError = true
			g.httpClient = upstreamStub(tc.status)
			upstreamURL := g.upstreamBaseURL + "/api/v1/roles/"
			fhash := "stale12345abcdef"
			fdir, fname, raw := writeExpiredEntry(t, g, upstreamURL, fhash)

			result := g.fetchAndCache(upstreamURL, fhash, fdir, fname)

			if tc.wantStale {
				if !result.Stale || result.Code != 200 || !strings.Contains(string(result.Body), `"old":true`) {
					t.Errorf("result = stale %v %d %s, want the stale 200 entry", result.Stale, result.Code, result.Body)
				}
				if got := g.metrics.CacheStaleServed.Load(); got != 1 {
					t.Errorf("CacheStaleServed = %d, want 1", got)
				}
				if _, ok := g.memCache.Get(fhash, g.queryCacheExpire); ok {
					t.Errorf("stale entry must not be put in the memory cache")
				}
			} else {
				if result.Stale || result.Code != tc.wantCode {
					t.Errorf("result = stale %v %d, want the upstream %d passed through", result.Stale, result.Code, tc.wantCode)
				}
				if got := g.metrics.CacheStaleServed.Load(); got != 0 {
					t.Errorf("CacheStaleServed = %d, want 0", got)
				}
			}
			got, err := os.ReadFile(fname)
			if err != nil || string(got) != string(raw) {
				t.Errorf("expired entry must stay untouched on disk (err %v)", err)
			}
		})
	}
}

// With the setting turned off the upstream error is returned.
func TestFetchAndCache_ServeStaleOff(t *testing.T) {
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(orig)

	g := newTestProxy(t)
	g.serveStaleOnError = false
	g.httpClient = upstreamStub(503)
	upstreamURL := g.upstreamBaseURL + "/api/v1/roles/"
	fhash := "stale12345abcdef"
	fdir, fname, _ := writeExpiredEntry(t, g, upstreamURL, fhash)

	result := g.fetchAndCache(upstreamURL, fhash, fdir, fname)
	if result.Stale || result.Code != 503 {
		t.Errorf("result = stale %v %d, want the upstream 503", result.Stale, result.Code)
	}
}

// An entry older than SERVE_STALE_MAX_AGE is not served.
func TestFetchAndCache_ServeStaleMaxAge(t *testing.T) {
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(orig)

	g := newTestProxy(t)
	g.serveStaleOnError = true
	g.httpClient = upstreamStub(503)
	upstreamURL := g.upstreamBaseURL + "/api/v1/roles/"
	fhash := "stale12345abcdef"
	fdir, fname, _ := writeExpiredEntry(t, g, upstreamURL, fhash) // 48h old

	g.serveStaleMaxAge = 72 * time.Hour
	if result := g.fetchAndCache(upstreamURL, fhash, fdir, fname); !result.Stale {
		t.Errorf("48h old entry with a 72h limit: want stale served, got %d", result.Code)
	}
	g.serveStaleMaxAge = 24 * time.Hour
	if result := g.fetchAndCache(upstreamURL, fhash, fdir, fname); result.Stale || result.Code != 503 {
		t.Errorf("48h old entry with a 24h limit: want the upstream 503, got stale %v %d", result.Stale, result.Code)
	}
}

// A stale entry for a different URL is never served.
func TestFetchAndCache_ServeStaleRejectsURLMismatch(t *testing.T) {
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(orig)

	g := newTestProxy(t)
	g.serveStaleOnError = true
	g.httpClient = upstreamStub(503)
	fhash := "stale12345abcdef"
	fdir, fname, _ := writeExpiredEntry(t, g, g.upstreamBaseURL+"/api/v1/other/", fhash)

	result := g.fetchAndCache(g.upstreamBaseURL+"/api/v1/roles/", fhash, fdir, fname)
	if result.Stale || result.Code != 503 {
		t.Errorf("result = stale %v %d, want the upstream 503", result.Stale, result.Code)
	}
}

func TestStaleEligible(t *testing.T) {
	for status, want := range map[int]bool{0: true, 200: false, 301: false, 400: false, 401: false, 403: false,
		404: false, 410: false, 429: true, 500: true, 502: true, 503: true, 504: true} {
		if got := staleEligible(status); got != want {
			t.Errorf("staleEligible(%d) = %v, want %v", status, got, want)
		}
	}
}

// unsetEnv removes a variable for the duration of the test. t.Setenv records the
// previous state, so it is restored afterwards.
func unsetEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatalf("Unsetenv(%q) error: %v", name, err)
	}
}

func TestShouldServeStaleOnError(t *testing.T) {
	unsetEnv(t, "SERVE_STALE_ON_ERROR")
	if !shouldServeStaleOnError() {
		t.Errorf("SERVE_STALE_ON_ERROR unset: got false, want true")
	}
	for value, want := range map[string]bool{"": true, "0": false, "false": false, "FALSE": false, "1": true,
		"true": true, "True": true, "yes": true} {
		t.Setenv("SERVE_STALE_ON_ERROR", value)
		if got := shouldServeStaleOnError(); got != want {
			t.Errorf("SERVE_STALE_ON_ERROR=%q: got %v, want %v", value, got, want)
		}
	}
}
