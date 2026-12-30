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

ascender_galaxy_proxy.go

A configurable reverse proxy for galaxy.ansible.com (or any compatible Ansible Galaxy API server)
with on-disk caching of API responses and artifact downloads.

Features:
- Configurable upstream Galaxy server (default: galaxy.ansible.com)
- On-disk caching with automatic expiration (configurable)
- API token authentication with Authorization header validation
- Prometheus metrics endpoint (/metrics) for monitoring cache performance
- Artifact download caching with 40MB size limit
- Trusted proxy support for behind-the-scenes deployments
- Full support for Galaxy API v1, v2, and v3 endpoints
- Optional cache clearing on startup

Environment variables:
- UPSTREAM_BASEURL: Upstream Galaxy server URL
- URL: External URL of this proxy (e.g. https://galaxy-proxy.example.com). Required.
- QUERY_CACHE_EXPIRE: Cache expiration in days for API queries (default: 1 day)
- ARTIFACT_CACHE_EXPIRE: Cache expiration in days for artifact downloads (default: 30 days)
- GALAXY_API_TOKEN: API token for authentication (if set, all requests must include Authorization header)
- TRUSTED_PROXIES: Comma-separated list of trusted proxy IPs
- DEBUG: Enable debug mode ("true" or "1" for debug, default: "false" for release)
- LOG_FORMAT: Log output format, "text" (default) or "json"
- CLEAR_CACHE_ON_START: If set to "1" or "True", clears cache directory on startup
- MEM_CACHE_SIZE: Maximum items in the in-memory LRU cache (default: 2000)
- HTTP_PROXY: HTTP proxy URL for upstream requests (e.g. http://proxy.example.com:8080)
- SERVE_STALE_ON_ERROR: Answer from an expired cache entry when the upstream request fails (no
  response, HTTP 5XX or 429, or a response body that fails part way) instead of returning the
  error. On by default, "0" or "false" turns it off
- SERVE_STALE_MAX_AGE: Oldest entry, in days (0-365), that may be served stale; 0 or unset means no limit

*/

package main

import (
    "bytes"
    "crypto/sha256"
    "container/list"
    "context"
    "crypto/subtle"
    "encoding/hex"
    "encoding/json"
    "flag"
    "fmt"
    "io"
    "log/slog"
    "net"
    "net/http"
    "net/url"
    "os"
    "os/signal"
    "path/filepath"
    "runtime/debug"
    "sort"
    "strconv"
    "strings"
    "sync"
    "sync/atomic"
    "syscall"
    "time"

    "github.com/gin-gonic/gin"
    "golang.org/x/sync/singleflight"
)

var (
    appName    = "Ascender Galaxy Proxy"
    // appVersion is set at build time with -ldflags "-X main.appVersion=...";
    // the Dockerfile takes it from the VERSION build arg.
    appVersion = "dev"
)

const defaultCacheDir = ".cache"

// redactProxyURLForLogging returns a sanitized proxy URL for logging, redacting userinfo.
// This prevents credentials from leaking into logs.
func redactProxyURLForLogging(proxyURL string) string {
    u, err := url.Parse(proxyURL)
    if err != nil {
        return "<invalid>"
    }
    // Construct scheme://host[:port] without userinfo
    if u.Host == "" {
        return "<invalid>"
    }
    sanitized := u.Scheme + "://" + u.Host
    return sanitized
}

// newHTTPClient creates an HTTP client with transport timeouts
// to prevent hanging on upstream requests.
// If proxyURL is provided, the client will route requests through the specified HTTP proxy.
func newHTTPClient(proxyURL string) *http.Client {
    transport := &http.Transport{
        DialContext: (&net.Dialer{
            Timeout:   30 * time.Second,
            KeepAlive: 30 * time.Second,
        }).DialContext,
        TLSHandshakeTimeout:   30 * time.Second,
        ResponseHeaderTimeout: 30 * time.Second,
        IdleConnTimeout:       90 * time.Second,
        MaxIdleConnsPerHost:   20, // Increase from default 2 since all requests go to one upstream
        MaxConnsPerHost:       50, // Bound total concurrent connections to upstream
    }

    // Configure HTTP proxy if provided
    if proxyURL != "" {
        parsedURL, err := url.Parse(proxyURL)
        if err != nil {
            sanitizedURL := redactProxyURLForLogging(proxyURL)
            slog.Warn("Invalid HTTP_PROXY URL, ignoring proxy configuration", "proxyURL", sanitizedURL, "error", err)
        } else if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
            // Validate proxy scheme
            sanitizedURL := redactProxyURLForLogging(proxyURL)
            slog.Warn("HTTP_PROXY URL has invalid scheme, must be http or https", "proxyURL", sanitizedURL, "scheme", parsedURL.Scheme)
        } else if parsedURL.Host == "" {
            // Validate proxy host
            slog.Warn("HTTP_PROXY URL has no host, ignoring proxy configuration")
        } else {
            // Proxy is valid, configure it
            transport.Proxy = http.ProxyURL(parsedURL)
            sanitizedURL := redactProxyURLForLogging(proxyURL)
            slog.Info("HTTP proxy configured", "proxyURL", sanitizedURL)
        }
    }

    return &http.Client{
        Timeout:   5 * time.Minute, // Overall request timeout to prevent slow-drip attacks
        Transport: transport,
    }
}

// GalaxyProxy holds all mutable state for the proxy, enabling dependency
// injection and testability instead of relying on package-level globals.
type GalaxyProxy struct {
    upstreamBaseURL          string
    upstreamBaseURLBytes     []byte // cached for bytes.Replace performance
    upstreamBaseURLInJSON    []byte // cached as `"<url>` for JSON-context URL rewriting
    baseURL                 string // external URL of this proxy (from URL env var)
    apiToken                 string
    cacheDir             string
    metricsFile          string
    metrics              Metrics
    metricsWriteMu       sync.Mutex
    pendingMetricWrites  atomic.Int64
    requestGroup         singleflight.Group
    memCache             *lruCache
    queryCacheExpire     time.Duration
    artifactCacheExpire  time.Duration
    serveStaleOnError    bool          // answer from an expired entry when the upstream request fails
    serveStaleMaxAge     time.Duration // oldest entry served stale; 0 means no limit
    staleStallTimeout    time.Duration // longest silence in a download that has a stale fallback; 0 means no bound
    httpClient           *http.Client
    done                 chan struct{} // signals background goroutines to stop
}

// RawBytes is a []byte type that marshals/unmarshals as a JSON string
// instead of base64, avoiding unnecessary string<->[]byte conversions in the hot path.
type RawBytes []byte

func (r RawBytes) MarshalJSON() ([]byte, error) {
    return json.Marshal(string(r))
}

func (r *RawBytes) UnmarshalJSON(data []byte) error {
    var s string
    if err := json.Unmarshal(data, &s); err != nil {
        return err
    }
    *r = RawBytes(s)
    return nil
}

// GalaxyResponse represents a cached upstream response.
// Headers are stored as http.Header (map[string][]string) to avoid repeated
// JSON marshal/unmarshal overhead on every cache hit.
type GalaxyResponse struct {
    Code    int
    Url     string
    Headers http.Header
    Body    RawBytes
    Fetched string
    Stale   bool `json:"-"` // set when answered from an expired entry; never stored on disk
}

type Metrics struct {
    CacheHits                       atomic.Int64
    CacheExpires                    atomic.Int64
    CacheMisses                     atomic.Int64
    CacheStaleServed                atomic.Int64
    UpstreamSuccess                 atomic.Int64
    UpstreamClientErrors            atomic.Int64
    UpstreamServerErrors            atomic.Int64
    UpstreamNoResponse              atomic.Int64
    TotalUpstreamResponseTimeMicros atomic.Int64
    TotalCacheHitResponseTimeMicros atomic.Int64
}

// metricsSnapshot is a plain struct for JSON serialization of atomic metrics
type metricsSnapshot struct {
    CacheHits                 int64   `json:"CacheHits"`
    CacheExpires              int64   `json:"CacheExpires"`
    CacheMisses               int64   `json:"CacheMisses"`
    CacheStaleServed          int64   `json:"CacheStaleServed"`
    UpstreamSuccess           int64   `json:"UpstreamSuccess"`
    UpstreamClientErrors      int64   `json:"UpstreamClientErrors"`
    UpstreamServerErrors      int64   `json:"UpstreamServerErrors"`
    UpstreamNoResponse        int64   `json:"UpstreamNoResponse"`
    TotalUpstreamResponseTime float64 `json:"TotalUpstreamResponseTime"`
    TotalCacheHitResponseTime float64 `json:"TotalCacheHitResponseTime"`
}

func (m *Metrics) snapshot() metricsSnapshot {
    return metricsSnapshot{
        CacheHits:                 m.CacheHits.Load(),
        CacheExpires:              m.CacheExpires.Load(),
        CacheMisses:               m.CacheMisses.Load(),
        CacheStaleServed:          m.CacheStaleServed.Load(),
        UpstreamSuccess:           m.UpstreamSuccess.Load(),
        UpstreamClientErrors:      m.UpstreamClientErrors.Load(),
        UpstreamServerErrors:      m.UpstreamServerErrors.Load(),
        UpstreamNoResponse:        m.UpstreamNoResponse.Load(),
        TotalUpstreamResponseTime: float64(m.TotalUpstreamResponseTimeMicros.Load()) / 1e6,
        TotalCacheHitResponseTime: float64(m.TotalCacheHitResponseTimeMicros.Load()) / 1e6,
    }
}

func (m *Metrics) restore(s metricsSnapshot) {
    m.CacheHits.Store(s.CacheHits)
    m.CacheExpires.Store(s.CacheExpires)
    m.CacheMisses.Store(s.CacheMisses)
    m.CacheStaleServed.Store(s.CacheStaleServed)
    m.UpstreamSuccess.Store(s.UpstreamSuccess)
    m.UpstreamClientErrors.Store(s.UpstreamClientErrors)
    m.UpstreamServerErrors.Store(s.UpstreamServerErrors)
    m.UpstreamNoResponse.Store(s.UpstreamNoResponse)
    m.TotalUpstreamResponseTimeMicros.Store(int64(s.TotalUpstreamResponseTime * 1e6))
    m.TotalCacheHitResponseTimeMicros.Store(int64(s.TotalCacheHitResponseTime * 1e6))
}

func (m *Metrics) reset() {
    m.CacheHits.Store(0)
    m.CacheExpires.Store(0)
    m.CacheMisses.Store(0)
    m.CacheStaleServed.Store(0)
    m.UpstreamSuccess.Store(0)
    m.UpstreamClientErrors.Store(0)
    m.UpstreamServerErrors.Store(0)
    m.UpstreamNoResponse.Store(0)
    m.TotalUpstreamResponseTimeMicros.Store(0)
    m.TotalCacheHitResponseTimeMicros.Store(0)
}

// Package-level hop-by-hop header lookup (immutable, no per-instance state needed)
var hopByHopHeaders = map[string]bool{
    "Connection":           true,
    "Keep-Alive":           true,
    "Proxy-Authenticate":   true,
    "Proxy-Authorization":  true,
    "TE":                   true,
    "Trailer":              true,
    "Transfer-Encoding":    true,
    "Upgrade":              true,
    "Content-Length":       true, // Also filter Content-Length since body is rewritten
}

// In-memory LRU cache for upstream API responses
type lruCache struct {
    mu       sync.Mutex
    maxItems int
    items    map[string]*list.Element
    order    *list.List
}

type lruEntry struct {
    key      string
    value    GalaxyResponse
    cachedAt time.Time
}

func newLRUCache(maxItems int) *lruCache {
    return &lruCache{
        maxItems: maxItems,
        items:    make(map[string]*list.Element),
        order:    list.New(),
    }
}

func (c *lruCache) Get(key string, maxAge time.Duration) (GalaxyResponse, bool) {
    c.mu.Lock()
    defer c.mu.Unlock()
    if elem, ok := c.items[key]; ok {
        entry := elem.Value.(*lruEntry)
        if time.Since(entry.cachedAt) > maxAge {
            // Expired, evict from cache
            c.order.Remove(elem)
            delete(c.items, key)
            return GalaxyResponse{}, false
        }
        c.order.MoveToFront(elem)
        return entry.value, true
    }
    return GalaxyResponse{}, false
}

func (c *lruCache) Put(key string, value GalaxyResponse) {
    c.PutAt(key, value, time.Now())
}

// PutAt is like Put but records cachedAt instead of time.Now(), so an entry
// loaded from disk keeps the disk file's age (its mtime).
func (c *lruCache) PutAt(key string, value GalaxyResponse, cachedAt time.Time) {
    c.mu.Lock()
    defer c.mu.Unlock()
    if elem, ok := c.items[key]; ok {
        c.order.MoveToFront(elem)
        entry := elem.Value.(*lruEntry)
        entry.value = value
        entry.cachedAt = cachedAt
        return
    }
    // Evict oldest if at capacity
    if c.order.Len() >= c.maxItems {
        oldest := c.order.Back()
        if oldest != nil {
            c.order.Remove(oldest)
            delete(c.items, oldest.Value.(*lruEntry).key)
        }
    }
    entry := &lruEntry{key: key, value: value, cachedAt: cachedAt}
    elem := c.order.PushFront(entry)
    c.items[key] = elem
}

func (c *lruCache) Clear() {
    c.mu.Lock()
    defer c.mu.Unlock()
    c.items = make(map[string]*list.Element)
    c.order.Init()
}

func getMemCacheSize() int {
    value := os.Getenv("MEM_CACHE_SIZE")
    if value == "" {
        return 2000
    }
    size, err := strconv.Atoi(value)
    if err != nil || size <= 0 {
        return 2000
    }
    return size
}

// ── Configuration helpers ───────────────────────────────────────────

func getUpstreamBaseURL() string {
    fallback := "https://galaxy.ansible.com"
    value := os.Getenv("UPSTREAM_BASEURL")
    if len(value) == 0 {
        return fallback
    }
    parsed, err := url.Parse(value)
    if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
        slog.Warn("Invalid UPSTREAM_BASEURL, using fallback",
            "value", value, "fallback", fallback)
        return fallback
    }
    return strings.TrimRight(value, "/")
}

