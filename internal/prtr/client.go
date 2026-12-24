package prtr

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultHTTPTimeout           = 60 * time.Second
	defaultResponseHeaderTimeout = 20 * time.Second
	defaultRetryDelay            = 500 * time.Millisecond
	defaultCacheTTL              = 30 * time.Minute
	defaultCacheMaxItems         = 6
	defaultCacheMaxBytes         = 32 << 20 // 32 MiB cumulative compressed ZIP cache budget
	maxBodyBytes                 = 16 << 20 // 16 MiB cap per compressed ZIP response
	maxRetryAfterSecs            = 5
	maxRetryAfterDelay           = time.Duration(maxRetryAfterSecs) * time.Second
	maxRedirects                 = 4
	userAgent                    = "prtr-cli/0.1 (+https://github.com/AbrahamCete/prtr-cli)"
)

type nonRetryableError struct {
	err error
}

func (e *nonRetryableError) Error() string { return e.err.Error() }
func (e *nonRetryableError) Unwrap() error { return e.err }

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithBaseURL overrides the upstream origin. Loopback origins disable proxies and
// enforce a loopback-only DialContext.
func WithBaseURL(raw string) ClientOption {
	return func(c *Client) {
		trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
		if canonical, err := ValidateLoopbackBaseURL(trimmed); err == nil {
			c.baseURL = canonical
			c.loopbackOnly = true
			return
		}
		c.baseURL = trimmed
	}
}

// WithHTTPClient injects a custom *http.Client (primarily for unit tests).
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithRetryDelay overrides the transient retry backoff delay (0 disables sleep in tests).
func WithRetryDelay(d time.Duration) ClientOption {
	return func(c *Client) {
		if d >= 0 {
			c.retryDelay = d
		}
	}
}

// WithCacheTTL overrides the bounded in-process ZIP cache TTL (0 disables caching).
func WithCacheTTL(d time.Duration) ClientOption {
	return func(c *Client) {
		if d >= 0 {
			c.cacheTTL = d
		}
	}
}

// WithCacheLimits overrides maximum cache entry count and total byte cap.
func WithCacheLimits(maxEntries, maxBytes int) ClientOption {
	return func(c *Client) {
		if maxEntries > 0 {
			c.cacheMaxItems = maxEntries
		}
		if maxBytes > 0 {
			c.cacheMaxBytes = maxBytes
		}
	}
}

// WithNowFunc overrides the clock for deterministic cache/Retry-After tests.
func WithNowFunc(fn func() time.Time) ClientOption {
	return func(c *Client) {
		if fn != nil {
			c.nowFunc = fn
		}
	}
}

// WithSleepFunc overrides context-aware sleeping for deterministic retry tests.
func WithSleepFunc(fn func(context.Context, time.Duration) error) ClientOption {
	return func(c *Client) {
		if fn != nil {
			c.sleepFunc = fn
		}
	}
}

func defaultSleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func isAllowedLoopbackHost(host string) bool {
	if equalFoldASCII(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	if addr.Zone() != "" || addr.Is4In6() {
		return false
	}
	return addr == netip.MustParseAddr("127.0.0.1") || addr == netip.MustParseAddr("::1")
}

// ValidateLoopbackBaseURL strictly validates and canonicalizes a PRTR_BASE_URL override
// for local testing only. Allows ONLY ASCII localhost (any case), 127.0.0.1, or [::1],
// with http or https scheme, optional port, and no path (other than optional "/"),
// userinfo, query, fragment, or IPv6 zone ID. Canonicalizes scheme and host to lowercase.
func ValidateLoopbackBaseURL(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", &ValidationError{Message: "PRTR_BASE_URL must be valid UTF-8"}
	}
	if HasControlChars(raw) {
		return "", &ValidationError{Message: "PRTR_BASE_URL must not contain control characters"}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", &ValidationError{Message: "PRTR_BASE_URL must not be empty"}
	}
	if strings.Contains(trimmed, "#") {
		return "", &ValidationError{Message: "PRTR_BASE_URL must not contain a fragment"}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", &ValidationError{Message: "PRTR_BASE_URL is not a valid URL"}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", &ValidationError{Message: "PRTR_BASE_URL must use http or https"}
	}
	if u.User != nil {
		return "", &ValidationError{Message: "PRTR_BASE_URL must not include credentials"}
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", &ValidationError{Message: "PRTR_BASE_URL must not include query parameters"}
	}
	if u.Fragment != "" {
		return "", &ValidationError{Message: "PRTR_BASE_URL must not include a fragment"}
	}
	if u.RawPath != "" || (u.Path != "" && u.Path != "/") {
		return "", &ValidationError{Message: "PRTR_BASE_URL must be an origin without a path"}
	}
	if u.Host == "" {
		return "", &ValidationError{Message: "PRTR_BASE_URL must include a loopback host"}
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", &ValidationError{Message: "PRTR_BASE_URL must not contain an empty port"}
	}
	if strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") {
		return "", &ValidationError{Message: "PRTR_BASE_URL IPv6 addresses must be enclosed in brackets"}
	}
	host := u.Hostname()
	port := u.Port()
	if port != "" {
		p, err := ParseStrictBase10Int(port)
		if err != nil || p < 1 || p > 65535 {
			return "", &ValidationError{Message: "PRTR_BASE_URL has an invalid port"}
		}
	}
	if !isAllowedLoopbackHost(host) {
		return "", &ValidationError{Message: "PRTR_BASE_URL is restricted to loopback hosts (localhost, 127.0.0.1, ::1)"}
	}
	u.Scheme = scheme
	u.Path = ""
	u.RawPath = ""
	canonHost := strings.ToLower(host)
	if port != "" {
		u.Host = net.JoinHostPort(canonHost, port)
	} else if strings.Contains(canonHost, ":") {
		u.Host = "[" + canonHost + "]"
	} else {
		u.Host = canonHost
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// --- Bounded In-Process Read-Through ZIP Cache & Singleflight Coalescing ---

type cacheEntry struct {
	body      []byte
	fetchedAt time.Time
	expiresAt time.Time
	lastUsed  time.Time
}

type inflightCall struct {
	done      chan struct{}
	body      []byte
	fetchedAt time.Time
	err       error
	cached    bool
	abandoned bool
}

type bodyCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxItems   int
	maxBytes   int
	totalBytes int
	nowFunc    func() time.Time
	entries    map[string]*cacheEntry
	inflight   map[string]*inflightCall
}

func newBodyCache(ttl time.Duration, maxItems, maxBytes int, nowFunc func() time.Time) *bodyCache {
	return &bodyCache{
		ttl:      ttl,
		maxItems: maxItems,
		maxBytes: maxBytes,
		nowFunc:  nowFunc,
		entries:  make(map[string]*cacheEntry),
		inflight: make(map[string]*inflightCall),
	}
}

func (bc *bodyCache) enabled() bool {
	return bc != nil && bc.ttl > 0 && bc.maxItems > 0 && bc.maxBytes > 0
}

type fetchOutcome struct {
	body      []byte
	fetchedAt time.Time
	cached    bool
	err       error
}

