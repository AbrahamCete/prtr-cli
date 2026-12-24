package prtr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AbrahamCete/prtr-cli/internal/prtrtest"
)

// handlerClient returns a client for a custom handler plus counters of requests and sleeps.
func handlerClient(t *testing.T, h http.HandlerFunc, opts ...ClientOption) (*Client, *atomic.Int32, *[]time.Duration) {
	t.Helper()
	hits := new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	sleeps := new([]time.Duration)
	opts = append([]ClientOption{WithBaseURL(srv.URL), WithNowFunc(fixedNow), WithSleepFunc(func(_ context.Context, d time.Duration) error {
		*sleeps = append(*sleeps, d)
		return nil
	})}, opts...)
	return NewClient(opts...), hits, sleeps
}

func TestRequestShape(t *testing.T) {
	var got *http.Request
	c, _, _ := handlerClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		_, _ = w.Write(prtrtest.Files()[prtrtest.FacilitiesFile])
	})
	if _, err := c.SearchFacilities(context.Background(), FacilityFilter{}); err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodGet || got.URL.Path != "/informes/descargas/PRTR_Espana_MITECO_Complejos.zip" || got.URL.RawQuery != "" {
		t.Fatalf("request = %s %s", got.Method, got.URL)
	}
	if ua := got.Header.Get("User-Agent"); ua != "prtr-cli/0.1 (+https://github.com/AbrahamCete/prtr-cli)" {
		t.Fatalf("user agent = %q", ua)
	}
	if got.Header.Get("Accept-Encoding") != "" || got.Header.Get("Cookie") != "" {
		t.Fatalf("unexpected headers: %v", got.Header)
	}
}

func TestStatusHandlingAndRetries(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		retryAfter []string
		requests   int32
	}{
		{"403", 403, nil, 1}, {"404", 404, nil, 1}, {"429", 429, []string{"1"}, 1}, {"500", 500, nil, 1},
		{"502", 502, nil, 1}, {"504", 504, nil, 1}, {"206", 206, nil, 1},
		{"503 without header", 503, nil, 2},
		{"503 within the limit", 503, []string{"5"}, 2},
		{"503 too long", 503, []string{"6"}, 1},
		{"503 overflowing duration", 503, []string{"9223372037"}, 1},
		{"503 overflowing int64", 503, []string{"99999999999999999999"}, 1},
		{"503 blank", 503, []string{""}, 1},
		{"503 negative", 503, []string{"-1"}, 1},
		{"503 conflicting", 503, []string{"1", "2"}, 1},
		{"503 date within the limit", 503, []string{fixedNow().Add(3 * time.Second).Format(http.TimeFormat)}, 2},
		{"503 date too far", 503, []string{fixedNow().Add(time.Hour).Format(http.TimeFormat)}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, hits, sleeps := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
				for _, v := range tt.retryAfter {
					w.Header().Add("Retry-After", v)
				}
				w.WriteHeader(tt.status)
			})
			_, err := c.GetFacility(context.Background(), "4")
			if hits.Load() != tt.requests || len(*sleeps) != int(tt.requests)-1 {
				t.Fatalf("requests = %d sleeps = %v, want %d requests", hits.Load(), *sleeps, tt.requests)
			}
			var nf *NotFoundError
			var ue *UpstreamError
			switch {
			case tt.status == 404:
				if !errors.As(err, &nf) {
					t.Fatalf("err = %v, want NotFoundError", err)
				}
			case !errors.As(err, &ue) || ue.StatusCode != tt.status || ue.Blocked != (tt.status == 403 || tt.status == 429):
				t.Fatalf("err = %#v", err)
			}
			for _, d := range *sleeps {
				if d < 0 || d > maxRetryAfterDelay {
					t.Fatalf("slept %v", d)
				}
			}
		})
	}
}