func getCacheExpire(envVar string, defaultDays int) time.Duration {
    fallback := time.Duration(defaultDays) * 24 * time.Hour
    value := os.Getenv(envVar)
    if value == "" {
        return fallback
    }
    result, err := strconv.Atoi(value)
    if err != nil {
        return fallback
    }
    const maxDays = 365
    if result < 0 || result > maxDays {
        slog.Warn("Cache expiry out of range, using default",
            "env", envVar, "value", result, "max", maxDays, "default", defaultDays)
        return fallback
    }
    return time.Duration(result) * 24 * time.Hour
}

func getAPIToken() string {
    return os.Getenv("GALAXY_API_TOKEN")
}

// getBaseURL reads and validates the URL environment variable.
// It must be a valid HTTP or HTTPS URL. Returns the URL with any trailing slash removed.
func getBaseURL() (string, error) {
    value := os.Getenv("URL")
    if value == "" {
        return "", fmt.Errorf("URL environment variable is required but not set")
    }
    parsed, err := url.Parse(value)
    if err != nil {
        return "", fmt.Errorf("URL is not a valid URL: %w", err)
    }
    if parsed.Scheme != "http" && parsed.Scheme != "https" {
        return "", fmt.Errorf("URL must use http or https scheme, got %q", parsed.Scheme)
    }
    if parsed.Host == "" {
        return "", fmt.Errorf("URL must include a host")
    }
    return strings.TrimRight(value, "/"), nil
}

func isDebugMode() bool {
    value := os.Getenv("DEBUG")
    return value == "1" || strings.EqualFold(value, "true")
}

// useJSONLogs reports whether LOG_FORMAT selects JSON output. Any other value means text.
func useJSONLogs() bool {
    return strings.EqualFold(strings.TrimSpace(os.Getenv("LOG_FORMAT")), "json")
}

