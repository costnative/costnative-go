package costnative

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func headerServer(t *testing.T) (string, *[]http.Header) {
	t.Helper()
	var got []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Clone())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"thg_1","name":"Production","currency":"EUR"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &got
}

func TestRequestCarriesAuthAndUserAgent(t *testing.T) {
	url, got := headerServer(t)
	c := newTestClient(t, "cf_test_key", WithBaseURL(url))

	if _, err := c.getThing(context.Background(), "thg_1"); err != nil {
		t.Fatal(err)
	}
	h := (*got)[0]
	if h.Get("Authorization") != "Bearer cf_test_key" {
		t.Errorf("Authorization = %q", h.Get("Authorization"))
	}
	if h.Get("User-Agent") != "costnative-go" {
		t.Errorf("User-Agent = %q", h.Get("User-Agent"))
	}
	if h.Get("Accept") != "application/json" {
		t.Errorf("Accept = %q", h.Get("Accept"))
	}
}

func TestNewRefusesAnEmptyToken(t *testing.T) {
	for _, token := range []string{"", " \n"} {
		if c, err := New(token); c != nil || err == nil || !strings.Contains(err.Error(), "API token") {
			t.Errorf("New(%q) = %v, %v; want a refusal", token, c, err)
		}
	}
}

func TestUserAgentNamesTheReleaseABuildDependsOn(t *testing.T) {
	cases := []struct {
		name string
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{"a release as a dependency", &debug.BuildInfo{
			Main: debug.Module{Path: "example.com/app", Version: "(devel)"},
			Deps: []*debug.Module{{Path: "example.com/other", Version: "v2.0.0"}, {Path: modulePath, Version: "v1.4.2"}},
		}, true, "costnative-go/1.4.2"},
		{"the module itself", &debug.BuildInfo{Main: debug.Module{Path: modulePath, Version: "(devel)"}}, true, "costnative-go"},
		{"a copy under another module", &debug.BuildInfo{Main: debug.Module{Path: "example.com/provider", Version: "v0.3.0"}}, true, "costnative-go"},
		{"no build information", nil, false, "costnative-go"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := userAgent(tc.info, tc.ok); got != tc.want {
				t.Errorf("userAgent = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWithUserAgentComesBeforeTheClientsOwn(t *testing.T) {
	url, got := headerServer(t)
	c := newTestClient(t, "key", WithBaseURL(url), WithUserAgent("terraform-provider-costnative/0.1.0"))

	if _, err := c.getThing(context.Background(), "thg_1"); err != nil {
		t.Fatal(err)
	}
	if ua := (*got)[0].Get("User-Agent"); ua != "terraform-provider-costnative/0.1.0 "+DefaultUserAgent {
		t.Errorf("User-Agent = %q", ua)
	}
}

func TestWithHTTPClientSendsThroughItsTransport(t *testing.T) {
	var seen []*http.Request
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r)
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Body:       http.NoBody,
			Request:    r,
		}, nil
	})}
	c := newTestClient(t, "key", WithHTTPClient(hc))

	if err := c.deleteThing(context.Background(), "thg_1"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 {
		t.Fatalf("custom transport saw %d requests, want 1", len(seen))
	}
	r := seen[0]
	if r.URL.String() != DefaultBaseURL+"/v1/things/thg_1" || r.Method != http.MethodDelete {
		t.Errorf("request %s %s", r.Method, r.URL)
	}
	if r.Header.Get("Authorization") != "Bearer key" {
		t.Errorf("auth was not layered over the custom transport: %q", r.Header.Get("Authorization"))
	}
}

