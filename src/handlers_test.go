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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// ── Api handler ──────────────────────────────────────────────────────

func TestApiHandler(t *testing.T) {
	g := newTestProxy(t)
	w := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/", nil))

	if w.Code != 200 {
		t.Errorf("status = %d, want 200", w.Code)
	}

	var body map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to parse body: %v", err)
	}
	if body["description"] != "Galaxy Proxy" {
		t.Errorf("description = %v, want %q", body["description"], "Galaxy Proxy")
	}
	if body["current_version"] != "v1" {
		t.Errorf("current_version = %v, want %q", body["current_version"], "v1")
	}
	versions, ok := body["available_versions"].(map[string]interface{})
	if !ok {
		t.Fatal("available_versions is not a map")
	}
	if versions["v1"] != "v1/" || versions["v2"] != "v2/" || versions["v3"] != "v3/" {
		t.Errorf("unexpected available_versions: %v", versions)
	}
}

func TestHealthzRoute(t *testing.T) {
	w := httptest.NewRecorder()
	newTestRouter(newTestProxy(t)).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if w.Code != http.StatusOK || w.Body.String() != "OK" {
		t.Errorf("health response = %d %q, want 200 OK", w.Code, w.Body.String())
	}
}

func TestUnproxiedRoute(t *testing.T) {
	w := httptest.NewRecorder()
	newTestRouter(newTestProxy(t)).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/unproxied", nil))

	if w.Code != http.StatusNotFound || w.Body.String() != `{"error":"Route not proxied"}` {
		t.Errorf("fallback response = %d %q, want 404 with route error", w.Code, w.Body.String())
	}
}

// ── MetricsHandler ───────────────────────────────────────────────────

func TestMetricsHandler(t *testing.T) {
	g := newTestProxy(t)
	g.metrics.CacheHits.Store(100)
	g.metrics.CacheMisses.Store(50)
	g.metrics.UpstreamSuccess.Store(45)
	g.metrics.TotalUpstreamResponseTimeMicros.Store(9000000) // 9 seconds
	g.metrics.TotalCacheHitResponseTimeMicros.Store(100000)  // 0.1 seconds

	w := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if w.Code != 200 {
		t.Errorf("status = %d, want 200", w.Code)
	}

	body := w.Body.String()

	expectedMetrics := []string{
		"galaxy_proxy_cache_hits_total 100",
		"galaxy_proxy_cache_misses_total 50",
		"galaxy_proxy_upstream_success_total 45",
		"galaxy_proxy_upstream_avg_response_seconds 0.2000",
		"galaxy_proxy_cache_hit_avg_response_seconds 0.0010",
	}
	for _, exp := range expectedMetrics {
		if !strings.Contains(body, exp) {
			t.Errorf("metrics body missing %q\nbody:\n%s", exp, body)
		}
	}
}

func TestMetricsHandler_ZeroCounts(t *testing.T) {
	g := newTestProxy(t)
	w := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if w.Code != 200 {
		t.Errorf("status = %d, want 200", w.Code)
	}

	body := w.Body.String()
	// Should contain 0.0000 averages when no data
	if !strings.Contains(body, "galaxy_proxy_upstream_avg_response_seconds 0.0000") {
		t.Errorf("expected zero avg upstream time\nbody:\n%s", body)
	}
}

// ── GalaxyHandler auth ─────────────────────────────────────────────

func TestGalaxyHandler_Unauthorized(t *testing.T) {
	g := newTestProxy(t)
	g.apiToken = "secret-token"

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/api/v1/roles/", nil)

	g.GalaxyHandler(c)

	if w.Code != 401 {
		t.Errorf("status = %d, want 401", w.Code)
	}
	if !strings.Contains(w.Body.String(), "Unauthorized") {
		t.Error("expected Unauthorized in body")
	}
	if w.Header().Get("WWW-Authenticate") == "" {
		t.Error("expected WWW-Authenticate header")
	}
}