// setupJSONLogging routes all log output (application, Gin, and net/http) through
// a JSON slog handler, one object per line on stderr.
func setupJSONLogging(debug bool) {
    level := slog.LevelInfo
    if debug {
        level = slog.LevelDebug
    }
    slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

    // Gin's debug output (startup warnings, route table) only prints in debug mode
    gin.DebugPrintFunc = func(format string, values ...any) {
        msg := strings.TrimSpace(fmt.Sprintf(format, values...))
        msg = strings.TrimSpace(strings.TrimPrefix(msg, "[WARNING]"))
        slog.Debug(msg, "source", "gin")
    }
    gin.DebugPrintRouteFunc = func(httpMethod, absolutePath, handlerName string, nuHandlers int) {
        slog.Debug("Route registered", "source", "gin",
            "method", httpMethod, "path", absolutePath, "handler", handlerName, "handlers", nuHandlers)
    }
}

// slogRequestLogger replaces gin.Logger() when JSON logging is enabled.
func slogRequestLogger() gin.HandlerFunc {
    return func(c *gin.Context) {
        start := time.Now()
        path := c.Request.URL.Path
        query := c.Request.URL.RawQuery

        c.Next()

        status := c.Writer.Status()
        level := slog.LevelInfo
        switch {
        case status >= 500:
            level = slog.LevelError
        case status >= 400:
            level = slog.LevelWarn
        }
        attrs := []slog.Attr{
            slog.Int("status", status),
            slog.String("method", c.Request.Method),
            slog.String("path", path),
            slog.String("query", query),
            slog.String("clientIP", c.ClientIP()),
            slog.Float64("latencyMs", float64(time.Since(start).Microseconds())/1000),
            slog.Int("bytes", c.Writer.Size()),
            slog.String("userAgent", c.Request.UserAgent()),
        }
        if errs := c.Errors.ByType(gin.ErrorTypePrivate).String(); errs != "" {
            attrs = append(attrs, slog.String("errors", errs))
        }
        slog.LogAttrs(c.Request.Context(), level, "Request", attrs...)
    }
}

// slogRecovery replaces gin.Recovery() when JSON logging is enabled.
func slogRecovery() gin.HandlerFunc {
    return gin.CustomRecoveryWithWriter(nil, func(c *gin.Context, err any) {
        slog.Error("Panic recovered", "error", err, "path", c.Request.URL.Path, "stack", string(debug.Stack()))
        c.AbortWithStatus(http.StatusInternalServerError)
    })
}

func shouldClearCacheOnStart() bool {
    value := os.Getenv("CLEAR_CACHE_ON_START")
    return value == "1" || strings.EqualFold(value, "true")
}

// shouldServeStaleOnError reports whether stale answers are enabled. They are on
// unless SERVE_STALE_ON_ERROR is "0" or "false". An empty value counts as unset,
// because the example deployment files pass the variable through empty.
func shouldServeStaleOnError() bool {
    value := os.Getenv("SERVE_STALE_ON_ERROR")
    return value != "0" && !strings.EqualFold(value, "false")
}

// staleEligible reports whether a failed upstream attempt may be answered with an
// expired cache entry. status is the upstream HTTP status, or 0 when no response
// arrived. 5XX and 429 are transient. Any other 4XX (404, 410, 401, 403) is an
// answer from upstream, not a failure, and is passed through.
func staleEligible(status int) bool {
    return status == 0 || status == http.StatusTooManyRequests || status >= 500
}

// staleAllowed reports whether an expired entry of the given age may be served.
func (g *GalaxyProxy) staleAllowed(age time.Duration) bool {
    if !g.serveStaleOnError {
        return false
    }
    return g.serveStaleMaxAge == 0 || age <= g.serveStaleMaxAge
}

// ── Cache / metrics methods on GalaxyProxy ──────────────────────────

func (g *GalaxyProxy) clearCacheDirectory() error {
    entries, err := os.ReadDir(g.cacheDir)
    if err != nil {
        if os.IsNotExist(err) {
            return nil
        }
        return err
    }

    for _, entry := range entries {
        path := filepath.Join(g.cacheDir, entry.Name())
        if entry.IsDir() {
            if err := os.RemoveAll(path); err != nil {
                return err
            }
        } else {
            if err := os.Remove(path); err != nil {
                return err
            }
        }
    }
    return nil
}

func (g *GalaxyProxy) loadMetrics() {
    data, err := os.ReadFile(g.metricsFile)
    if err != nil {
        return
    }
    var s metricsSnapshot
    if err := json.Unmarshal(data, &s); err != nil {
        slog.Error("Error loading metrics", "error", err)
        return
    }
    g.metrics.restore(s)
}

func (g *GalaxyProxy) saveMetrics() {
    g.metricsWriteMu.Lock()
    defer g.metricsWriteMu.Unlock()

    s := g.metrics.snapshot()
    data, err := json.Marshal(s)
    if err != nil {
        slog.Error("Error marshaling metrics", "error", err)
        return
    }
    if err := os.WriteFile(g.metricsFile, data, 0600); err != nil {
        slog.Error("Error writing metrics", "error", err)
    }
    g.pendingMetricWrites.Store(0)
}

// flushMetricsToDisk writes current metrics to disk, using a write mutex
// to prevent concurrent file writes while keeping metric increments lock-free.
func (g *GalaxyProxy) flushMetricsToDisk() {
    if g.pendingMetricWrites.Load() == 0 {
        return
    }
    g.metricsWriteMu.Lock()
    defer g.metricsWriteMu.Unlock()

    s := g.metrics.snapshot()
    g.pendingMetricWrites.Store(0)
    data, err := json.Marshal(s)
    if err != nil {
        slog.Error("Error marshaling metrics", "error", err)
        return
    }
    if err := os.WriteFile(g.metricsFile, data, 0600); err != nil {
        slog.Error("Error writing metrics", "error", err)
    }
}

// incrementMetric increments the named metric counter.
// Metrics are flushed to disk by a background goroutine; no synchronous
// disk I/O occurs in the request hot path.
func (g *GalaxyProxy) incrementMetric(metricType string) {
    switch metricType {
    case "hit":
        g.metrics.CacheHits.Add(1)
    case "expire":
        g.metrics.CacheExpires.Add(1)
    case "miss":
        g.metrics.CacheMisses.Add(1)
    case "stale_served":
        g.metrics.CacheStaleServed.Add(1)
    case "upstream_success":
        g.metrics.UpstreamSuccess.Add(1)
    case "upstream_client_error":
        g.metrics.UpstreamClientErrors.Add(1)
    case "upstream_server_error":
        g.metrics.UpstreamServerErrors.Add(1)
    case "upstream_no_response":
        g.metrics.UpstreamNoResponse.Add(1)
    }
    g.pendingMetricWrites.Add(1)
}

func (g *GalaxyProxy) addResponseTime(metricType string, responseTime float64) {
    micros := int64(responseTime * 1e6)
    switch metricType {
    case "upstream":
        g.metrics.TotalUpstreamResponseTimeMicros.Add(micros)
    case "cache_hit":
        g.metrics.TotalCacheHitResponseTimeMicros.Add(micros)
    }
    g.pendingMetricWrites.Add(1)
}

// isHopByHopHeader checks if a header is a hop-by-hop header that should not be forwarded
func isHopByHopHeader(name string) bool {
    return hopByHopHeaders[name]
}

// cacheKey returns the hex-encoded SHA-256 digest of s, used as the cache key
// (and cache file name) for upstream URLs and artifact paths.
func cacheKey(s string) string {
    sum := sha256.Sum256([]byte(s))
    return hex.EncodeToString(sum[:])
}

// ── Core proxy logic ────────────────────────────────────────────────

// rewriteBodyURLs replaces the upstream base URL with rhost in a JSON response body.
// Replacement is scoped to JSON string contexts (the upstream URL must be immediately
// preceded by a double-quote character) so documentation strings, example text, and
// other non-URL fields are left untouched. A json.Valid check acts as a safety net:
// if the replacement somehow produced malformed JSON the original body is returned.
func (g *GalaxyProxy) rewriteBodyURLs(body RawBytes, rhost string) RawBytes {
    if !bytes.Contains(body, g.upstreamBaseURLInJSON) {
        return body // fast path: nothing to rewrite
    }
    // Prepend '"' to rhost so the replacement stays within the JSON string context.
    rhostInJSON := make([]byte, 0, 1+len(rhost))
    rhostInJSON = append(rhostInJSON, '"')
    rhostInJSON = append(rhostInJSON, rhost...)
    result := bytes.ReplaceAll(body, g.upstreamBaseURLInJSON, rhostInJSON)
    if !json.Valid(result) {
        slog.Warn("URL rewrite produced invalid JSON; returning original body", "rhost", rhost)
        return body
    }
    return result
}