// acquireOrWait returns a cache hit, waits on an in-flight leader (sharing completed
// outcomes without caching errors or canceled owners), or designates this caller as leader.
func (bc *bodyCache) acquireOrWait(ctx context.Context, key string) (isLeader bool, out fetchOutcome, finish func(body []byte, fetchedAt time.Time, err error, admitCache bool, abandoned bool)) {
	if !bc.enabled() {
		return true, fetchOutcome{}, func([]byte, time.Time, error, bool, bool) {}
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, fetchOutcome{err: err}, nil
		}
		bc.mu.Lock()
		now := bc.nowFunc()
		if e, ok := bc.entries[key]; ok {
			if now.Before(e.expiresAt) {
				e.lastUsed = now
				body := e.body
				fetchedAt := e.fetchedAt
				bc.mu.Unlock()
				return false, fetchOutcome{body: body, fetchedAt: fetchedAt, cached: true}, nil
			}
			bc.totalBytes -= len(e.body)
			delete(bc.entries, key)
		}
		if call, busy := bc.inflight[key]; busy {
			bc.mu.Unlock()
			select {
			case <-call.done:
				if call.abandoned {
					continue
				}
				return false, fetchOutcome{
					body:      call.body,
					fetchedAt: call.fetchedAt,
					cached:    call.cached,
					err:       call.err,
				}, nil
			case <-ctx.Done():
				return false, fetchOutcome{err: ctx.Err()}, nil
			}
		}

		call := &inflightCall{done: make(chan struct{})}
		bc.inflight[key] = call
		bc.mu.Unlock()

		var once sync.Once
		finishFn := func(body []byte, fetchedAt time.Time, err error, admitCache bool, abandoned bool) {
			once.Do(func() {
				bc.mu.Lock()
				cached := false
				if !abandoned && err == nil && admitCache {
					cached = bc.putLocked(key, body, fetchedAt)
				}
				call.body = body
				call.fetchedAt = fetchedAt
				call.err = err
				call.cached = cached
				call.abandoned = abandoned
				if cur, ok := bc.inflight[key]; ok && cur == call {
					delete(bc.inflight, key)
				}
				close(call.done)
				bc.mu.Unlock()
			})
		}
		return true, fetchOutcome{}, finishFn
	}
}

// evict drops a cached body whose contents turned out to be unusable.
func (bc *bodyCache) evict(key string) {
	if !bc.enabled() {
		return
	}
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if e, ok := bc.entries[key]; ok {
		bc.totalBytes -= len(e.body)
		delete(bc.entries, key)
	}
}

func (bc *bodyCache) putLocked(key string, body []byte, fetchedAt time.Time) bool {
	if !bc.enabled() || len(body) == 0 || len(body) > bc.maxBytes {
		return false
	}
	now := bc.nowFunc()
	for k, e := range bc.entries {
		if !now.Before(e.expiresAt) {
			bc.totalBytes -= len(e.body)
			delete(bc.entries, k)
		}
	}
	if old, exists := bc.entries[key]; exists {
		bc.totalBytes -= len(old.body)
		delete(bc.entries, key)
	}
	for len(bc.entries) >= bc.maxItems || bc.totalBytes+len(body) > bc.maxBytes {
		var victimKey string
		var oldest time.Time
		for k, e := range bc.entries {
			if victimKey == "" || e.lastUsed.Before(oldest) {
				victimKey = k
				oldest = e.lastUsed
			}
		}
		if victimKey == "" {
			break
		}
		bc.totalBytes -= len(bc.entries[victimKey].body)
		delete(bc.entries, victimKey)
	}

	copied := append([]byte(nil), body...)
	bc.entries[key] = &cacheEntry{
		body:      copied,
		fetchedAt: fetchedAt,
		expiresAt: now.Add(bc.ttl),
		lastUsed:  now,
	}
	bc.totalBytes += len(copied)
	return true
}

// Client is a strictly read-only HTTP GET client for the PRTR-España bulk ZIP files.
type Client struct {
	baseURL       string
	loopbackOnly  bool
	httpClient    *http.Client
	retryDelay    time.Duration
	cacheTTL      time.Duration
	cacheMaxItems int
	cacheMaxBytes int
	nowFunc       func() time.Time
	sleepFunc     func(context.Context, time.Duration) error
	cache         *bodyCache

	latestMu sync.Mutex
	latest   map[datasetKind]latestYear
}

// IsLoopbackOverride reports whether this client targets a local loopback override.
func (c *Client) IsLoopbackOverride() bool {
	return c != nil && c.loopbackOnly
}

// BaseURL returns the configured upstream origin.
func (c *Client) BaseURL() string {
	if c == nil {
		return DefaultBaseURL
	}
	return c.baseURL
}