func TestGalaxyHandler_WrongToken(t *testing.T) {
	g := newTestProxy(t)
	g.apiToken = "secret-token"

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/api/v1/roles/", nil)
	c.Request.Header.Set("Authorization", "Token wrong-token")

	g.GalaxyHandler(c)

	if w.Code != 401 {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

// ── ArtifactHandler auth / validation ───────────────────────────────

func TestArtifactHandler_Unauthorized(t *testing.T) {
	g := newTestProxy(t)
	g.apiToken = "secret-token"

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/download/test-artifact.tar.gz", nil)

	g.ArtifactHandler(c)

	if w.Code != 401 {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestArtifactHandler_InvalidFilename(t *testing.T) {
	g := newTestProxy(t)

	tests := []struct {
		name string
		path string
	}{
		{"dot", "/."},
		{"double dot", "/.."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("GET", tt.path, nil)
			g.ArtifactHandler(c)
			if w.Code != 400 {
				t.Errorf("status = %d, want 400", w.Code)
			}
		})
	}
}

func TestArtifactHandler_CachedFile(t *testing.T) {
	g := newTestProxy(t)

	// Create artifact download cache directory and a cached file
	downloadDir := filepath.Join(g.cacheDir, "download")
	if err := os.MkdirAll(downloadDir, 0700); err != nil {
		t.Fatalf("MkdirAll(%q) error: %v", downloadDir, err)
	}

	// Build the expected cache filename for path "/download/test.tar.gz"
	urlPath := "/download/test.tar.gz"
	baseName := filepath.Base(urlPath)
	artifactFilename := cacheKey(urlPath) + "_" + baseName
	fpath := filepath.Join(downloadDir, artifactFilename)

	content := []byte("fake-artifact-content")
	if err := os.WriteFile(fpath, content, 0600); err != nil {
		t.Fatalf("WriteFile(%q) error: %v", fpath, err)
	}

	w := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, urlPath, nil))

	if w.Code != 200 {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if w.Body.String() != string(content) {
		t.Errorf("body = %q, want %q", w.Body.String(), string(content))
	}
}

// ── GalaxyHandler with mock upstream ──────────────────────────────

func TestGalaxyHandler_Success(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"path":%q}`, r.URL.Path)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	router := newTestRouter(g)

	paths := []string{
		"/api/v1/",
		"/api/v1/users/",
		"/api/v1/users/42/",
		"/api/v1/namespaces/",
		"/api/v1/namespaces/42/",
		"/api/v1/namespaces/42/content/",
		"/api/v1/namespaces/42/owners/",
		"/api/v1/roles/",
		"/api/v1/roles/42/",
		"/api/v1/roles/42/versions/",
		"/api/v2/",
		"/api/v2/collections/",
		"/api/v2/collections/amazon/aws/",
		"/api/v2/collections/amazon/aws/versions/",
		"/api/v2/collections/amazon/aws/versions/1.0.0/",
		"/api/v3/",
		"/api/v3/collections/",
		"/api/v3/collections/amazon/aws",
		"/api/v3/collections/amazon/aws/",
		"/api/v3/collections/amazon/aws/versions/",
		"/api/v3/collections/amazon/aws/versions/1.0.0/",
		"/api/v3/plugin/ansible/content/published/collections/index/amazon/aws",
		"/api/v3/plugin/ansible/content/published/collections/index/amazon/aws/",
		"/api/v3/plugin/ansible/content/published/collections/index/amazon/aws/versions/",
		"/api/v3/plugin/ansible/content/published/collections/index/amazon/aws/versions/1.0.0/",
		"/api/v3/plugin/ansible/search/collection-versions/",
		"/api/content/published/v3/plugin/ansible/content/published/collections/index/amazon/aws/versions/",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))

			want := fmt.Sprintf(`{"path":%q}`, path)
			if w.Code != http.StatusOK || w.Body.String() != want {
				t.Errorf("proxy response = %d %q, want 200 %s", w.Code, w.Body.String(), want)
			}
		})
	}
}

func TestGalaxyHandler_UpstreamError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = fmt.Fprintf(w, `{"error":"internal server error"}`)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())

	w := httptest.NewRecorder()
	engine := newTestRouter(g)

	req := httptest.NewRequest("GET", "/api/v1/roles/", nil)
	engine.ServeHTTP(w, req)

	if w.Code != 500 {
		t.Errorf("status = %d, want 500", w.Code)
	}
}

func TestGalaxyHandler_WithAuth(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = fmt.Fprintf(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	g.apiToken = "secret-token"

	w := httptest.NewRecorder()
	engine := newTestRouter(g)

	req := httptest.NewRequest("GET", "/api/v1/roles/", nil)
	req.Header.Set("Authorization", "Token secret-token")
	engine.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("status = %d, want 200", w.Code)
	}
}

// ── ArtifactHandler with mock upstream ──────────────────────────────

func TestArtifactHandler_DownloadFromUpstream(t *testing.T) {
	const artifactContent = "fake-tar-gz-content-for-testing"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := artifactContent + r.URL.Path
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		_, _ = fmt.Fprint(w, body)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())

	// Ensure download cache dir exists
	if err := os.MkdirAll(filepath.Join(g.cacheDir, "download"), 0700); err != nil {
		t.Fatalf("MkdirAll error: %v", err)
	}
	router := newTestRouter(g)

	paths := []string{
		"/download/my-collection-1.0.0.tar.gz",
		"/api/v3/plugin/ansible/content/published/collections/artifacts/my-collection-1.0.0.tar.gz",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))

			want := artifactContent + path
			if w.Code != http.StatusOK || w.Body.String() != want {
				t.Errorf("download response = %d %q, want 200 %q", w.Code, w.Body.String(), want)
			}
			if got := w.Header().Get("Content-Type"); got != "application/gzip" {
				t.Errorf("Content-Type = %q, want application/gzip", got)
			}
		})
	}
}

func TestArtifactHandler_UpstreamError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	if err := os.MkdirAll(filepath.Join(g.cacheDir, "download"), 0700); err != nil {
		t.Fatalf("MkdirAll error: %v", err)
	}

	w := httptest.NewRecorder()
	engine := newTestRouter(g)

	req := httptest.NewRequest("GET", "/download/nonexistent.tar.gz", nil)
	engine.ServeHTTP(w, req)

	if w.Code != 404 {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestArtifactHandler_ContentLengthTooLarge(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "50000000") // 50MB > 40MB limit
		w.WriteHeader(200)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	if err := os.MkdirAll(filepath.Join(g.cacheDir, "download"), 0700); err != nil {
		t.Fatalf("MkdirAll error: %v", err)
	}

	w := httptest.NewRecorder()
	engine := newTestRouter(g)

	req := httptest.NewRequest("GET", "/download/big-artifact.tar.gz", nil)
	engine.ServeHTTP(w, req)

	if w.Code != 413 {
		t.Errorf("status = %d, want 413", w.Code)
	}
}

// ── URL rewriting with upstream mock ────────────────────────────────

func TestGalaxyHandler_PaginationFromDiskCache(t *testing.T) {
	const page1 = "/api/v3/collections/amazon/aws/versions/?limit=100"
	const page2 = "/api/content/published/v3/plugin/ansible/content/published/collections/index/amazon/aws/versions/?limit=100&offset=100"
	const page2Body = `{"data":[{"version":"10.1.2"}]}`

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != page2 {
			t.Errorf("upstream request = %s %s, want GET %s", r.Method, r.URL.RequestURI(), page2)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, page2Body)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())

	page1URL := upstream.URL + page1
	key := cacheKey(page1URL)
	dir := filepath.Join(g.cacheDir, key[:3])
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cached, err := json.Marshal(GalaxyResponse{
		Code: http.StatusOK,
		Url:  page1URL,
		Body: RawBytes(fmt.Sprintf(`{"links":{"next":%q}}`, page2)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, key+".json"), cached, 0600); err != nil {
		t.Fatal(err)
	}

	router := newTestRouter(g)
	first := httptest.NewRecorder()
	router.ServeHTTP(first, httptest.NewRequest(http.MethodGet, page1, nil))
	if first.Code != http.StatusOK {
		t.Fatalf("page 1 status = %d, want 200: %s", first.Code, first.Body)
	}
	var versions struct {
		Links struct {
			Next string `json:"next"`
		} `json:"links"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &versions); err != nil {
		t.Fatal(err)
	}
	if versions.Links.Next != page2 {
		t.Fatalf("page 1 links.next = %q, want %q", versions.Links.Next, page2)
	}

	second := httptest.NewRecorder()
	router.ServeHTTP(second, httptest.NewRequest(http.MethodGet, versions.Links.Next, nil))
	if second.Code != http.StatusOK || second.Body.String() != page2Body {
		t.Fatalf("page 2 response = %d %s, want 200 %s", second.Code, second.Body, page2Body)
	}
}