func (g *GalaxyProxy) getUpstreamURL(rhost string, urlPath string, queryParams url.Values) GalaxyResponse {

    /*****************************************************
     *  Get a request from cache or forward to upstream
     *  Uses in-memory LRU cache -> disk cache -> upstream
     *  with singleflight to deduplicate concurrent fetches
     ****************************************************/

    // assemble the url
    upstreamURL := g.upstreamBaseURL + urlPath
    paramString := queryParams.Encode()
    if len(paramString) > 0 {
        upstreamURL += "?" + paramString
    }

    // key the cache on a hash of the full upstream url
    fhash := cacheKey(upstreamURL)

    // Fast path: check in-memory LRU cache (avoids all disk I/O).
    // The stored Url must match exactly; anything else is treated as a miss.
    t := time.Now()
    if cached, ok := g.memCache.Get(fhash, g.queryCacheExpire); ok && cached.Url == upstreamURL {
        slog.Info("Memory cache hit", "url", upstreamURL)
        g.incrementMetric("hit")
        resp := cached
        resp.Body = g.rewriteBodyURLs(resp.Body, rhost)
        g.addResponseTime("cache_hit", time.Since(t).Seconds())
        return resp
    }

    // Slow path: use singleflight to deduplicate concurrent requests for the same URL
    fprefix := fhash[0:3]
    fdir := filepath.Join(g.cacheDir, fprefix)
    fname := filepath.Join(fdir, fhash+".json")

    result, err, _ := g.requestGroup.Do(upstreamURL, func() (interface{}, error) {
        return g.fetchAndCache(upstreamURL, fhash, fdir, fname), nil
    })
    if err != nil {
        slog.Error("Unexpected error in singleflight group", "url", upstreamURL, "error", err)
        return GalaxyResponse{Code: 502}
    }

    resp := result.(GalaxyResponse)
    resp.Body = g.rewriteBodyURLs(resp.Body, rhost)
    return resp
}

// fetchAndCache checks disk cache, then fetches from upstream if needed.
// Results are stored in both the disk cache and the in-memory LRU cache.
func (g *GalaxyProxy) fetchAndCache(upstreamURL string, fhash string, fdir string, fname string) GalaxyResponse {

    // make cache directory if not exists (0700 to restrict access to proxy user)
    if err := os.MkdirAll(fdir, 0700); err != nil {
        slog.Error("Error creating cache directory", "path", fdir, "error", err)
        return GalaxyResponse{Code: 500}
    }

    // An expired entry stays on disk until a new copy replaces it. It is the
    // fallback when SERVE_STALE_ON_ERROR is on and the upstream fetch fails.
    haveStale := false
    var staleAge time.Duration

    // check disk cache
    if fileInfo, err := os.Stat(fname); err == nil {
        fileAge := time.Since(fileInfo.ModTime())
        if fileAge > g.queryCacheExpire {
            slog.Info("Disk cache expired", "url", upstreamURL, "path", fname)
            g.incrementMetric("expire")
            // Do not remove the file here. An expired entry is replaced atomically
            // (temp file + rename) only after a successful upstream response, so an
            // upstream failure leaves the last good copy on disk.
            haveStale = true
            staleAge = fileAge
        } else {
            t := time.Now()
            if byteValue, err := os.ReadFile(fname); err != nil {
                slog.Error("Error reading cache file", "path", fname, "error", err)
                _ = os.Remove(fname)
            } else {
                var resp GalaxyResponse
                if err := json.Unmarshal(byteValue, &resp); err != nil {
                    // Incompatible cache format (e.g. old headers-as-string format); re-fetch
                    slog.Warn("Incompatible cache file, re-fetching", "path", fname, "error", err)
                    _ = os.Remove(fname)
                } else if resp.Url != upstreamURL {
                    // Entry was stored for a different URL; re-fetch
                    slog.Warn("Cache file URL mismatch, re-fetching", "path", fname, "url", upstreamURL, "cachedUrl", resp.Url)
                    _ = os.Remove(fname)
                } else {
                    slog.Info("Disk cache hit", "url", upstreamURL, "path", fname)
                    g.incrementMetric("hit")
                    g.addResponseTime("cache_hit", time.Since(t).Seconds())
                    // keep the disk age; Put would give the memory copy a fresh lifetime
                    g.memCache.PutAt(fhash, resp, fileInfo.ModTime())
                    return resp
                }
            }
        }
    }

    // serveStale answers a failed upstream fetch with the expired disk entry, when
    // SERVE_STALE_ON_ERROR allows it. status is the upstream HTTP status, or 0 when
    // there was no response. The stale copy is not put in the memory cache, so
    // every request retries upstream.
    serveStale := func(status int, reason string) (GalaxyResponse, bool) {
        if !haveStale || !g.staleAllowed(staleAge) || !staleEligible(status) {
            return GalaxyResponse{}, false
        }
        byteValue, err := os.ReadFile(fname)
        if err != nil {
            return GalaxyResponse{}, false
        }
        var stale GalaxyResponse
        if err := json.Unmarshal(byteValue, &stale); err != nil || stale.Url != upstreamURL {
            return GalaxyResponse{}, false
        }
        slog.Warn("Serving stale cache entry, upstream failed", "url", upstreamURL, "path", fname,
            "age", staleAge.Round(time.Second).String(), "reason", reason)
        g.incrementMetric("stale_served")
        stale.Stale = true
        return stale, true
    }

    // fetch from upstream
    slog.Info("Cache miss", "url", upstreamURL, "path", fname)
    g.incrementMetric("miss")
    t1 := time.Now()
    uresp, err := g.httpClient.Get(upstreamURL)
    if err != nil {
        slog.Error("Error fetching upstream", "url", upstreamURL, "error", err)
        g.addResponseTime("upstream", time.Since(t1).Seconds())
        g.incrementMetric("upstream_no_response")
        if stale, ok := serveStale(0, err.Error()); ok {
            return stale
        }
        return GalaxyResponse{Code: 502}
    }
    defer func() { _ = uresp.Body.Close() }()

    // check HTTP status - accept any 2XX as success.
    // Note: the http.Client follows redirects automatically (up to 10), so 3XX responses
    // are transparent in normal operation. A 3XX here would only occur in an edge case
    // (e.g. a redirect loop is caught as an error above), but is handled explicitly below.
    if uresp.StatusCode < 200 || uresp.StatusCode >= 300 {
        slog.Warn("Upstream returned non-2XX status", "status", uresp.StatusCode, "url", upstreamURL)
        if uresp.StatusCode >= 500 {
            g.incrementMetric("upstream_server_error")
        } else if uresp.StatusCode >= 400 {
            g.incrementMetric("upstream_client_error")
        } else if uresp.StatusCode >= 300 {
            // Unexpected redirect not followed by the HTTP client
            g.incrementMetric("upstream_client_error")
        }
        if stale, ok := serveStale(uresp.StatusCode, fmt.Sprintf("upstream status %d", uresp.StatusCode)); ok {
            g.addResponseTime("upstream", time.Since(t1).Seconds())
            return stale
        }
        const maxErrorBodySize = 1 * 1024 * 1024 // 1MB limit for error responses
        errBody, readErr := io.ReadAll(io.LimitReader(uresp.Body, maxErrorBodySize))
        g.addResponseTime("upstream", time.Since(t1).Seconds())
        if readErr != nil {
            slog.Error("Error reading upstream error body", "url", upstreamURL, "error", readErr)
            return GalaxyResponse{Code: uresp.StatusCode}
        }
        return GalaxyResponse{Code: uresp.StatusCode, Body: errBody}
    }
    g.incrementMetric("upstream_success")

    // read the body with a size limit to prevent OOM from oversized upstream responses
    const maxAPIResponseSize = 40 * 1024 * 1024 // 40MB
    body, err := io.ReadAll(io.LimitReader(uresp.Body, maxAPIResponseSize+1))
    g.addResponseTime("upstream", time.Since(t1).Seconds())
    if err != nil {
        slog.Error("Error reading response body", "error", err)
        if stale, ok := serveStale(0, err.Error()); ok {
            return stale
        }
        return GalaxyResponse{Code: 502}
    }
    if int64(len(body)) > maxAPIResponseSize {
        slog.Warn("Upstream response exceeds size limit", "url", upstreamURL, "limit", maxAPIResponseSize)
        return GalaxyResponse{Code: 502}
    }

    // sanitize headers before caching - remove Authorization and hop-by-hop headers
    headersForCache := uresp.Header.Clone()
    headersForCache.Del("Authorization")
    for key := range headersForCache {
        if isHopByHopHeader(key) {
            headersForCache.Del(key)
        }
    }

    // construct the response for caching (store with upstreamBaseURL intact for stability)
    resp := GalaxyResponse{
        Code:    uresp.StatusCode,
        Headers: headersForCache,
        Body:    body,
        Url:     upstreamURL,
        Fetched: time.Now().Format(time.RFC3339),
    }

    // store response on disk atomically via temp file + rename
    fileJson, err := json.Marshal(resp)
    if err != nil {
        slog.Error("Error marshaling response", "error", err)
    } else {
        tmpFile, tmpErr := os.CreateTemp(fdir, ".tmp-")
        if tmpErr != nil {
            slog.Error("Error creating temp cache file", "error", tmpErr)
        } else {
            tmpPath := tmpFile.Name()
            if _, writeErr := tmpFile.Write(fileJson); writeErr != nil {
                _ = tmpFile.Close()
                if removeErr := os.Remove(tmpPath); removeErr != nil {
                    slog.Warn("Failed to remove temp cache file", "path", tmpPath, "error", removeErr)
                }
                slog.Error("Error writing temp cache file", "path", tmpPath, "error", writeErr)
            } else {
                if closeErr := tmpFile.Close(); closeErr != nil {
                    if removeErr := os.Remove(tmpPath); removeErr != nil {
                        slog.Warn("Failed to remove temp cache file", "path", tmpPath, "error", removeErr)
                    }
                    slog.Error("Error closing temp cache file", "path", tmpPath, "error", closeErr)
                } else if renameErr := os.Rename(tmpPath, fname); renameErr != nil {
                    if removeErr := os.Remove(tmpPath); removeErr != nil {
                        slog.Warn("Failed to remove temp cache file", "path", tmpPath, "error", removeErr)
                    }
                    slog.Error("Error renaming cache file", "path", fname, "error", renameErr)
                }
            }
        }
    }

    // Store in memory cache
    g.memCache.Put(fhash, resp)
    return resp
}