func TestNewClientLeavesTheCallersHTTPClientAlone(t *testing.T) {
	otherURL, other := headerServer(t)
	apiURL, _ := headerServer(t)
	hc := &http.Client{Timeout: 7 * time.Second}

	_ = newTestClient(t, "cf_secret_key", WithHTTPClient(hc), WithBaseURL(apiURL))

	if hc.Transport != nil || hc.Timeout != 7*time.Second {
		t.Errorf("caller's client changed: transport %T, timeout %s", hc.Transport, hc.Timeout)
	}
	resp, err := hc.Get(otherURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if v, ok := (*other)[0]["Authorization"]; ok {
		t.Errorf("the caller's own request to another host carried Authorization %q", v)
	}
}

func TestClientsSharingAnHTTPClientSendTheirOwnKeys(t *testing.T) {
	url, got := headerServer(t)
	hc := &http.Client{}
	first := newTestClient(t, "key_first", WithHTTPClient(hc), WithBaseURL(url))
	second := newTestClient(t, "key_second", WithHTTPClient(hc), WithBaseURL(url))

	for _, c := range []*Client{first, second, first} {
		if _, err := c.getThing(context.Background(), "thg_1"); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []string{"Bearer key_first", "Bearer key_second", "Bearer key_first"} {
		if h := (*got)[i].Get("Authorization"); h != want {
			t.Errorf("request %d Authorization = %q, want %q", i+1, h, want)
		}
	}
}

func TestClientsSharingAnHTTPClientRetryOnce(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	hc := &http.Client{}
	_ = newTestClient(t, "key", WithHTTPClient(hc), WithBaseURL(srv.URL))
	second := newTestClient(t, "key", WithHTTPClient(hc), WithBaseURL(srv.URL))

	if _, err := second.getThing(context.Background(), "thg_1"); statusOf(err) != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want the 503", err)
	}
	if n := calls.Load(); n != 4 {
		t.Fatalf("sent %d requests, want 1 + 3 retries", n)
	}
}

func TestWithTimeoutAppliesInEitherOrderWithoutChangingTheCallersClient(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	orders := map[string]func(*http.Client) []Option{
		"timeout first": func(hc *http.Client) []Option {
			return []Option{WithTimeout(50 * time.Millisecond), WithHTTPClient(hc)}
		},
		"timeout last": func(hc *http.Client) []Option {
			return []Option{WithHTTPClient(hc), WithTimeout(50 * time.Millisecond)}
		},
	}
	for name, options := range orders {
		t.Run(name, func(t *testing.T) {
			hc := &http.Client{Timeout: time.Minute}
			c := newTestClient(t, "key", append(options(hc), WithBaseURL(srv.URL))...)
			if got := attemptTimeout(t, c); got != 50*time.Millisecond {
				t.Fatalf("attempt timeout = %s, want 50ms", got)
			}

			_, err := c.triggerThing(context.Background(), "prv_1")
			var netErr net.Error
			if !errors.As(err, &netErr) || !netErr.Timeout() {
				t.Fatalf("err = %v, want a timeout", err)
			}
			if hc.Timeout != time.Minute {
				t.Errorf("caller's client timeout changed to %s", hc.Timeout)
			}
		})
	}
}

// attemptTimeout is the timeout each attempt runs under. The http.Client carries none, because it
// would bound the whole retry loop.
func attemptTimeout(t *testing.T, c *Client) time.Duration {
	t.Helper()
	if c.httpClient.Timeout != 0 {
		t.Fatalf("http.Client timeout = %s, want none", c.httpClient.Timeout)
	}
	return c.httpClient.Transport.(*retryTransport).attemptTimeout
}

func TestWithHTTPClientKeepsItsOwnTimeout(t *testing.T) {
	hc := &http.Client{Timeout: 7 * time.Second}
	if got := attemptTimeout(t, newTestClient(t, "key", WithHTTPClient(hc))); got != 7*time.Second {
		t.Fatalf("timeout = %s, want the caller's 7s", got)
	}
}

// A client given only a transport has no timeout of its own, which is no wish to wait without end.
func TestAnHTTPClientWithoutATimeoutGetsTheDefault(t *testing.T) {
	hc := &http.Client{Transport: http.DefaultTransport}
	if got := attemptTimeout(t, newTestClient(t, "key", WithHTTPClient(hc))); got != DefaultTimeout {
		t.Fatalf("timeout = %s, want %s", got, DefaultTimeout)
	}
	if got := attemptTimeout(t, newTestClient(t, "key", WithHTTPClient(hc), WithTimeout(0))); got != 0 {
		t.Fatalf("timeout = %s, want none", got)
	}
}

// net/http keeps the Authorization header on a redirect to the same host name, whatever the scheme, so
// following this one would send the token in clear.
func TestARedirectToPlainHTTPNeverGetsTheKey(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	t.Cleanup(target.Close)
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/things/thg_1", http.StatusMovedPermanently)
	}))
	t.Cleanup(api.Close)
	hc := api.Client()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return nil }

	_, err := newTestClient(t, "cf_secret_key", WithHTTPClient(hc), WithBaseURL(api.URL)).getThing(context.Background(), "thg_1")

	if refused := apiError(err); refused == nil || refused.Status != http.StatusMovedPermanently {
		t.Errorf("err = %v, want the redirect as the API's error", err)
	}
	if followed.Load() != 0 {
		t.Error("the redirect was followed")
	}
	if hc.CheckRedirect(nil, nil) != nil {
		t.Error("the caller's own client no longer follows redirects")
	}
}