func hardenTransport(tr *http.Transport, loopbackOnly bool) *http.Transport {
	trCopy := tr.Clone()
	trCopy.DisableKeepAlives = true
	// ZIP bodies are already compressed; a transparent gzip layer would only add an
	// uncapped decompression step.
	trCopy.DisableCompression = true
	if trCopy.ResponseHeaderTimeout == 0 {
		trCopy.ResponseHeaderTimeout = defaultResponseHeaderTimeout
	}
	if loopbackOnly {
		trCopy.Proxy = nil
		trCopy.DialContext = makeLoopbackDialContext()
	}
	return trCopy
}

// NewClient constructs a hardened read-only PRTR-España client.
func NewClient(opts ...ClientOption) *Client {
	c := &Client{
		baseURL:       DefaultBaseURL,
		retryDelay:    defaultRetryDelay,
		cacheTTL:      defaultCacheTTL,
		cacheMaxItems: defaultCacheMaxItems,
		cacheMaxBytes: defaultCacheMaxBytes,
		nowFunc:       time.Now,
		sleepFunc:     defaultSleepCtx,
		latest:        make(map[datasetKind]latestYear),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	c.cache = newBodyCache(c.cacheTTL, c.cacheMaxItems, c.cacheMaxBytes, c.nowFunc)
	redirectChecker := makeRedirectChecker(c.baseURL)

	if c.httpClient == nil {
		tr := hardenTransport(http.DefaultTransport.(*http.Transport), c.loopbackOnly)
		c.httpClient = &http.Client{
			Transport:     tr,
			CheckRedirect: redirectChecker,
		}
	} else {
		cloned := *c.httpClient
		cloned.CheckRedirect = redirectChecker
		switch tr := cloned.Transport.(type) {
		case nil:
			cloned.Transport = hardenTransport(http.DefaultTransport.(*http.Transport), c.loopbackOnly)
		case *http.Transport:
			cloned.Transport = hardenTransport(tr, c.loopbackOnly)
		}
		c.httpClient = &cloned
	}
	return c
}

func makeLoopbackDialContext() func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback override blocked invalid dial address"}}
		}
		if !isAllowedLoopbackHost(host) {
			return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback override blocked non-loopback dial target"}}
		}
		if parsed, err := netip.ParseAddr(host); err == nil {
			if !parsed.IsLoopback() || parsed.Zone() != "" || parsed.Is4In6() {
				return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback override blocked non-loopback IP"}}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(parsed.String(), port))
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, &UpstreamError{Message: "failed to resolve loopback host"}
		}
		var firstErr error
		for _, ipAddr := range ips {
			parsed, ok := netip.AddrFromSlice(ipAddr.IP)
			if !ok {
				return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback host resolved to invalid IP"}}
			}
			parsed = parsed.Unmap()
			if !parsed.IsLoopback() {
				return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback host resolved to non-loopback IP (blocked)"}}
			}
			conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(parsed.String(), port))
			if derr == nil {
				return conn, nil
			}
			if firstErr == nil {
				firstErr = derr
			}
		}
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, &nonRetryableError{err: &UpstreamError{Message: "no loopback address available"}}
	}
}

func canonicalPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if equalFoldASCII(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func canonicalQuery(raw string) (string, bool) {
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return "", false
	}
	return vals.Encode(), true
}