// ── HTTP handlers ───────────────────────────────────────────────────

func (g *GalaxyProxy) Api(c *gin.Context) {
    c.JSON(200, gin.H{
        "available_versions": gin.H{
            "v1": "v1/",
            "v2": "v2/",
            "v3": "v3/",
        },
        "current_version": "v1",
        "description":     "Galaxy Proxy",
    })
}

func (g *GalaxyProxy) MetricsHandler(c *gin.Context) {
    snap := g.metrics.snapshot()

    upstreamCount := snap.UpstreamSuccess + snap.UpstreamClientErrors + snap.UpstreamServerErrors + snap.UpstreamNoResponse
    var avgUpstreamTime float64
    if upstreamCount > 0 {
        avgUpstreamTime = snap.TotalUpstreamResponseTime / float64(upstreamCount)
    }

    var avgCacheHitTime float64
    if snap.CacheHits > 0 {
        avgCacheHitTime = snap.TotalCacheHitResponseTime / float64(snap.CacheHits)
    }

    // Build Prometheus-format metrics using strings.Builder (avoids large fmt.Sprintf allocation)
    var b strings.Builder
    b.Grow(2048)

    writeCounter := func(name, help string, value int64) {
        b.WriteString("# HELP ")
        b.WriteString(name)
        b.WriteByte(' ')
        b.WriteString(help)
        b.WriteByte('\n')
        b.WriteString("# TYPE ")
        b.WriteString(name)
        b.WriteString(" counter\n")
        b.WriteString(name)
        b.WriteByte(' ')
        b.WriteString(strconv.FormatInt(value, 10))
        b.WriteByte('\n')
    }

    writeGauge := func(name, help string, value float64) {
        b.WriteString("# HELP ")
        b.WriteString(name)
        b.WriteByte(' ')
        b.WriteString(help)
        b.WriteByte('\n')
        b.WriteString("# TYPE ")
        b.WriteString(name)
        b.WriteString(" gauge\n")
        b.WriteString(name)
        b.WriteByte(' ')
        b.WriteString(strconv.FormatFloat(value, 'f', 4, 64))
        b.WriteByte('\n')
    }

    writeCounter("galaxy_proxy_cache_hits_total", "Total number of cache hits", snap.CacheHits)
    writeCounter("galaxy_proxy_cache_expires_total", "Total number of expired cache entries", snap.CacheExpires)
    writeCounter("galaxy_proxy_cache_misses_total", "Total number of cache misses", snap.CacheMisses)
    writeCounter("galaxy_proxy_cache_stale_served_total", "Total number of expired cache entries served because they could not be refreshed from upstream", snap.CacheStaleServed)
    writeCounter("galaxy_proxy_upstream_success_total", "Total number of successful upstream responses (HTTP 200)", snap.UpstreamSuccess)
    writeCounter("galaxy_proxy_upstream_server_4XX_errors_total", "Total number of upstream client errors (HTTP 400-499)", snap.UpstreamClientErrors)
    writeCounter("galaxy_proxy_upstream_server_5XX_errors_total", "Total number of upstream server errors (HTTP 500-599)", snap.UpstreamServerErrors)
    writeCounter("galaxy_proxy_upstream_no_response_total", "Total number of failed upstream requests (no response)", snap.UpstreamNoResponse)
    writeGauge("galaxy_proxy_upstream_avg_response_seconds", "Average response time for upstream requests in seconds", avgUpstreamTime)
    writeGauge("galaxy_proxy_cache_hit_avg_response_seconds", "Average response time for cache hits in seconds", avgCacheHitTime)

    c.String(200, b.String())
}

// ── Query parameter validation ──────────────────────────────────────

// queryParamRule describes one accepted query parameter.
type queryParamRule struct {
    numeric bool // value must be a non-negative integer
    multi   bool // parameter may be repeated (upstream reads it as a list)
}

const (
    maxQueryValueLen      = 256 // longest accepted value of a single parameter
    maxQueryMultiValues   = 10  // most values accepted for a repeatable parameter
    maxQueryNumericDigits = 9
)

var (
    numericParam = queryParamRule{numeric: true}
    stringParam  = queryParamRule{}
    multiParam   = queryParamRule{multi: true}

    // v1/v2 pagination (page-number style, as in Galaxy's next links).
    pageQueryParams = map[string]queryParamRule{
        "page":      numericParam,
        "page_size": numericParam,
    }

    // v1 role lookup: ansible-galaxy sends ?owner__username=<user>&name=<role>.
    v1RoleListQueryParams = map[string]queryParamRule{
        "page":            numericParam,
        "page_size":       numericParam,
        "owner__username": stringParam,
        "name":            stringParam,
    }

    // v3 pagination (limit/offset style, as in Galaxy's links.next).
    limitOffsetQueryParams = map[string]queryParamRule{
        "limit":  numericParam,
        "offset": numericParam,
    }

    // v3 collection-version search: the filters of pulp_ansible's
    // CollectionVersionSearchFilter, plus pagination.
    v3SearchQueryParams = map[string]queryParamRule{
        "limit":                  numericParam,
        "offset":                 numericParam,
        "name":                   stringParam,
        "namespace":              stringParam,
        "version":                stringParam,
        "version_range":          stringParam,
        "repository_name":        multiParam,
        "repository":             multiParam,
        "repository_version":     stringParam,
        "repository_label":       stringParam,
        "distribution":           multiParam,
        "distribution_base_path": multiParam,
        "dependency":             stringParam,
        "is_highest":             stringParam,
        "highest":                stringParam,
        "is_deprecated":          stringParam,
        "deprecated":             stringParam,
        "is_signed":              stringParam,
        "signed":                 stringParam,
        "q":                      stringParam,
        "keywords":               stringParam,
        "tags":                   stringParam,
        "order_by":               stringParam,
    }
)