func TestRetryAfter503Succeeds(t *testing.T) {
	var calls atomic.Int32
	c, _, sleeps := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(prtrtest.Files()[prtrtest.FacilitiesFile])
	})
	if _, err := c.GetFacility(context.Background(), "4"); err != nil {
		t.Fatal(err)
	}
	if len(*sleeps) != 1 || (*sleeps)[0] != 2*time.Second {
		t.Fatalf("sleeps = %v", *sleeps)
	}
}

func TestNetworkAndTLSErrorsAreNotRetried(t *testing.T) {
	c, hits, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	})
	var ue *UpstreamError
	if _, err := c.GetFacility(context.Background(), "4"); !errors.As(err, &ue) || hits.Load() != 1 {
		t.Fatalf("err = %v requests = %d", err, hits.Load())
	}

	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.Config.ErrorLog = nil
	srv.StartTLS()
	defer srv.Close()
	secure := NewClient(WithBaseURL(srv.URL))
	_, err := secure.GetFacility(context.Background(), "4")
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), "TLS verification failed") || strings.Contains(err.Error(), "://") {
		t.Fatalf("TLS error = %v", err)
	}
}

func TestBodyLimits(t *testing.T) {
	t.Run("declared length", func(t *testing.T) {
		c, _, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(maxBodyBytes+1))
			w.WriteHeader(http.StatusOK)
		})
		if _, err := c.GetFacility(context.Background(), "4"); err == nil || !strings.Contains(err.Error(), "download cap") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("chunked", func(t *testing.T) {
		c, _, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
			chunk := bytes.Repeat([]byte("a"), 1<<20)
			for i := 0; i < 17; i++ {
				if _, err := w.Write(chunk); err != nil {
					return
				}
				w.(http.Flusher).Flush()
			}
		})
		if _, err := c.GetFacility(context.Background(), "4"); err == nil || !strings.Contains(err.Error(), "download cap") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("content encoding", func(t *testing.T) {
		c, _, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write([]byte("x"))
		})
		if _, err := c.GetFacility(context.Background(), "4"); err == nil || !strings.Contains(err.Error(), "content encoding") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestRedirectGuard(t *testing.T) {
	const file = "/informes/descargas/PRTR_Espana_MITECO_Complejos.zip"
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(prtrtest.Files()[prtrtest.FacilitiesFile])
	}))
	defer other.Close()
	for name, location := range map[string]string{
		"other origin":  other.URL + file,
		"other scheme":  "https://127.0.0.1" + file,
		"other path":    "/informes/descargas/other.zip",
		"encoded path":  "/informes/descargas%2FPRTR_Espana_MITECO_Complejos.zip",
		"added query":   file + "?token=1",
		"empty query":   file + "?",
		"fragment":      file + "#x",
		"redirect loop": file,
	} {
		t.Run(name, func(t *testing.T) {
			c, hits, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusFound)
			})
			_, err := c.GetFacility(context.Background(), "4")
			var ue *UpstreamError
			if !errors.As(err, &ue) || !strings.Contains(err.Error(), "redirect") || strings.Contains(err.Error(), "token") {
				t.Fatalf("err = %v", err)
			}
			if name != "redirect loop" && hits.Load() != 1 {
				t.Fatalf("followed the redirect: %d requests", hits.Load())
			}
		})
	}
}

func TestValidateLoopbackBaseURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://LOCALHOST:8080/": "http://localhost:8080", "HTTP://127.0.0.1": "http://127.0.0.1", "https://[::1]:9": "https://[::1]:9",
	} {
		if got, err := ValidateLoopbackBaseURL(in); err != nil || got != want {
			t.Errorf("%q = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{
		"", "  ", "localhost", "ftp://localhost", "http://example.com", "http://127.0.0.2", "http://localhost.example.com", "http://user@localhost",
		"http://localhost/path", "http://localhost?q", "http://localhost#f", "http://localhost:", "http://localhost:0", "http://localhost:70000",
		"http://[::1%25lo]", "http://[::ffff:127.0.0.1]", "http://0.0.0.0", "http://local\u202ehost", "http://2130706433",
	} {
		var ve *ValidationError
		if got, err := ValidateLoopbackBaseURL(in); !errors.As(err, &ve) {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestLoopbackOverrideIgnoresProxyAndBlocksOtherHosts(t *testing.T) {
	c := NewClient(WithBaseURL("http://LOCALHOST:1"))
	tr := c.httpClient.Transport.(*http.Transport)
	if tr.Proxy != nil || !c.IsLoopbackOverride() || c.BaseURL() != "http://localhost:1" {
		t.Fatalf("override is not isolated: %+v", c)
	}
	if _, err := tr.DialContext(context.Background(), "tcp", "192.0.2.1:80"); err == nil || !strings.Contains(err.Error(), "non-loopback") {
		t.Fatalf("dial error = %v", err)
	}
	if production := NewClient(); production.IsLoopbackOverride() || production.BaseURL() != "https://prtr-es.miteco.gob.es" {
		t.Fatalf("production client = %+v", production)
	}
}

func TestCacheReuseExpiryAndEviction(t *testing.T) {
	now := fixedNow()
	c, hits := newTestClient(t, prtrtest.Files(), WithNowFunc(func() time.Time { return now }))
	get := func() {
		t.Helper()
		if _, err := c.GetFacility(context.Background(), "4"); err != nil {
			t.Fatal(err)
		}
	}
	get()
	get()
	if hits() != 1 {
		t.Fatalf("requests = %d, want a cache hit", hits())
	}
	now = now.Add(30 * time.Minute)
	get()
	if hits() != 2 {
		t.Fatalf("requests = %d, want a refresh after 30 minutes", hits())
	}

	bc := newBodyCache(time.Hour, 2, 10, func() time.Time { return now })
	put := func(key string, size int) bool {
		bc.mu.Lock()
		defer bc.mu.Unlock()
		now = now.Add(time.Second)
		return bc.putLocked(key, make([]byte, size), now)
	}
	put("a", 4)
	put("b", 4)
	put("c", 4) // entry limit evicts a
	if bc.entries["a"] != nil || len(bc.entries) != 2 {
		t.Fatalf("entries = %v", bc.entries)
	}
	put("d", 9) // byte limit evicts b and c
	if len(bc.entries) != 1 || bc.totalBytes != 9 || put("e", 11) {
		t.Fatalf("entries = %v bytes = %d", bc.entries, bc.totalBytes)
	}
	if defaultCacheMaxItems != 6 || defaultCacheMaxBytes != 32<<20 || defaultCacheTTL != 30*time.Minute {
		t.Fatal("cache defaults changed")
	}
}

func TestBadFilesAndErrorsAreNotCached(t *testing.T) {
	const file = prtrtest.FacilitiesFile
	files := map[string][]byte{file: prtrtest.Pack("PRTR_Espana_MITECO_Complejos.xml", "<ArrayOfComplejo><Complejo>")}
	c, hits := newTestClient(t, files)
	var fe *FormatError
	if _, err := c.GetFacility(context.Background(), "4"); !errors.As(err, &fe) {
		t.Fatalf("err = %v, want FormatError", err)
	}
	files[file] = prtrtest.Files()[file]
	if _, err := c.GetFacility(context.Background(), "4"); err != nil {
		t.Fatalf("a broken file stayed in the cache: %v", err)
	}
	if hits() != 2 {
		t.Fatalf("requests = %d", hits())
	}
}

func TestSimultaneousQueriesShareOneDownload(t *testing.T) {
	arrived, release := make(chan struct{}, 8), make(chan struct{})
	c, hits, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		_, _ = w.Write(prtrtest.Files()[prtrtest.FacilitiesFile])
	})
	owner, cancelOwner := context.WithCancel(context.Background())
	ownerErr := make(chan error, 1)
	go func() { _, err := c.GetFacility(owner, "4"); ownerErr <- err }()
	<-arrived

	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = c.GetFacility(context.Background(), "4")
		}()
	}
	// The owner gives up; one waiter must take over instead of inheriting the cancellation.
	cancelOwner()
	if err := <-ownerErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("owner error = %v", err)
	}
	<-arrived
	close(release)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("waiter %d: %v", i, err)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("requests = %d, want the canceled one and one shared", hits.Load())
	}
}