// makeRedirectChecker enforces strict same-origin (scheme, host, port), exact escaped path,
// and canonical query parity without leaking raw redirect destination URLs.
func makeRedirectChecker(baseRaw string) func(req *http.Request, via []*http.Request) error {
	baseU, _ := url.Parse(baseRaw)
	return func(req *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream exceeded redirect limit"}}
		}
		orig := baseU
		if orig == nil && len(via) > 0 {
			orig = via[0].URL
		}
		if orig == nil || req.URL == nil || len(via) == 0 || via[0].URL == nil {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect target could not be verified"}}
		}
		if !equalFoldASCII(orig.Scheme, req.URL.Scheme) {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream attempted cross-scheme redirect (blocked)"}}
		}
		if !equalFoldASCII(orig.Hostname(), req.URL.Hostname()) || canonicalPort(orig) != canonicalPort(req.URL) {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream attempted cross-origin redirect (blocked)"}}
		}
		if req.URL.User != nil {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect contained credentials (blocked)"}}
		}
		if req.URL.Fragment != "" {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect contained unexpected fragment (blocked)"}}
		}
		origPath := via[0].URL.EscapedPath()
		targetEscaped := req.URL.EscapedPath()
		if req.URL.RawPath != "" ||
			strings.ContainsAny(targetEscaped, "\\") ||
			strings.Contains(strings.ToLower(targetEscaped), "%2f") ||
			strings.Contains(strings.ToLower(targetEscaped), "%5c") ||
			strings.Contains(targetEscaped, "..") ||
			targetEscaped != origPath {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream attempted redirect outside permitted dataset path (blocked)"}}
		}
		origQ, okOrig := canonicalQuery(via[0].URL.RawQuery)
		targetQ, okTarget := canonicalQuery(req.URL.RawQuery)
		if !okOrig || !okTarget || origQ != targetQ || req.URL.ForceQuery != via[0].URL.ForceQuery {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream attempted redirect with altered query parameters (blocked)"}}
		}
		return nil
	}
}

// parseRetryAfterStrictly parses HTTP Retry-After headers conservatively.
// Returns (delay, retryable, sanitizedHeader).
// Absent header -> (defaultDelay, true, "").
// Multiple conflicting/blank/unparseable/negative/>5s headers -> fail closed (retryable=false).
func parseRetryAfterStrictly(headers []string, now time.Time, fallback time.Duration) (time.Duration, bool, string) {
	if len(headers) == 0 {
		return fallback, true, ""
	}
	if len(headers) > 1 {
		return 0, false, RedactSensitive(strings.Join(headers, ", "))
	}
	raw := trimASCIIOWS(headers[0])
	if raw == "" || HasControlChars(raw) {
		return 0, false, RedactSensitive(headers[0])
	}
	if secs, err := ParseStrictBase10Int(raw); err == nil {
		// Reject before converting to time.Duration: secs * time.Second can overflow
		// int64 and wrap to a small or negative duration that would fail open.
		if secs > maxRetryAfterSecs {
			return 0, false, raw
		}
		d := time.Duration(secs) * time.Second
		if d > maxRetryAfterDelay {
			return 0, false, raw
		}
		return d, true, raw
	}
	if ts, err := http.ParseTime(raw); err == nil {
		d := ts.Sub(now)
		if d < 0 {
			d = 0
		}
		if d > maxRetryAfterDelay {
			return 0, false, raw
		}
		return d, true, raw
	}
	return 0, false, RedactSensitive(raw)
}

func trimASCIIOWS(s string) string {
	start := 0
	for start < len(s) && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	end := len(s)
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

func isPermanentTLSError(err error) bool {
	if err == nil {
		return false
	}
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var certInvalid x509.CertificateInvalidError
	var sysRoots x509.SystemRootsError
	var recordHdr tls.RecordHeaderError
	var alertErr tls.AlertError
	if errors.As(err, &unknownAuth) ||
		errors.As(err, &hostErr) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &sysRoots) ||
		errors.As(err, &recordHdr) ||
		errors.As(err, &alertErr) {
		return true
	}
	// Any remaining crypto/tls diagnostic (for example "tls: server gave HTTP response
	// to HTTPS client") is treated as a permanent TLS failure and never retried.
	return strings.Contains(strings.ToLower(err.Error()), "tls:")
}