// noQueryParams is the allowlist for detail and root routes, which take none.
var noQueryParams = map[string]queryParamRule{}

// galaxyRouteQueryParams maps every proxied Galaxy API route pattern to the
// query parameters it accepts. registerRoutes registers exactly these routes.
var galaxyRouteQueryParams = map[string]map[string]queryParamRule{
    // v1
    "/api/v1/":                                  noQueryParams,
    "/api/v1/users/":                            pageQueryParams,
    "/api/v1/users/:userid/":                    noQueryParams,
    "/api/v1/namespaces/":                       pageQueryParams,
    "/api/v1/namespaces/:namespaceid/":          noQueryParams,
    "/api/v1/namespaces/:namespaceid/content/":  pageQueryParams,
    "/api/v1/namespaces/:namespaceid/owners/":   pageQueryParams,
    "/api/v1/roles/":                            v1RoleListQueryParams,
    "/api/v1/roles/:roleid/":                    noQueryParams,
    "/api/v1/roles/:roleid/versions/":           pageQueryParams,
    // v2
    "/api/v2/":                                                noQueryParams,
    "/api/v2/collections/":                                    pageQueryParams,
    "/api/v2/collections/:namespace/:name/":                   noQueryParams,
    "/api/v2/collections/:namespace/:name/versions/":          pageQueryParams,
    "/api/v2/collections/:namespace/:name/versions/:version/": noQueryParams,
    // v3
    "/api/v3/":                                                noQueryParams,
    "/api/v3/collections/":                                    limitOffsetQueryParams,
    "/api/v3/collections/:namespace/:name":                    noQueryParams,
    "/api/v3/collections/:namespace/:name/":                   noQueryParams,
    "/api/v3/collections/:namespace/:name/versions/":          limitOffsetQueryParams,
    "/api/v3/collections/:namespace/:name/versions/:version/": noQueryParams,
    "/api/v3/plugin/ansible/content/published/collections/index/:namespace/:name":                    noQueryParams,
    "/api/v3/plugin/ansible/content/published/collections/index/:namespace/:name/":                   noQueryParams,
    "/api/v3/plugin/ansible/content/published/collections/index/:namespace/:name/versions/":          limitOffsetQueryParams,
    "/api/v3/plugin/ansible/content/published/collections/index/:namespace/:name/versions/:version/": noQueryParams,
    "/api/v3/plugin/ansible/search/collection-versions/":                                             v3SearchQueryParams,
    // Galaxy can emit this distribution-scoped URL in versions pagination links.
    "/api/content/published/v3/plugin/ansible/content/published/collections/index/:namespace/:name/versions/": limitOffsetQueryParams,
}

// validateQueryParams checks a request's query parameters against the allowlist
// of the matched route pattern (gin's FullPath). An unknown route accepts none.
// Only parameters that Galaxy clients send, or that Galaxy puts in its own
// pagination links, are forwarded upstream and become part of the cache key.
func validateQueryParams(route string, query url.Values) error {
    allowed := galaxyRouteQueryParams[route]
    for name, values := range query {
        rule, ok := allowed[name]
        if !ok {
            if len(name) > 64 {
                name = name[:64]
            }
            return fmt.Errorf("unsupported query parameter %q", name)
        }
        if len(values) > 1 && !rule.multi {
            return fmt.Errorf("query parameter %q may only be given once", name)
        }
        if len(values) > maxQueryMultiValues {
            return fmt.Errorf("query parameter %q has too many values", name)
        }
        for _, v := range values {
            if len(v) > maxQueryValueLen {
                return fmt.Errorf("query parameter %q is too long", name)
            }
            if rule.numeric && !isQueryNumber(v) {
                return fmt.Errorf("query parameter %q must be a non-negative integer", name)
            }
        }
    }
    return nil
}

func isQueryNumber(v string) bool {
    if v == "" || len(v) > maxQueryNumericDigits {
        return false
    }
    for i := 0; i < len(v); i++ {
        if v[i] < '0' || v[i] > '9' {
            return false
        }
    }
    return true
}

// staleWarning is the Warning header sent with a response served from an expired entry.
const staleWarning = `110 - "Response is Stale"`

func (g *GalaxyProxy) GalaxyHandler(c *gin.Context) {

    /*************************************
     * Handle api/v1/roles/*
     ************************************/

    // validate api token if configured
    if len(g.apiToken) > 0 {
        authHeader := c.GetHeader("Authorization")
        expectedAuth := "Token " + g.apiToken
        if subtle.ConstantTimeCompare([]byte(authHeader), []byte(expectedAuth)) != 1 {
            c.Header("WWW-Authenticate", `Token realm="Ascender Galaxy Proxy"`)
            c.JSON(401, gin.H{"error": "Unauthorized"})
            return
        }
    }

    // Use the configured URL as the external host for URL rewriting
    rhost := g.baseURL

    // get the upstream response
    urlPath := c.Request.URL.Path
    // Parse the raw query ourselves: URL.Query() silently drops malformed pairs
    // (bad percent escapes, ';' separators), which should be rejected instead.
    query, err := url.ParseQuery(c.Request.URL.RawQuery)
    if err != nil {
        slog.Warn("Rejected malformed query string", "path", urlPath, "error", err)
        c.JSON(400, gin.H{"error": "malformed query string"})
        return
    }
    if err := validateQueryParams(c.FullPath(), query); err != nil {
        slog.Warn("Rejected query parameters", "path", urlPath, "error", err)
        c.JSON(400, gin.H{"error": err.Error()})
        return
    }
    slog.Info("Upstream request", "rhost", rhost, "path", urlPath)
    uresp := g.getUpstreamURL(rhost, urlPath, query)

    // set response headers directly from http.Header (no JSON deserialization needed)
    for k, values := range uresp.Headers {
        if k != "Authorization" && !isHopByHopHeader(k) {
            for _, v := range values {
                c.Writer.Header().Add(k, v)
            }
        }
    }

    if uresp.Stale {
        c.Writer.Header().Set("Warning", staleWarning)
    }

    // return the body
    c.Data(uresp.Code, "application/json", uresp.Body)
}

// maxArtifactSuffixLen bounds the readable basename suffix of an artifact cache
// file name, so that digest + "_" + suffix (65 + 128 bytes) stays well within
// the common 255-byte filename limit.
const maxArtifactSuffixLen = 128

// artifactCacheFilename returns the cache file name for an artifact: the digest
// of the full request path (which keeps names unique) followed by the basename
// for readability. Long basenames are truncated, keeping a short extension so
// the cached file is still served with the right Content-Type.
func artifactCacheFilename(urlPath, baseName string) string {
    suffix := baseName
    if len(suffix) > maxArtifactSuffixLen {
        ext := filepath.Ext(suffix)
        if len(ext) > 16 {
            ext = ""
        }
        suffix = suffix[:maxArtifactSuffixLen-len(ext)] + ext
    }
    return cacheKey(urlPath) + "_" + suffix
}

// stallReader restarts timer on every read that returns data, so the timer only
// fires after a gap of at least limit, however long the whole transfer takes.
type stallReader struct {
    r     io.Reader
    timer *time.Timer
    limit time.Duration
}

func (s *stallReader) Read(p []byte) (int, error) {
    n, err := s.r.Read(p)
    if n > 0 {
        s.timer.Reset(s.limit)
    }
    return n, err
}