func TestEveryRetryCarriesTheKey(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		n := len(seen)
		mu.Unlock()
		if n < 3 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"thg_1"}`))
	}))
	t.Cleanup(srv.Close)
	c := newTestClient(t, "cf_secret_key", WithBaseURL(srv.URL))

	if _, err := c.getThing(context.Background(), "thg_1"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := "[Bearer cf_secret_key Bearer cf_secret_key Bearer cf_secret_key]"; fmt.Sprint(seen) != want {
		t.Errorf("attempts carried %q, want %s", seen, want)
	}
}

func TestWithTimeoutBoundsTheRequest(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	c := newTestClient(t, "key", WithBaseURL(srv.URL), WithTimeout(50*time.Millisecond))

	// A POST without an Idempotency-Key is not retried, so the one timeout is what the caller sees.
	_, err := c.triggerThing(context.Background(), "prv_1")
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if statusOf(err) != 0 {
		t.Errorf("a timeout carries status %d", statusOf(err))
	}
}

func TestDefaultTimeoutIsBounded(t *testing.T) {
	if got := attemptTimeout(t, newTestClient(t, "key")); got != DefaultTimeout {
		t.Fatalf("timeout = %s, want %s", got, DefaultTimeout)
	}
}

func TestBaseURL(t *testing.T) {
	if got := newTestClient(t, "key").BaseURL(); got != DefaultBaseURL {
		t.Errorf("default base URL %q", got)
	}
	if got := newTestClient(t, "key", WithBaseURL("https://api.example.test")).BaseURL(); got != "https://api.example.test" {
		t.Errorf("base URL %q", got)
	}
}

func TestWorkspaceReturnsAnIndependentClient(t *testing.T) {
	base := newTestClient(t, "key", WithWorkspaceID("ws_a"))
	scoped := base.WithWorkspaceID("ws_b")
	if base.workspaceID != "ws_a" || scoped.workspaceID != "ws_b" {
		t.Fatalf("base %q, scoped %q", base.workspaceID, scoped.workspaceID)
	}
}

func TestNewRefusesABaseURLTheTokenMustNotTravelTo(t *testing.T) {
	for _, base := range []string{"http://api.costnative.com", "http://api.costnative.com/", "https://", "http://10.0.0.5:8080", "ftp://api.costnative.com", "api.costnative.com", "://broken", "http://bad host", ""} {
		c, err := New("cf_org_secret", WithBaseURL(base))
		if c != nil || err == nil || !strings.Contains(err.Error(), "base URL") {
			t.Errorf("%s: client %v, err %v, want a base URL refusal", base, c, err)
		}
		if strings.Contains(fmt.Sprint(err), "cf_org_secret") {
			t.Errorf("%s: the refusal names the token: %v", base, err)
		}
	}
}

func TestWithBaseURLAcceptsHTTPSAndLoopbackHTTP(t *testing.T) {
	for _, base := range []string{"https://api.costnative.com", "http://localhost:5200", "http://127.0.0.1:5200", "http://[::1]:5200"} {
		if err := checkBaseURL(base); err != nil {
			t.Errorf("%s: %v", base, err)
		}
	}
}

func TestWithBaseURLIgnoresATrailingSlash(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tokenType":"user"}`)
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct{ base, wantPath, wantBase string }{
		{srv.URL, "/v1/things/thg_1", srv.URL},
		{srv.URL + "/", "/v1/things/thg_1", srv.URL},
		{srv.URL + "//", "/v1/things/thg_1", srv.URL},
		{srv.URL + "/api", "/api/v1/things/thg_1", srv.URL + "/api"},
		{srv.URL + "/api/", "/api/v1/things/thg_1", srv.URL + "/api"},
	} {
		paths = nil
		c := newTestClient(t, "cf_test_key", WithBaseURL(tc.base))
		if _, err := c.getThing(context.Background(), "thg_1"); err != nil {
			t.Fatalf("%s: %v", tc.base, err)
		}
		if len(paths) != 1 || paths[0] != tc.wantPath {
			t.Errorf("%s: server saw %q, want [%s]", tc.base, paths, tc.wantPath)
		}
		if got := c.BaseURL(); got != tc.wantBase {
			t.Errorf("%s: BaseURL() = %q, want %q", tc.base, got, tc.wantBase)
		}
	}
}