func TestGalaxyHandler_URLRewriting(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		// Response contains the upstream's own URL
		_, _ = fmt.Fprintf(w, `{"next":"http://%s/api/v1/roles/?page=2"}`, r.Host)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	g.baseURL = "https://proxy.example.com"

	w := httptest.NewRecorder()
	engine := newTestRouter(g)

	req := httptest.NewRequest("GET", "/api/v1/roles/", nil)
	engine.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("status = %d, want 200", w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, upstream.URL) {
		t.Errorf("body still contains upstream URL: %s", body)
	}
	if !strings.Contains(body, "https://proxy.example.com") {
		t.Errorf("body missing proxy URL: %s", body)
	}
}

// ── Cache behavior with upstream mock ───────────────────────────────

func TestGalaxyHandler_CacheHitOnSecondRequest(t *testing.T) {
	var callCount atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = fmt.Fprintf(w, `{"call":%d}`, n)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())

	engine := newTestRouter(g)
	makeRequest := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/v1/roles/", nil)
		engine.ServeHTTP(w, req)
		return w
	}

	// First request should hit upstream
	w1 := makeRequest()
	if w1.Code != 200 {
		t.Fatalf("first request status = %d, want 200", w1.Code)
	}
	if !strings.Contains(w1.Body.String(), `"call":1`) {
		t.Errorf("first request body unexpected: %s", w1.Body.String())
	}

	// Second request should hit cache (upstream only called once)
	w2 := makeRequest()
	if w2.Code != 200 {
		t.Fatalf("second request status = %d, want 200", w2.Code)
	}
	// Should get same response from cache
	if !strings.Contains(w2.Body.String(), `"call":1`) {
		t.Errorf("second request should return cached response: %s", w2.Body.String())
	}
	if callCount.Load() != 1 {
		t.Errorf("upstream called %d times, want 1 (second request should be cached)", callCount.Load())
	}
}

// ── ArtifactHandler with no Content-Length (unknown size) ───────────

func TestArtifactHandler_NoContentLength(t *testing.T) {
	artifactContent := "artifact-data-without-content-length"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Deliberately don't set Content-Length
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(artifactContent))
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	if err := os.MkdirAll(filepath.Join(g.cacheDir, "download"), 0700); err != nil {
		t.Fatalf("MkdirAll error: %v", err)
	}

	w := httptest.NewRecorder()
	engine := newTestRouter(g)

	req := httptest.NewRequest("GET", "/download/collection-1.0.0.tar.gz", nil)
	engine.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("status = %d, want 200", w.Code)
	}
}

// ── Query parameters forwarded correctly ────────────────────────────

func TestGalaxyHandler_QueryParams(t *testing.T) {
	queryCh := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queryCh <- r.URL.RawQuery
		w.WriteHeader(200)
		_, _ = fmt.Fprintf(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())

	w := httptest.NewRecorder()
	engine := newTestRouter(g)

	req := httptest.NewRequest("GET", "/api/v1/roles/?page=2&page_size=10", nil)
	engine.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var receivedQuery string
	select {
	case receivedQuery = <-queryCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream to receive query")
	}
	if !strings.Contains(receivedQuery, "page=2") {
		t.Errorf("expected query params forwarded, got: %s", receivedQuery)
	}
	if !strings.Contains(receivedQuery, "page_size=10") {
		t.Errorf("expected page_size forwarded, got: %s", receivedQuery)
	}
}

// A long artifact basename must still be served and cached when the upstream
// omits Content-Length (the buffered path that renames into the cache).
func TestArtifactHandler_LongBasenameNoContentLength(t *testing.T) {
	long := strings.Repeat("a", 240) + ".tar.gz"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.(http.Flusher).Flush() // force chunked encoding: no Content-Length
		_, _ = w.Write([]byte("artifact-bytes"))
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	if err := os.MkdirAll(filepath.Join(g.cacheDir, "download"), 0700); err != nil {
		t.Fatal(err)
	}

	urlPath := "/download/" + long
	w := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, urlPath, nil))
	if w.Code != http.StatusOK || w.Body.String() != "artifact-bytes" {
		t.Fatalf("status = %d body = %q, want 200 artifact-bytes", w.Code, w.Body.String())
	}
	fpath := filepath.Join(g.cacheDir, "download", artifactCacheFilename(urlPath, long))
	if _, err := os.Stat(fpath); err != nil {
		t.Errorf("artifact not cached: %v", err)
	}
}

// ── query parameter validation ──────────────────────────────────────

// queryStatus sends GET path through the router (with a stub upstream) and
// returns the status code.
func queryStatus(t *testing.T, router *gin.Engine, path string) int {
	t.Helper()
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w.Code
}

func newQueryTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{}`)
	}))
	t.Cleanup(upstream.Close)
	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	return newTestRouter(g)
}

// Requests that ansible-galaxy sends, and pagination links that Galaxy returns,
// must all be accepted.
func TestQueryParams_ClientRequestsAccepted(t *testing.T) {
	router := newQueryTestRouter(t)
	accepted := []string{
		// ansible-galaxy role install
		"/api/v1/roles/?owner__username=geerlingguy&name=docker",
		"/api/v1/roles/10923/versions/?page_size=50",
		"/api/v1/roles/10923/",
		// Galaxy v1 next link
		"/api/v1/roles/?owner__username=geerlingguy&page=2&page_size=5",
		// ansible-galaxy collection install (v3 and v2 fallback)
		"/api/v3/collections/community/general/",
		"/api/v3/collections/community/general/versions/?limit=100",
		"/api/v3/collections/community/general/versions/11.0.0/",
		"/api/v2/collections/community/general/versions/?page_size=100",
		// Galaxy v3 links.next variants
		"/api/v3/plugin/ansible/content/published/collections/index/community/general/versions/?limit=100&offset=100",
		"/api/content/published/v3/plugin/ansible/content/published/collections/index/community/general/versions/?limit=100&offset=100",
		// collection-version search filters
		"/api/v3/plugin/ansible/search/collection-versions/?namespace=community&name=general&is_highest=true&limit=10",
		"/api/v3/plugin/ansible/search/collection-versions/?repository_name=published&repository_name=validated&order_by=-version",
	}
	for _, path := range accepted {
		if code := queryStatus(t, router, path); code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", path, code)
		}
	}
}

func TestQueryParams_Rejected(t *testing.T) {
	router := newQueryTestRouter(t)
	long := strings.Repeat("x", maxQueryValueLen+1)
	many := "/api/v3/plugin/ansible/search/collection-versions/?" + strings.Repeat("repository=1&", maxQueryMultiValues+1)
	rejected := []string{
		"/api/v3/collections/community/general/versions/?a=x",                 // unknown param
		"/api/v3/collections/community/general/versions/?page=2",              // v1/v2 param on v3 route
		"/api/v1/roles/10923/versions/?limit=100",                             // v3 param on v1 route
		"/api/v3/collections/community/general/versions/?owner__username=x",   // role filter off the role route
		"/api/v3/collections/community/general/versions/?limit=100&limit=200", // repeated single-value param
		"/api/v3/collections/community/general/versions/?limit=abc",           // non-numeric
		"/api/v3/collections/community/general/versions/?offset=-1",           // negative
		"/api/v3/collections/community/general/versions/?limit=",              // empty numeric
		"/api/v3/collections/community/general/versions/?limit=1234567890",    // too many digits
		"/api/v1/roles/?name=" + long,                                         // value too long
		many,                                                                  // too many values
		// detail and root routes take no query parameters
		"/api/v3/collections/community/general/versions/11.0.0/?limit=1",
		"/api/v3/collections/community/general/?offset=0",
		"/api/v3/plugin/ansible/content/published/collections/index/community/general/versions/11.0.0/?limit=1",
		"/api/v2/collections/community/general/versions/11.0.0/?page=1",
		"/api/v1/roles/10923/?page_size=10",
		"/api/v3/?limit=1",
	}
	for _, path := range rejected {
		if code := queryStatus(t, router, path); code != http.StatusBadRequest {
			t.Errorf("%.120s: status = %d, want 400", path, code)
		}
	}
}

// A route missing from the allowlist table accepts no query parameters.
func TestValidateQueryParams_UnknownRouteAcceptsNone(t *testing.T) {
	if err := validateQueryParams("", url.Values{"limit": {"1"}}); err == nil {
		t.Error("expected an error for an unknown route")
	}
	if err := validateQueryParams("", url.Values{}); err != nil {
		t.Errorf("unexpected error for an empty query: %v", err)
	}
}

// A rejected request returns 400 and is neither sent upstream nor cached.
func TestGalaxyHandler_RejectsUnknownQueryParam(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	router := newTestRouter(g)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/collections/community/general/versions/11.0.0/?a=x", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "unsupported query parameter") {
		t.Errorf("body = %s, want unsupported query parameter error", w.Body)
	}
	if calls.Load() != 0 {
		t.Errorf("upstream calls = %d, want 0", calls.Load())
	}
	entries, err := os.ReadDir(g.cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "download" {
			t.Errorf("unexpected cache entry %q after rejected request", e.Name())
		}
	}

	// The same route without the extra param is still proxied.
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/collections/community/general/versions/?limit=100", nil))
	if w.Code != http.StatusOK || calls.Load() != 1 {
		t.Errorf("valid request: status = %d, upstream calls = %d; want 200, 1", w.Code, calls.Load())
	}
}

// Malformed query strings are rejected rather than having the bad pairs
// silently dropped.
func TestGalaxyHandler_RejectsMalformedQuery(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	router := newTestRouter(g)

	const path = "/api/v3/collections/community/general/versions/"
	for _, q := range []string{"limit=%ZZ", "limit=1&limit=%ZZ", "%ZZ=1", "limit=100;offset=0"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path+"?"+q, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("?%s: status = %d, want 400", q, w.Code)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("upstream calls = %d, want 0", calls.Load())
	}
}

// ── expired artifacts and upstream failures ─────────────────────────

// writeExpiredArtifact stores an artifact in the download cache and ages it
// past artifactCacheExpire.
func writeExpiredArtifact(t *testing.T, g *GalaxyProxy, urlPath string, content []byte) string {
	t.Helper()
	downloadDir := filepath.Join(g.cacheDir, "download")
	if err := os.MkdirAll(downloadDir, 0700); err != nil {
		t.Fatalf("MkdirAll(%q) error: %v", downloadDir, err)
	}
	fpath := filepath.Join(downloadDir, artifactCacheFilename(urlPath, filepath.Base(urlPath)))
	if err := os.WriteFile(fpath, content, 0600); err != nil {
		t.Fatalf("WriteFile(%q) error: %v", fpath, err)
	}
	old := time.Now().Add(-90 * 24 * time.Hour)
	if err := os.Chtimes(fpath, old, old); err != nil {
		t.Fatalf("Chtimes(%q) error: %v", fpath, err)
	}
	return fpath
}

// A failed upstream download must not destroy an expired artifact.
func TestArtifactHandler_ExpiredArtifactKeptWhenUpstreamFails(t *testing.T) {
	cases := []struct {
		name     string
		status   int // 0 = transport error
		wantCode int
	}{
		{"transport error", 0, 500},
		{"500", 500, 500},
		{"503", 503, 503},
		{"404", 404, 404},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestProxy(t)
			g.httpClient = upstreamStub(tc.status)
			const urlPath = "/download/old-artifact.tar.gz"
			content := []byte("old-artifact-bytes")
			fpath := writeExpiredArtifact(t, g, urlPath, content)

			w := httptest.NewRecorder()
			newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, urlPath, nil))

			if w.Code != tc.wantCode {
				t.Errorf("status = %d, want %d", w.Code, tc.wantCode)
			}
			got, err := os.ReadFile(fpath)
			if err != nil {
				t.Fatalf("expired artifact was removed after a failed download: %v", err)
			}
			if string(got) != string(content) {
				t.Errorf("expired artifact was modified after a failed download")
			}
		})
	}
}

// A successful download replaces the expired artifact.
func TestArtifactHandler_ExpiredArtifactReplacedOnSuccess(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "new-artifact-bytes")
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	setUpstream(g, upstream.URL, upstream.Client())
	const urlPath = "/download/old-artifact.tar.gz"
	fpath := writeExpiredArtifact(t, g, urlPath, []byte("old-artifact-bytes"))

	w := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, urlPath, nil))

	if w.Code != 200 || w.Body.String() != "new-artifact-bytes" {
		t.Fatalf("response = %d %q, want the new artifact", w.Code, w.Body.String())
	}
	got, err := os.ReadFile(fpath)
	if err != nil || string(got) != "new-artifact-bytes" {
		t.Errorf("cache file = %q (err %v), want the new artifact", got, err)
	}
}

// ── serve stale on upstream failure (handlers) ──────────────────────

// A stale answer carries a Warning header and the stale-served counter moves.
func TestGalaxyHandler_ServeStaleWarningHeader(t *testing.T) {
	g := newTestProxy(t)
	g.serveStaleOnError = true
	g.httpClient = upstreamStub(503)
	const path = "/api/v1/roles/"
	upstreamURL := g.upstreamBaseURL + path
	fhash := cacheKey(upstreamURL)
	writeExpiredEntry(t, g, upstreamURL, fhash)

	w := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))

	if w.Code != 200 || !strings.Contains(w.Body.String(), `"old":true`) {
		t.Fatalf("response = %d %s, want the stale 200 entry", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Warning"); got != staleWarning {
		t.Errorf("Warning = %q, want %q", got, staleWarning)
	}
	if got := g.metrics.CacheStaleServed.Load(); got != 1 {
		t.Errorf("CacheStaleServed = %d, want 1", got)
	}

	// the metric is exposed with the name operators alert on
	mw := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(mw, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(mw.Body.String(), "galaxy_proxy_cache_stale_served_total 1") {
		t.Errorf("metrics body missing galaxy_proxy_cache_stale_served_total 1\n%s", mw.Body.String())
	}
}

// A fresh response carries no Warning header.
func TestGalaxyHandler_NoWarningWhenUpstreamHealthy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"fresh":true}`)
	}))
	defer upstream.Close()

	g := newTestProxy(t)
	g.serveStaleOnError = true
	setUpstream(g, upstream.URL, upstream.Client())
	const path = "/api/v1/roles/"
	writeExpiredEntry(t, g, upstream.URL+path, cacheKey(upstream.URL+path))

	w := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))

	if w.Code != 200 || !strings.Contains(w.Body.String(), `"fresh":true`) {
		t.Fatalf("response = %d %s, want the fresh entry", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Warning"); got != "" {
		t.Errorf("Warning = %q on a healthy upstream, want none", got)
	}
}