func (g *GalaxyProxy) ArtifactHandler(c *gin.Context) {

    // validate api token if configured
    if len(g.apiToken) > 0 {
        authHeader := c.GetHeader("Authorization")
        expectedAuth := "Token " + g.apiToken
        if subtle.ConstantTimeCompare([]byte(authHeader), []byte(expectedAuth)) != 1 {
            c.Header("WWW-Authenticate", `Token realm="Ascender Galaxy Proxy"`)
            c.JSON(401, gin.H{"error": "Unauthorized"})
            return
        }
    }

    // Extract filename safely using filepath.Base to prevent path traversal attacks
    baseName := filepath.Base(c.Request.URL.Path)

    // Validate filename - should not be empty or special directory references
    if baseName == "" || baseName == "." || baseName == ".." {
        slog.Warn("Invalid artifact filename", "path", c.Request.URL.Path)
        c.JSON(400, gin.H{"error": "Invalid artifact filename"})
        return
    }

    artifactFilename := artifactCacheFilename(c.Request.URL.Path, baseName)

    // define the cache filename
    fdir := filepath.Join(g.cacheDir, "download")
    fpath := filepath.Join(fdir, artifactFilename)

    // check cache file
    haveStale := false
    var staleAge time.Duration
    if fileInfo, err := os.Stat(fpath); err == nil {
        fileAge := time.Since(fileInfo.ModTime())
        if fileAge > g.artifactCacheExpire {
            slog.Info("Artifact cache expired", "path", fpath)
            // Keep the file until a new copy has been downloaded: the download is
            // written to a temp file and renamed over fpath only on success.
            haveStale = true
            staleAge = fileAge
        } else {
            slog.Info("Artifact cache hit", "path", fpath)
            c.File(fpath)
            return
        }
    }

    // download the file
    downloadURL := g.upstreamBaseURL + c.Request.URL.Path
    slog.Info("Artifact cache miss", "url", downloadURL, "path", fpath)

    // With an expired file to fall back on, the whole body is saved before the
    // client is sent anything, so a transfer that fails part way can still be
    // answered from that file.
    staleUsable := haveStale && g.staleAllowed(staleAge)

    // serveStale answers a failed refresh with the expired file, when there is
    // one that may be served. status is the upstream HTTP status, or 0 when no
    // complete copy was obtained (no response, a body that failed part way, or a
    // local error while saving it).
    serveStale := func(status int, reason string) bool {
        if !staleUsable || !staleEligible(status) {
            return false
        }
        slog.Warn("Serving stale artifact, refresh failed", "url", downloadURL, "path", fpath,
            "age", staleAge.Round(time.Second).String(), "reason", reason)
        g.incrementMetric("stale_served")
        c.Header("Warning", staleWarning)
        c.File(fpath)
        return true
    }

    // The context is not the client's, so a client that hangs up does not abort a
    // download that is being saved before it is sent. Until the handler returns,
    // only the stall timer below cancels it.
    ctx, cancel := context.WithCancel(context.Background())
    defer cancel()

    var resp *http.Response
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
    if err == nil {
        resp, err = g.httpClient.Do(req)
    }
    if err != nil {
        slog.Error("Error downloading artifact", "url", downloadURL, "error", err)
        if serveStale(0, err.Error()) {
            return
        }
        c.JSON(500, gin.H{"error": "Failed to download artifact"})
        return
    }
    defer func() { _ = resp.Body.Close() }()

    // check HTTP status
    if resp.StatusCode != 200 {
        slog.Warn("Upstream returned error for artifact", "status", resp.StatusCode, "url", downloadURL)
        if serveStale(resp.StatusCode, fmt.Sprintf("upstream status %d", resp.StatusCode)) {
            return
        }
        c.JSON(resp.StatusCode, gin.H{"error": "Upstream error"})
        return
    }

    // Max size of Galaxy artifacts is currently 20MB; limit to 40MB as headroom
    const maxFileSize int64 = 40 * 1024 * 1024

    // Check Content-Length for early size rejection when available
    contentLength := int64(-1)
    if cl := resp.Header.Get("Content-Length"); cl != "" {
        if parsed, parseErr := strconv.ParseInt(cl, 10, 64); parseErr == nil {
            contentLength = parsed
        }
    }
    if contentLength > maxFileSize {
        slog.Warn("Artifact exceeds size limit (Content-Length)",
            "url", downloadURL, "size", contentLength, "maxSize", maxFileSize)
        c.JSON(413, gin.H{"error": "Artifact exceeds maximum size limit"})
        return
    }

    // create the cache file - write to temp file first for atomic rename
    tmpFile, err := os.CreateTemp(fdir, ".tmp-")
    if err != nil {
        slog.Error("Error creating temp cache file", "dir", fdir, "error", err)
        if !serveStale(0, err.Error()) {
            c.JSON(500, gin.H{"error": "Failed to create cache file"})
        }
        return
    }
    tmpPath := tmpFile.Name()

    // sendUpstreamType passes on upstream's Content-Type. Without it the type is
    // worked out from the file name or contents.
    sendUpstreamType := func() {
        if ct := resp.Header.Get("Content-Type"); ct != "" {
            c.Header("Content-Type", ct)
        }
    }

    if contentLength >= 0 && !staleUsable {
        // Known size within limits and nothing to fall back on: stream to client while
        // writing to cache via TeeReader. Wrap with LimitReader to enforce the bound
        // even if the upstream sends more bytes than advertised in Content-Length.
        tee := io.TeeReader(io.LimitReader(resp.Body, contentLength), tmpFile)

        sendUpstreamType()
        c.Header("Content-Length", strconv.FormatInt(contentLength, 10))
        c.Status(200)

        if _, copyErr := io.Copy(c.Writer, tee); copyErr != nil {
            _ = tmpFile.Close()
            if removeErr := os.Remove(tmpPath); removeErr != nil {
                slog.Warn("Failed to remove temp cache file", "path", tmpPath, "error", removeErr)
            }
            slog.Error("Error streaming artifact", "url", downloadURL, "error", copyErr)
            return
        }
        if closeErr := tmpFile.Close(); closeErr != nil {
            if removeErr := os.Remove(tmpPath); removeErr != nil {
                slog.Warn("Failed to remove temp cache file", "path", tmpPath, "error", removeErr)
            }
            slog.Error("Error closing temp cache file", "path", tmpPath, "error", closeErr)
            return
        }

        if renameErr := os.Rename(tmpPath, fpath); renameErr != nil {
            if removeErr := os.Remove(tmpPath); removeErr != nil {
                slog.Warn("Failed to remove temp cache file", "path", tmpPath, "error", removeErr)
            }
            slog.Error("Error caching artifact", "path", fpath, "error", renameErr)
        }
        return
    }

    // Unknown Content-Length, or a stale file to fall back on: buffer to temp
    // file, verify size, then serve
    body := io.Reader(resp.Body)
    if staleUsable && g.staleStallTimeout > 0 {
        // Without this a silent upstream holds the request until the HTTP
        // client's overall timeout.
        timer := time.AfterFunc(g.staleStallTimeout, cancel)
        defer timer.Stop()
        body = &stallReader{r: resp.Body, timer: timer, limit: g.staleStallTimeout}
    }
    written, copyErr := io.Copy(tmpFile, io.LimitReader(body, maxFileSize+1))
    closeErr := tmpFile.Close()

    if ctx.Err() != nil {
        copyErr = fmt.Errorf("no data from upstream for %s", g.staleStallTimeout)
    } else if copyErr == nil && contentLength >= 0 && written <= maxFileSize && written != contentLength {
        // Do not rely on the transport to report a body that does not match its
        // declared length.
        copyErr = fmt.Errorf("received %d bytes, Content-Length was %d", written, contentLength)
    }

    if copyErr != nil {
        if removeErr := os.Remove(tmpPath); removeErr != nil {
            slog.Warn("Failed to remove temp cache file", "path", tmpPath, "error", removeErr)
        }
        slog.Error("Error downloading artifact", "url", downloadURL, "error", copyErr)
        if !serveStale(0, copyErr.Error()) {
            c.JSON(502, gin.H{"error": "Failed to download artifact"})
        }
        return
    }
    if closeErr != nil {
        if removeErr := os.Remove(tmpPath); removeErr != nil {
            slog.Warn("Failed to remove temp cache file", "path", tmpPath, "error", removeErr)
        }
        slog.Error("Error closing temp cache file", "path", tmpPath, "error", closeErr)
        if !serveStale(0, closeErr.Error()) {
            c.JSON(500, gin.H{"error": "Failed to cache artifact"})
        }
        return
    }

    if written > maxFileSize {
        if removeErr := os.Remove(tmpPath); removeErr != nil {
            slog.Warn("Failed to remove temp cache file", "path", tmpPath, "error", removeErr)
        }
        slog.Warn("Artifact exceeds size limit", "url", downloadURL, "maxSize", maxFileSize)
        c.JSON(413, gin.H{"error": "Artifact exceeds maximum size limit"})
        return
    }

    // Atomically rename temp file to final cache path
    if err := os.Rename(tmpPath, fpath); err != nil {
        slog.Error("Error caching artifact", "path", fpath, "error", err)
        if staleUsable {
            // The new copy is complete, so send it even though it cannot be kept.
            sendUpstreamType()
            c.File(tmpPath)
        } else {
            c.JSON(500, gin.H{"error": "Failed to cache artifact"})
        }
        if removeErr := os.Remove(tmpPath); removeErr != nil {
            slog.Warn("Failed to remove temp cache file", "path", tmpPath, "error", removeErr)
        }
        return
    }

    // return the file
    if contentLength >= 0 {
        sendUpstreamType() // as the streaming path does
    }
    c.File(fpath)
}