// rateLimitedOnce answers the first request 429 with retryAfter and every later one 200.
func rateLimitedOnce(t *testing.T, retryAfter string, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"status":429,"title":"Too many requests","isRetryable":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"thg_1","name":"Production"}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestWithMaxRateLimitWaitZeroReturnsARateLimitAtOnceWithItsWait(t *testing.T) {
	var calls atomic.Int32
	srv := rateLimitedOnce(t, "2", &calls)
	c := newTestClient(t, "key", WithBaseURL(srv.URL), WithMaxRateLimitWait(0))
	slept := recordSleeps(c)

	_, err := c.getThing(context.Background(), "thg_1")
	var ae *CostnativeError
	if !errors.As(err, &ae) || !IsRateLimited(err) {
		t.Fatalf("err = %v, want the 429", err)
	}
	if calls.Load() != 1 || len(slept.all()) != 0 {
		t.Errorf("sent %d times and waited %v, want one attempt and no wait", calls.Load(), slept.all())
	}
	if ae.RetryAfter != 2*time.Second {
		t.Errorf("RetryAfter() = %s, want the 2s the API asked for", ae.RetryAfter)
	}
}

// A 429 that names no wait gets the backoff, and under WithMaxRateLimitWait(0) no wait at all is
// spent on rate limits, so it is returned at once as one that names its wait is.
func TestWithMaxRateLimitWaitZeroReturnsABareRateLimitAtOnce(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"status":429,"title":"Too many requests","isRetryable":true}`)
	}))
	t.Cleanup(srv.Close)
	c := newTestClient(t, "key", WithBaseURL(srv.URL), WithMaxRateLimitWait(0))
	slept := recordSleeps(c)

	if _, err := c.getThing(context.Background(), "thg_1"); !IsRateLimited(err) {
		t.Fatalf("err = %v, want the 429", err)
	}
	if calls.Load() != 1 || len(slept.all()) != 0 {
		t.Errorf("sent %d times and waited %v, want one attempt and no wait", calls.Load(), slept.all())
	}
}

func TestWithMaxRateLimitWaitZeroStillRetriesAServerError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"status":503,"title":"Unavailable","isRetryable":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"thg_1","name":"Production"}`)
	}))
	t.Cleanup(srv.Close)
	c := newTestClient(t, "key", WithBaseURL(srv.URL), WithMaxRateLimitWait(0))
	recordSleeps(c)

	if _, err := c.getThing(context.Background(), "thg_1"); err != nil || calls.Load() != 2 {
		t.Fatalf("err %v after %d attempts, want the backoff retry to succeed on the second", err, calls.Load())
	}
}

func TestWithMaxRateLimitWaitWaitsOutOnlyWhatItAllows(t *testing.T) {
	var calls atomic.Int32
	srv := rateLimitedOnce(t, "2", &calls)
	c := newTestClient(t, "key", WithBaseURL(srv.URL), WithMaxRateLimitWait(5*time.Second))
	slept := recordSleeps(c)
	if _, err := c.getThing(context.Background(), "thg_1"); err != nil {
		t.Fatalf("a 2s wait under a 5s bound: %v", err)
	}
	if waits := slept.all(); len(waits) != 1 || waits[0] != 2*time.Second {
		t.Errorf("waited %v, want the 2s asked for", waits)
	}

	var longer atomic.Int32
	srv = rateLimitedOnce(t, "10", &longer)
	c = newTestClient(t, "key", WithBaseURL(srv.URL), WithMaxRateLimitWait(5*time.Second))
	slept = recordSleeps(c)
	if _, err := c.getThing(context.Background(), "thg_1"); !IsRateLimited(err) || longer.Load() != 1 || len(slept.all()) != 0 {
		t.Errorf("a 10s wait over a 5s bound: err %v after %d attempts, waited %v; want the 429 at once", err, longer.Load(), slept.all())
	}
}

// failing answers every request with status and counts them.
func failing(t *testing.T, status int, calls *atomic.Int32) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestWithMaxRetriesCountsTheRetriesAndZeroTurnsThemAllOff(t *testing.T) {
	for _, tc := range []struct{ status, retries, attempts int }{
		{http.StatusServiceUnavailable, 1, 2},
		{http.StatusServiceUnavailable, 5, 6},
		{http.StatusServiceUnavailable, 0, 1},
		{http.StatusServiceUnavailable, -1, 1},
		{http.StatusTooManyRequests, 0, 1},
	} {
		t.Run(fmt.Sprintf("%d with %d", tc.status, tc.retries), func(t *testing.T) {
			var calls atomic.Int32
			c := newTestClient(t, "key", WithBaseURL(failing(t, tc.status, &calls)), WithMaxRetries(tc.retries), WithMaxRateLimitWait(time.Minute))
			recordSleeps(c)
			if _, err := c.getThing(context.Background(), "thg_1"); statusOf(err) != tc.status {
				t.Fatalf("err = %v, want the %d", err, tc.status)
			}
			if got := int(calls.Load()); got != tc.attempts {
				t.Errorf("sent %d times, want %d", got, tc.attempts)
			}
		})
	}
}