// An expired artifact is served when the download fails and the setting is on.
func TestArtifactHandler_ServeStaleOnUpstreamFailure(t *testing.T) {
	cases := []struct {
		name      string
		status    int // 0 = transport error
		wantStale bool
		wantCode  int
	}{
		{"transport error", 0, true, 200},
		{"500", 500, true, 200},
		{"503", 503, true, 200},
		{"429", 429, true, 200},
		{"404", 404, false, 404},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestProxy(t)
			g.serveStaleOnError = true
			g.httpClient = upstreamStub(tc.status)
			const urlPath = "/download/old-artifact.tar.gz"
			content := []byte("old-artifact-bytes")
			fpath := writeExpiredArtifact(t, g, urlPath, content)

			w := httptest.NewRecorder()
			newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, urlPath, nil))

			if w.Code != tc.wantCode {
				t.Errorf("status = %d, want %d", w.Code, tc.wantCode)
			}
			if tc.wantStale {
				if w.Body.String() != string(content) {
					t.Errorf("body = %q, want the stale artifact", w.Body.String())
				}
				if got := w.Header().Get("Warning"); got != staleWarning {
					t.Errorf("Warning = %q, want %q", got, staleWarning)
				}
				if got := g.metrics.CacheStaleServed.Load(); got != 1 {
					t.Errorf("CacheStaleServed = %d, want 1", got)
				}
			} else if w.Header().Get("Warning") != "" {
				t.Errorf("unexpected Warning header on a passed-through %d", tc.status)
			}
			if got, err := os.ReadFile(fpath); err != nil || string(got) != string(content) {
				t.Errorf("expired artifact must stay untouched on disk (err %v)", err)
			}
		})
	}
}