// flushMetricsBackground periodically flushes metrics to disk.
// It exits cleanly when the done channel is closed.
func (g *GalaxyProxy) flushMetricsBackground() {
    ticker := time.NewTicker(30 * time.Second)
    defer ticker.Stop()

    for {
        select {
        case <-ticker.C:
            g.flushMetricsToDisk()
        case <-g.done:
            return
        }
    }
}

func main() {
    var port string
    flag.StringVar(&port, "port", "80", "Port")
    flag.Parse()

    debugMode := isDebugMode()
    jsonLogs := useJSONLogs()
    if jsonLogs {
        setupJSONLogging(debugMode)
    }

    // Validate URL
    baseURL, err := getBaseURL()
    if err != nil {
        slog.Error("Invalid URL configuration", "error", err)
        os.Exit(1)
    }
    slog.Info("Base URL configured", "baseURL", baseURL)
    slog.Info("Serve stale on upstream error", "enabled", shouldServeStaleOnError(),
        "maxAge", getCacheExpire("SERVE_STALE_MAX_AGE", 0).String())

    // Set Gin mode based on DEBUG env var
    if debugMode {
        gin.SetMode(gin.DebugMode)
        slog.Info("Running in debug mode")
    } else {
        gin.SetMode(gin.ReleaseMode)
        slog.Info("Running in release mode")
    }

    // Build the GalaxyProxy with all dependencies injected explicitly
    cacheDir := defaultCacheDir
    upstreamBase := getUpstreamBaseURL()
    galaxyProxy := &GalaxyProxy{
        upstreamBaseURL:       upstreamBase,
        upstreamBaseURLBytes:  []byte(upstreamBase),
        upstreamBaseURLInJSON: append([]byte(`"`), []byte(upstreamBase)...),
        baseURL:              baseURL,
        apiToken:              getAPIToken(),
        cacheDir:             cacheDir,
        metricsFile:          filepath.Join(cacheDir, ".metrics"),
        memCache:             newLRUCache(getMemCacheSize()),
        queryCacheExpire:     getCacheExpire("QUERY_CACHE_EXPIRE", 1),
        artifactCacheExpire:  getCacheExpire("ARTIFACT_CACHE_EXPIRE", 30),
        serveStaleOnError:    shouldServeStaleOnError(),
        serveStaleMaxAge:     getCacheExpire("SERVE_STALE_MAX_AGE", 0),
        staleStallTimeout:    30 * time.Second, // same as ResponseHeaderTimeout
        httpClient:           newHTTPClient(os.Getenv("HTTP_PROXY")),
        done:                 make(chan struct{}),
    }

    r := gin.New()
    if jsonLogs {
        r.Use(slogRequestLogger(), slogRecovery())
    } else {
        r.Use(gin.Logger(), gin.Recovery())
    }

    // load metrics from file
    galaxyProxy.loadMetrics()

    // set trusted proxies from environment variable, or default to localhost
    trustedProxies := []string{"127.0.0.1"} // Always trust localhost
    if proxies := os.Getenv("TRUSTED_PROXIES"); len(proxies) > 0 {
        for _, proxy := range strings.Split(proxies, ",") {
            if trimmedProxy := strings.TrimSpace(proxy); trimmedProxy != "" {
                trustedProxies = append(trustedProxies, trimmedProxy)
            }
        }
        slog.Info("Trusting proxies from TRUSTED_PROXIES", "proxies", trustedProxies)
    }
    if err := r.SetTrustedProxies(trustedProxies); err != nil {
        slog.Error("Invalid trusted proxies configuration", "error", err)
        os.Exit(1)
    }

    r.RedirectTrailingSlash = true

    // Limit request body size to 1MB (defensive; this proxy handles GET requests)
    r.Use(func(c *gin.Context) {
        c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
        c.Next()
    })

    // clear cache on startup if requested
    if shouldClearCacheOnStart() {
        slog.Info("Clearing cache directory...")
        if err := galaxyProxy.clearCacheDirectory(); err != nil {
            slog.Warn("Failed to clear cache directory", "error", err)
        } else {
            slog.Info("Cache directory cleared")
        }
        // reset metrics when cache is cleared
        galaxyProxy.metrics.reset()
        galaxyProxy.saveMetrics()
        galaxyProxy.memCache.Clear()
    }

    // ensure cache directories exist (0700 to restrict access to proxy user)
    if err := os.MkdirAll(cacheDir, 0700); err != nil {
        slog.Error("Failed to create cache directory", "path", cacheDir, "error", err)
        os.Exit(1)
    }
    downloadDir := filepath.Join(cacheDir, "download")
    if err := os.MkdirAll(downloadDir, 0700); err != nil {
        slog.Error("Failed to create download cache directory", "path", downloadDir, "error", err)
        os.Exit(1)
    }
    slog.Info("Cache directories initialized", "cache", cacheDir, "download", downloadDir)

    // start background metrics flush goroutine (after optional cache/metrics reset to avoid logical races)
    go galaxyProxy.flushMetricsBackground()

    galaxyProxy.registerRoutes(r)

    slog.Info("Server starting",
        "app", appName, "version", appVersion, "addr", "0.0.0.0:"+port)

    srv := &http.Server{
        Addr:              "0.0.0.0:" + port,
        Handler:           r,
        ReadHeaderTimeout: 10 * time.Second,
        IdleTimeout:       120 * time.Second,
    }
    if jsonLogs {
        srv.ErrorLog = slog.NewLogLogger(slog.Default().Handler(), slog.LevelError)
    }

    // Start server in a goroutine; send errors via channel instead of os.Exit
    serverErr := make(chan error, 1)
    go func() {
        if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
            serverErr <- err
        }
    }()

    // Wait for interrupt signal or server error for graceful shutdown
    quit := make(chan os.Signal, 1)
    signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

    select {
    case err := <-serverErr:
        slog.Error("Server error", "error", err)
    case sig := <-quit:
        slog.Info("Received signal, shutting down", "signal", sig)
    }

    // Signal background goroutines to stop
    close(galaxyProxy.done)

    // Give outstanding requests 30 seconds to complete
    ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
    defer cancel()
    if err := srv.Shutdown(ctx); err != nil {
        slog.Error("Server forced to shutdown", "error", err)
    }

    // Flush pending metrics to disk before exit
    galaxyProxy.flushMetricsToDisk()
    slog.Info("Server exited")
}

func (g *GalaxyProxy) registerRoutes(r *gin.Engine) {
    r.GET("/api/", g.Api)
    r.GET("/metrics", g.MetricsHandler)
    r.GET("/healthz", func(c *gin.Context) {
        c.String(200, "OK")
    })

    // Register upstream handler routes (sorted for a deterministic order)
    galaxyRoutes := make([]string, 0, len(galaxyRouteQueryParams))
    for route := range galaxyRouteQueryParams {
        galaxyRoutes = append(galaxyRoutes, route)
    }
    sort.Strings(galaxyRoutes)
    for _, route := range galaxyRoutes {
        r.GET(route, g.GalaxyHandler)
    }

    // Register artifact handler routes
    artifactRoutes := []string{
        "/api/v3/plugin/ansible/content/published/collections/artifacts/:artifact",
        "/download/:artifact",
    }

    for _, route := range artifactRoutes {
        r.GET(route, g.ArtifactHandler)
    }

    // Catch-all route for unproxied paths
    r.NoRoute(func(c *gin.Context) {
        slog.Info("Route not proxied", "method", c.Request.Method, "path", c.Request.URL.Path)
        c.JSON(404, gin.H{
            "error": "Route not proxied",
        })
    })
}