// getArchiveBytes downloads one ZIP file. Only HTTP 503 is retried, once, and only when
// Retry-After is absent or asks for at most five seconds.
func (c *Client) getArchiveBytes(ctx context.Context, fileName string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+DatasetPathPrefix+fileName, nil)
		if err != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("failed to build request for %s", fileName)}
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Accept", "application/zip, application/x-zip-compressed, application/octet-stream;q=0.9")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, transportError(ctx, err, "fetching", fileName)
		}
		if resp.StatusCode == http.StatusOK {
			return readArchiveBody(ctx, resp, fileName)
		}
		_ = resp.Body.Close()

		switch resp.StatusCode {
		case http.StatusForbidden, http.StatusTooManyRequests:
			return nil, &UpstreamError{
				StatusCode: resp.StatusCode,
				RetryAfter: RedactSensitive(strings.Join(resp.Header.Values("Retry-After"), ", ")),
				Blocked:    true,
				Message:    fmt.Sprintf("upstream rejected request for %s with HTTP %d", fileName, resp.StatusCode),
			}
		case http.StatusNotFound:
			return nil, &NotFoundError{StatusCode: resp.StatusCode, Message: fmt.Sprintf("%s is not published by PRTR-España (HTTP 404)", fileName)}
		case http.StatusServiceUnavailable:
			delay, canRetry, ra := parseRetryAfterStrictly(resp.Header.Values("Retry-After"), c.nowFunc(), c.retryDelay)
			if attempt == 0 && canRetry {
				if serr := c.sleepFunc(ctx, delay); serr != nil {
					return nil, serr
				}
				continue
			}
			return nil, &UpstreamError{
				StatusCode: resp.StatusCode,
				RetryAfter: ra,
				Message:    fmt.Sprintf("upstream temporarily unavailable for %s (HTTP 503)", fileName),
			}
		default:
			return nil, &UpstreamError{
				StatusCode: resp.StatusCode,
				Message:    fmt.Sprintf("upstream returned HTTP %d for %s", resp.StatusCode, fileName),
			}
		}
	}
}

func transportError(ctx context.Context, err error, action, fileName string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var nr *nonRetryableError
	if errors.As(err, &nr) {
		var ue *UpstreamError
		if errors.As(nr.err, &ue) {
			return ue
		}
	}
	kind := "network error"
	if isPermanentTLSError(err) {
		kind = "TLS verification failed"
	}
	return &UpstreamError{Message: fmt.Sprintf("%s %s %s: %s", kind, action, fileName, RedactSensitive(err.Error()))}
}

func readArchiveBody(ctx context.Context, resp *http.Response, fileName string) ([]byte, error) {
	defer resp.Body.Close()
	if enc := strings.TrimSpace(resp.Header.Get("Content-Encoding")); enc != "" && !equalFoldASCII(enc, "identity") {
		return nil, &UpstreamError{StatusCode: http.StatusOK, Message: fmt.Sprintf("upstream sent %s with an unexpected content encoding", fileName)}
	}
	tooLarge := &UpstreamError{StatusCode: http.StatusOK, Message: fmt.Sprintf("%s exceeds the %d-byte compressed download cap", fileName, maxBodyBytes)}
	if resp.ContentLength > maxBodyBytes {
		return nil, tooLarge
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, transportError(ctx, err, "reading", fileName)
	}
	if len(body) > maxBodyBytes {
		return nil, tooLarge
	}
	return body, nil
}

// fetchArchive returns a validated ZIP through the bounded in-process cache, coalescing
// simultaneous downloads. Errors and canceled owners are never cached.
func (c *Client) fetchArchive(ctx context.Context, fileName string) (*archive, error) {
	isLeader, out, finish := c.cache.acquireOrWait(ctx, fileName)
	if !isLeader {
		if out.err != nil {
			return nil, out.err
		}
		return openArchive(out.body, fileName)
	}
	// A panic or early return must never leave followers waiting.
	defer finish(nil, time.Time{}, context.Canceled, false, true)

	body, err := c.getArchiveBytes(ctx, fileName)
	if err != nil {
		finish(nil, time.Time{}, err, false, ctx.Err() != nil)
		return nil, err
	}
	arc, err := openArchive(body, fileName)
	if err != nil {
		finish(nil, time.Time{}, err, false, false)
		return nil, err
	}
	finish(body, c.nowFunc().UTC(), nil, true, false)
	return arc, nil
}