// With the setting turned off the artifact error is returned.
func TestArtifactHandler_ServeStaleOff(t *testing.T) {
	g := newTestProxy(t)
	g.serveStaleOnError = false
	g.httpClient = upstreamStub(503)
	const urlPath = "/download/old-artifact.tar.gz"
	writeExpiredArtifact(t, g, urlPath, []byte("old-artifact-bytes"))

	w := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, urlPath, nil))

	if w.Code != 503 || w.Header().Get("Warning") != "" {
		t.Errorf("response = %d warning %q, want the upstream 503 without a Warning", w.Code, w.Header().Get("Warning"))
	}
}

// Unset and empty SERVE_STALE_ON_ERROR serve the expired entry, "false" and "0"
// return the error, for API queries and artifacts alike.
func TestServeStaleOnError_BothHandlers(t *testing.T) {
	cases := []struct {
		name      string
		unset     bool
		value     string
		wantStale bool
	}{
		{"unset", true, "", true},
		{"empty", false, "", true},
		{"false", false, "false", false},
		{"0", false, "0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unset {
				unsetEnv(t, "SERVE_STALE_ON_ERROR")
			} else {
				t.Setenv("SERVE_STALE_ON_ERROR", tc.value)
			}
			g := newTestProxy(t)
			g.serveStaleOnError = shouldServeStaleOnError()
			g.httpClient = upstreamStub(503)
			const apiPath = "/api/v1/roles/"
			upstreamURL := g.upstreamBaseURL + apiPath
			writeExpiredEntry(t, g, upstreamURL, cacheKey(upstreamURL))
			writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))

			for path, staleBody := range map[string]string{apiPath: `{"old":true}`, artifactPath: oldArtifact} {
				w := getPath(g, path)
				warning := w.Header().Get("Warning")
				if tc.wantStale {
					if w.Code != 200 || w.Body.String() != staleBody || warning != staleWarning {
						t.Errorf("%s: response = %d %q warning %q, want the stale entry", path, w.Code, w.Body.String(), warning)
					}
				} else if w.Code != 503 || warning != "" {
					t.Errorf("%s: response = %d warning %q, want the upstream 503 without a Warning", path, w.Code, warning)
				}
			}
		})
	}
}

// ── serve stale when the artifact transfer fails ────────────────────

const (
	artifactPath = "/download/old-artifact.tar.gz"
	oldArtifact  = "old-artifact-bytes"
	newArtifact  = "new-artifact-bytes"
)

// framings are the two ways upstream can delimit a 200 body.
var framings = []struct {
	name          string
	declareLength bool // send Content-Length; otherwise the body is chunked
}{
	{"content-length", true},
	{"chunked", false},
}

func getPath(g *GalaxyProxy, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	newTestRouter(g).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

// newUpstreamProxy returns a proxy, with serving stale enabled, whose upstream
// runs handler.
func newUpstreamProxy(t *testing.T, handler http.HandlerFunc) *GalaxyProxy {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	g := newTestProxy(t)
	g.serveStaleOnError = true
	setUpstream(g, upstream.URL, upstream.Client())
	return g
}

// brokenDownload answers 200, sends partial and then never finishes the body. It
// drops the connection at once, or when stall is set only after the proxy has
// given up (or a limit that lets the test server close).
func brokenDownload(declareLength bool, partial string, stall bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if declareLength {
			w.Header().Set("Content-Length", "1000")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, partial)
		w.(http.Flusher).Flush() // sends the headers; chunked when no length is set
		if stall {
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		}
		panic(http.ErrAbortHandler)
	}
}

// completeDownload answers 200 with the whole of newArtifact.
func completeDownload(declareLength bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-test-artifact")
		if declareLength {
			w.Header().Set("Content-Length", strconv.Itoa(len(newArtifact)))
		} else {
			w.(http.Flusher).Flush()
		}
		_, _ = io.WriteString(w, newArtifact)
	}
}

// okStub returns a client that answers 200 with this header and body, for the
// bodies a real server cannot be made to send.
func okStub(header http.Header, body io.Reader) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(body), Request: r}, nil
	})}
}

func modTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%q) error: %v", path, err)
	}
	return info.ModTime()
}

func assertNoTempFiles(t *testing.T, g *GalaxyProxy) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(g.cacheDir, "download", ".tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

// assertUntouched checks that the expired artifact has its old bytes and age.
func assertUntouched(t *testing.T, fpath string, before time.Time) {
	t.Helper()
	if got, err := os.ReadFile(fpath); err != nil || string(got) != oldArtifact {
		t.Errorf("cache file = %q (err %v), want the old artifact", got, err)
	}
	if after := modTime(t, fpath); !after.Equal(before) {
		t.Errorf("cache file mtime changed from %v to %v", before, after)
	}
}

// assertServedStale checks a request that fell back to the expired artifact.
func assertServedStale(t *testing.T, g *GalaxyProxy, w *httptest.ResponseRecorder, fpath string, before time.Time) {
	t.Helper()
	if w.Code != 200 || w.Body.String() != oldArtifact {
		t.Errorf("response = %d %q, want 200 with the old artifact", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Warning"); got != staleWarning {
		t.Errorf("Warning = %q, want %q", got, staleWarning)
	}
	if got := g.metrics.CacheStaleServed.Load(); got != 1 {
		t.Errorf("CacheStaleServed = %d, want 1", got)
	}
	assertUntouched(t, fpath, before)
	assertNoTempFiles(t, g)
}

// A 200 whose body is cut off or goes silent is answered from the expired file.
func TestArtifactHandler_ServeStaleWhenBodyFails(t *testing.T) {
	failures := []struct {
		name    string
		partial string
		stall   bool
	}{
		{"abort mid-body", "partial", false},
		{"abort before the first byte", "", false},
		{"stall mid-body", "partial", true},
		{"stall before the first byte", "", true},
	}
	for _, framing := range framings {
		for _, tc := range failures {
			t.Run(framing.name+"/"+tc.name, func(t *testing.T) {
				g := newUpstreamProxy(t, brokenDownload(framing.declareLength, tc.partial, tc.stall))
				g.staleStallTimeout = 200 * time.Millisecond
				fpath := writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))
				before := modTime(t, fpath)

				start := time.Now()
				w := getPath(g, artifactPath)
				// well short of the upstream's own limit, so the proxy gave up
				if elapsed := time.Since(start); elapsed > 5*time.Second {
					t.Errorf("request took %v, want the stalled download abandoned", elapsed)
				}
				assertServedStale(t, g, w, fpath, before)
			})
		}
	}
}