func TestRedactSensitive(t *testing.T) {
	in := "Get \"https://user:pw@host/x?key=1\": Bea\u202erer abc123, Authorization: Basic zzz, token=qqq\x1b[31m"
	got := RedactSensitive(in)
	for _, leak := range []string{"host", "pw", "abc123", "zzz", "qqq", "\x1b", "\u202e"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q leaks %q", got, leak)
		}
	}
}

func TestRedactSensitiveCredentialForms(t *testing.T) {
	for name, in := range map[string]string{
		"access token":         "access_token=LEAK",
		"client secret":        "client_secret: LEAK",
		"x-api-key":            "x-api-key: LEAK",
		"api-key":              "api-key=LEAK",
		"json key":             `{"token":"LEAK"}`,
		"json key and spaces":  `{"client_secret" : "LEAK LEAK"}`,
		"json escaped quote":   `{"password":"a\"LEAK"}`,
		"escaped json":         `{\"token\":\"LEAK LEAK\"}`,
		"single quotes":        `'pwd': 'LEAK LEAK'`,
		"passwd":               "passwd=LEAK",
		"pwd":                  "db-pwd=LEAK",
		"camel case":           "accessToken=LEAK",
		"key suffix":           "secret_key=LEAK",
		"token with scheme":    "x-auth-token: Basic LEAK",
		"cookie":               "Cookie: a=LEAK; b=LEAK, c=LEAK",
		"set-cookie":           "Set-Cookie: sid=LEAK; Path=/",
		"ftp url":              "ftp://u:LEAK@h",
		"url password with @":  "ftp://u:LEAK@LEAK@h/x",
		"url without password": "s3://LEAK@bucket",
		"bare userinfo":        "dial user:LEAK@host failed",
		"digest":               `Authorization: Digest username="a", realm="b", response=LEAK`,
		"proxy authorization":  "Proxy-Authorization: Basic LEAK",
		"json authorization":   `{"Authorization":"Digest a, response=LEAK"}`,
		"bearer in json":       `{"bearer":"LEAK"}`,
		"bearer after a tab":   "Bearer\tLEAK",
		"zero width space":     "Bea\u200brer LEAK",
		"word joiner":          "to\u2060ken=LEAK",
		"soft hyphen":          "Authori\u00adzation: Basic LEAK",
		"byte order mark":      "pass\ufeffword: LEAK",
		"invisible tag":        "coo\U000e0020kie: a=LEAK",
		"zero width in url":    "ftp:/\u200b/u:LEAK@h",
	} {
		t.Run(name, func(t *testing.T) {
			got := RedactSensitive(in)
			if strings.Contains(got, "LEAK") || !strings.Contains(got, "[redacted") {
				t.Errorf("RedactSensitive(%q) = %q", in, got)
			}
			if again := RedactSensitive(got); strings.Contains(again, "LEAK") {
				t.Errorf("second pass leaks: %q", again)
			}
		})
	}
}

func TestRedactSensitiveKeepsDiagnostics(t *testing.T) {
	for _, in := range []string{
		`unknown province "Atlantis"; expected one of: Alava, Alicante/Alacant, Coruña (A)`,
		"XML token exceeds the size limit",
		"authorization required by the server",
		"PRTR_Espana_MITECO_residuos2014.zip: line 3: unexpected element",
		"Fri, 25 Dec 2026 10:00:00 GMT",
	} {
		if got := RedactSensitive(in); got != in {
			t.Errorf("RedactSensitive(%q) = %q", in, got)
		}
	}
}