// A body that ends without an error but short of Content-Length is not cached.
func TestArtifactHandler_ServeStaleWhenBodyEndsShort(t *testing.T) {
	g := newTestProxy(t)
	g.serveStaleOnError = true
	g.httpClient = okStub(http.Header{"Content-Length": {"100"}}, strings.NewReader("short"))
	fpath := writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))
	before := modTime(t, fpath)

	w := getPath(g, artifactPath)

	assertServedStale(t, g, w, fpath, before)
}

// The stall bound limits the gap between chunks, not the whole download.
func TestArtifactHandler_SlowDownloadIsNotAbandoned(t *testing.T) {
	const chunks = 20
	for _, framing := range framings {
		t.Run(framing.name, func(t *testing.T) {
			g := newUpstreamProxy(t, func(w http.ResponseWriter, r *http.Request) {
				if framing.declareLength {
					w.Header().Set("Content-Length", strconv.Itoa(chunks))
				}
				for range chunks {
					_, _ = io.WriteString(w, "x")
					w.(http.Flusher).Flush()
					time.Sleep(50 * time.Millisecond)
				}
			})
			g.staleStallTimeout = 500 * time.Millisecond // about half the download time
			writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))

			w := getPath(g, artifactPath)

			if w.Code != 200 || w.Body.String() != strings.Repeat("x", chunks) || w.Header().Get("Warning") != "" {
				t.Errorf("response = %d %q warning %q, want the whole new artifact", w.Code, w.Body.String(), w.Header().Get("Warning"))
			}
		})
	}
}

// A refresh with a declared length replaces the file and keeps upstream's type.
func TestArtifactHandler_RefreshWithStaleFallback(t *testing.T) {
	g := newUpstreamProxy(t, completeDownload(true))
	fpath := writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))

	w := getPath(g, artifactPath)

	if w.Code != 200 || w.Body.String() != newArtifact || w.Header().Get("Warning") != "" {
		t.Errorf("response = %d %q warning %q, want the new artifact", w.Code, w.Body.String(), w.Header().Get("Warning"))
	}
	if got := w.Header().Get("Content-Type"); got != "application/x-test-artifact" {
		t.Errorf("Content-Type = %q, want upstream's", got)
	}
	if got, err := os.ReadFile(fpath); err != nil || string(got) != newArtifact {
		t.Errorf("cache file = %q (err %v), want the new artifact", got, err)
	}
	if got := g.metrics.CacheStaleServed.Load(); got != 0 {
		t.Errorf("CacheStaleServed = %d, want 0", got)
	}
	assertNoTempFiles(t, g)
}

// A client that gives up while the new copy is downloading does not stop the
// download, and nothing is counted as served stale.
func TestArtifactHandler_ClientDisconnectStillRefreshes(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	g := newUpstreamProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(newArtifact)))
		_, _ = io.WriteString(w, newArtifact[:3])
		w.(http.Flusher).Flush()
		close(started)
		select {
		case <-release:
			_, _ = io.WriteString(w, newArtifact[3:])
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	fpath := writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))

	// a real server in front, so that the client's connection can be dropped
	router := newTestRouter(g)
	clientGone := make(chan struct{})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		context.AfterFunc(r.Context(), func() { close(clientGone) })
		router.ServeHTTP(w, r)
	}))
	defer front.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, front.URL+artifactPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		if resp, err := front.Client().Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()

	wait := func(ch chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	wait(started, "the upstream download")
	cancel()
	wait(clientDone, "the client to give up")
	wait(clientGone, "the proxy to see the disconnect")
	close(release)
	front.Close() // returns when the handler has finished

	if got, err := os.ReadFile(fpath); err != nil || string(got) != newArtifact {
		t.Errorf("cache file = %q (err %v), want the new artifact", got, err)
	}
	if got := g.metrics.CacheStaleServed.Load(); got != 0 {
		t.Errorf("CacheStaleServed = %d, want 0", got)
	}
	assertNoTempFiles(t, g)
}

// A local error that stops the new copy being saved also falls back.
func TestArtifactHandler_ServeStaleWhenTempFileCannotBeCreated(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	g := newUpstreamProxy(t, completeDownload(true))
	fpath := writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))
	before := modTime(t, fpath)
	downloadDir := filepath.Dir(fpath)
	if err := os.Chmod(downloadDir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(downloadDir, 0700) })

	w := getPath(g, artifactPath)

	assertServedStale(t, g, w, fpath, before)
}

// When a complete new copy cannot be renamed into place it is still sent. With
// no usable fallback, an unknown length keeps returning 500.
func TestArtifactHandler_RenameFails(t *testing.T) {
	// a directory where the cache file belongs makes the rename fail
	blockCacheFile := func(t *testing.T, g *GalaxyProxy) {
		t.Helper()
		fpath := filepath.Join(g.cacheDir, "download", artifactCacheFilename(artifactPath, filepath.Base(artifactPath)))
		if err := os.MkdirAll(fpath, 0700); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-90 * 24 * time.Hour)
		if err := os.Chtimes(fpath, old, old); err != nil {
			t.Fatal(err)
		}
	}
	for _, framing := range framings {
		t.Run(framing.name, func(t *testing.T) {
			g := newUpstreamProxy(t, completeDownload(framing.declareLength))
			blockCacheFile(t, g)

			w := getPath(g, artifactPath)

			if w.Code != 200 || w.Body.String() != newArtifact || w.Header().Get("Warning") != "" {
				t.Errorf("response = %d %q warning %q, want the new artifact", w.Code, w.Body.String(), w.Header().Get("Warning"))
			}
			if got := w.Header().Get("Content-Type"); got != "application/x-test-artifact" {
				t.Errorf("Content-Type = %q, want upstream's", got)
			}
			if got := g.metrics.CacheStaleServed.Load(); got != 0 {
				t.Errorf("CacheStaleServed = %d, want 0", got)
			}
			assertNoTempFiles(t, g)
		})
	}
	t.Run("opted out, chunked", func(t *testing.T) {
		g := newUpstreamProxy(t, completeDownload(false))
		g.serveStaleOnError = false
		blockCacheFile(t, g)

		if w := getPath(g, artifactPath); w.Code != 500 {
			t.Errorf("status = %d, want 500", w.Code)
		}
		assertNoTempFiles(t, g)
	})
}

// Without an expired artifact that may be served, a known length is streamed and
// ends short, an unknown length is a 502, and nothing new is cached.
func TestArtifactHandler_BodyFailsWithoutStaleFallback(t *testing.T) {
	setups := []struct {
		name    string
		enabled bool
		maxAge  time.Duration
		cached  bool
	}{
		{"opted out", false, 0, true},
		{"over max age", true, 24 * time.Hour, true},
		{"nothing cached", true, 0, false},
	}
	for _, framing := range framings {
		for _, tc := range setups {
			t.Run(framing.name+"/"+tc.name, func(t *testing.T) {
				g := newUpstreamProxy(t, brokenDownload(framing.declareLength, "partial", false))
				g.serveStaleOnError = tc.enabled
				g.serveStaleMaxAge = tc.maxAge
				fpath := writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))
				before := modTime(t, fpath)
				if !tc.cached {
					if err := os.Remove(fpath); err != nil {
						t.Fatal(err)
					}
				}

				w := getPath(g, artifactPath)

				if framing.declareLength {
					if w.Code != 200 || w.Body.String() != "partial" {
						t.Errorf("response = %d %q, want a short 200", w.Code, w.Body.String())
					}
				} else if w.Code != 502 {
					t.Errorf("status = %d, want 502", w.Code)
				}
				if w.Header().Get("Warning") != "" || g.metrics.CacheStaleServed.Load() != 0 {
					t.Errorf("response was counted or marked as stale")
				}
				if tc.cached {
					assertUntouched(t, fpath, before)
				} else if _, err := os.Stat(fpath); !os.IsNotExist(err) {
					t.Errorf("a partial download was cached (stat error %v)", err)
				}
				assertNoTempFiles(t, g)
			})
		}
	}
}

// The stall bound applies only when there is an expired artifact to serve.
func TestArtifactHandler_NoStallBoundWithoutStaleFallback(t *testing.T) {
	for _, framing := range framings {
		t.Run(framing.name, func(t *testing.T) {
			g := newUpstreamProxy(t, func(w http.ResponseWriter, r *http.Request) {
				if framing.declareLength {
					w.Header().Set("Content-Length", "2")
				}
				_, _ = io.WriteString(w, "a")
				w.(http.Flusher).Flush()
				time.Sleep(400 * time.Millisecond)
				_, _ = io.WriteString(w, "b")
			})
			g.serveStaleOnError = false
			g.staleStallTimeout = 100 * time.Millisecond
			writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))

			w := getPath(g, artifactPath)

			if w.Code != 200 || w.Body.String() != "ab" {
				t.Errorf("response = %d %q, want 200 ab", w.Code, w.Body.String())
			}
		})
	}
}

// An oversize artifact is refused even when an expired copy exists, whether the
// size is declared or only measured.
func TestArtifactHandler_OversizeIsNotAnsweredStale(t *testing.T) {
	const tooBig = 40*1024*1024 + 1
	cases := []struct {
		name   string
		header http.Header
	}{
		{"declared", http.Header{"Content-Length": {strconv.Itoa(tooBig)}}},
		{"measured", http.Header{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestProxy(t)
			g.serveStaleOnError = true
			g.httpClient = okStub(tc.header, bytes.NewReader(make([]byte, tooBig)))
			fpath := writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))
			before := modTime(t, fpath)

			w := getPath(g, artifactPath)

			if w.Code != 413 || g.metrics.CacheStaleServed.Load() != 0 {
				t.Errorf("status = %d, stale served = %d, want 413 and 0", w.Code, g.metrics.CacheStaleServed.Load())
			}
			assertUntouched(t, fpath, before)
			assertNoTempFiles(t, g)
		})
	}
}

// Concurrent requests for one expired artifact each get a complete file, old or
// new, whether their own download succeeds or fails.
func TestArtifactHandler_ConcurrentRefresh(t *testing.T) {
	var calls atomic.Int32
	g := newUpstreamProxy(t, func(w http.ResponseWriter, r *http.Request) {
		fail := calls.Add(1)%2 == 0
		w.Header().Set("Content-Length", strconv.Itoa(len(newArtifact)))
		_, _ = io.WriteString(w, newArtifact[:3])
		w.(http.Flusher).Flush()
		time.Sleep(20 * time.Millisecond)
		if fail {
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, newArtifact[3:])
	})
	fpath := writeExpiredArtifact(t, g, artifactPath, []byte(oldArtifact))
	router := newTestRouter(g)

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, artifactPath, nil))
			if body := w.Body.String(); w.Code != 200 || (body != oldArtifact && body != newArtifact) {
				t.Errorf("response = %d %q, want 200 with a complete artifact", w.Code, body)
			}
		})
	}
	wg.Wait()

	if got, err := os.ReadFile(fpath); err != nil || string(got) != newArtifact {
		t.Errorf("cache file = %q (err %v), want the new artifact", got, err)
	}
	assertNoTempFiles(t, g)
}
