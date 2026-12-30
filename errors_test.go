package costnative

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProblemDetailsDecode(t *testing.T) {
	c, _ := testClient(t, stub{400, `{
		"type": "https://www.rfc-editor.org/rfc/rfc7231#section-6.5.1",
		"title": "One or more validation errors occurred.",
		"status": 400,
		"instance": "/v1/things",
		"traceId": "0HN:00000001",
		"errors": [
			{"field": "currency", "reason": "'Currency' must be 3 characters in length."},
			{"field": "name", "reason": "'Name' must not be empty."}
		]
	}`})

	_, err := c.createThing(context.Background(), "n")
	var apiErr *CostnativeError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want a CostnativeError", err)
	}
	if statusOf(err) != 400 {
		t.Errorf("status helpers disagree with %d", apiErr.Status)
	}
	if apiErr.TraceID != "0HN:00000001" || len(apiErr.FieldErrors) != 2 || apiErr.FieldErrors[0].Field != "currency" {
		t.Errorf("decoded %+v", apiErr)
	}
	msg := err.Error()
	if !strings.Contains(msg, "'Currency' must be 3 characters") || !strings.Contains(msg, "(trace 0HN:00000001)") {
		t.Errorf("message %q lost the validation errors or trace", msg)
	}
}

// The API's problems as each source writes them: the command validator's generic detail beside
// the fields it refused, the endpoint validator's fields with no detail, and the refusals whose
// detail already states their one entry.
func TestMessageAddsTheFieldErrorsTheDetailLeavesOut(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"command validator": {
			`{"title":"Validation Failed","status":400,"code":"validation_failed",
			"detail":"One or more validation errors occurred",
			"errors":[{"field":"minAmount","reason":"'min Amount' must be greater than 0."},
			{"field":"filter","reason":"Unknown field 'cost.provider' at position 1"}]}`,
			"One or more validation errors occurred; minAmount: 'min Amount' must be greater than 0.; " +
				"filter: Unknown field 'cost.provider' at position 1",
		},
		"endpoint validator": {
			`{"title":"Validation Failed","status":400,"code":"validation_failed",
			"errors":[{"field":"currency","reason":"'Currency' must be 3 characters in length."},
			{"field":null,"reason":"Exactly one of amount and amountByMonth is required."}]}`,
			"currency: 'Currency' must be 3 characters in length.; Exactly one of amount and amountByMonth is required.",
		},
		"one handler failure": {
			`{"title":"Validation Failed","status":400,"code":"validation_failed",
			"detail":"Unknown channel","errors":[{"field":"channelIds","reason":"Unknown channel"}]}`,
			"channelIds: Unknown channel",
		},
		"one reason on two fields": {
			`{"title":"Validation Failed","status":400,"code":"validation_failed","detail":"Pick one",
			"errors":[{"field":"start","reason":"Pick one"},{"field":"range","reason":"pick one"},
			{"field":"end","reason":"Too late"}]}`,
			"start, range: Pick one; end: Too late",
		},
		"detail that says more than its entry": {
			`{"title":"Validation Failed","status":400,"code":"validation_failed",
			"detail":"Not saved: unknown channel","errors":[{"field":"channelIds","reason":"Unknown channel"}]}`,
			"Not saved: unknown channel",
		},
		"missing capability": {
			`{"title":"Authentication Error","status":403,"code":"forbidden",
			"detail":"API token lacks capability: manageTeam",
			"errors":[{"field":null,"reason":"manageTeam","code":"missing_capability"}]}`,
			"API token lacks capability: manageTeam",
		},
		"no detail or errors": {
			`{"title":"Validation Failed","status":400,"code":"validation_failed"}`,
			"Validation Failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := parseError(&http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {problemMediaType}},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}, time.Now())
			var apiErr *CostnativeError
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v, want a CostnativeError", err)
			}
			if got := apiErr.Message(); got != tc.want {
				t.Errorf("Message() = %q\nwant        %q", got, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Error() = %q, want it to carry the message", err.Error())
			}
		})
	}
}

func TestErrorCodeAndRetryableDecode(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": {problemMediaType}, "Retry-After": {"42"}},
		Body: io.NopCloser(strings.NewReader(`{"title":"Rate Limit Exceeded","status":429,"code":"rate_limit_exceeded",
		"isRetryable":true,"detail":"API call quota exceeded: at most 100 per 1m."}`)),
	}

	err := parseError(resp, time.Now())
	var apiErr *CostnativeError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want a CostnativeError", err)
	}
	if apiErr.Code != "rate_limit_exceeded" || !isRetryable(err) || !IsRateLimited(err) {
		t.Errorf("decoded %+v", apiErr)
	}
	if want := "costnative: 429 rate_limit_exceeded: API call quota exceeded: at most 100 per 1m.; retry in 42s"; err.Error() != want {
		t.Errorf("message %q, want %q", err, want)
	}
}

func TestProblemDetailPreferred(t *testing.T) {
	c, _ := testClient(t, stub{404, `{"status":404,"title":"Not Found","code":"not_found","detail":"Workspace not found"}`})

	_, err := c.getThing(context.Background(), "thg_1")
	if !IsNotFound(err) {
		t.Fatalf("err = %v, want not found", err)
	}
	var apiErr *CostnativeError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %T, want *CostnativeError", err)
	}
	if got := apiErr.Message(); got != "Workspace not found" {
		t.Errorf("message %q", got)
	}
}

func TestNonJSONErrorKeepsBody(t *testing.T) {
	c, _ := testClient(t, stub{502, "upstream gone"})

	_, err := c.triggerThing(context.Background(), "prv_1")
	if !isServerError(err) || !strings.Contains(err.Error(), "upstream gone") {
		t.Fatalf("err = %v", err)
	}
}

// TestEveryErrorStatusMapsToItsHelper holds each status to exactly the helpers that should
// recognise it, and to the retry policy: a GET is resent on 429 and 5xx, never on another 4xx.
func TestEveryErrorStatusMapsToItsHelper(t *testing.T) {
	type helpers struct {
		unauthorized, forbidden                                                           bool
		notFound, conflict, stale, rateLimited, planUpgrade, missingCapability, keyReused bool
	}
	cases := []struct {
		status    int
		code      string
		retryable bool
		want      helpers
		attempts  int32
	}{
		{400, "validation_failed", false, helpers{}, 1},
		{401, "unauthorized", false, helpers{unauthorized: true}, 1},
		{403, "forbidden", false, helpers{forbidden: true}, 1},
		{404, "not_found", false, helpers{notFound: true}, 1},
		{404, "operation_not_found", false, helpers{}, 1},
		{409, "conflict", false, helpers{conflict: true}, 1},
		{412, "precondition_failed", false, helpers{stale: true}, 1},
		{422, "unprocessable", false, helpers{}, 1},
		{403, "plan_upgrade_required", false, helpers{forbidden: true, planUpgrade: true}, 1},
		{422, "idempotency_key_reused", false, helpers{keyReused: true}, 1},
		// A Retry-After of 0 counts a second against the minute of rate-limit waits: 60 waits, 61 attempts.
		{429, "rate_limit_exceeded", true, helpers{rateLimited: true}, 61},
		{500, "internal_error", false, helpers{}, 4},
		{503, "service_unavailable", true, helpers{}, 4},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status)+" "+tc.code, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Retry-After", "0")
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"title":%q,"status":%d,"code":%q,"isRetryable":%t,"traceId":"00-abc-01"}`,
					http.StatusText(tc.status), tc.status, tc.code, tc.retryable)
			}))
			t.Cleanup(srv.Close)
			c := newTestClient(t, "key", WithBaseURL(srv.URL))

			_, err := c.getThing(context.Background(), "thg_1")
			got := helpers{IsUnauthorized(err), IsForbidden(err), IsNotFound(err), IsConflict(err), IsPreconditionFailed(err), IsRateLimited(err),
				IsPlanUpgradeRequired(err), IsMissingCapability(err), IsIdempotencyKeyReused(err)}
			if got != tc.want {
				t.Errorf("helpers %+v, want %+v", got, tc.want)
			}
			if statusOf(err) != tc.status || isRetryable(err) != tc.retryable {
				t.Errorf("status %d retryable %v", statusOf(err), isRetryable(err))
			}
			if !strings.Contains(err.Error(), http.StatusText(tc.status)) || !strings.Contains(err.Error(), "(trace 00-abc-01)") {
				t.Errorf("message %q", err.Error())
			}
			if calls.Load() != tc.attempts {
				t.Errorf("sent %d times, want %d", calls.Load(), tc.attempts)
			}
		})
	}
}

func TestMessageFallsBackToTheMostSpecificField(t *testing.T) {
	cases := []struct {
		err  CostnativeError
		want string
	}{
		{CostnativeError{Status: 400, Detail: "d", title: "t", FieldErrors: []FieldError{{Reason: "r"}}}, "d; r"},
		{CostnativeError{Status: 400, title: "t", FieldErrors: []FieldError{{Reason: "r1"}, {Reason: "r2"}}}, "r1; r2"},
		{CostnativeError{Status: 409, title: "Conflict on name"}, "Conflict on name"},
		{CostnativeError{Status: 502}, "Bad Gateway"},
	}
	for _, tc := range cases {
		if got := tc.err.Message(); got != tc.want {
			t.Errorf("%+v: message %q, want %q", tc.err, got, tc.want)
		}
	}
	if got := (&CostnativeError{Status: 404, Detail: "gone"}).Error(); got != "costnative: 404: gone" {
		t.Errorf("error without a trace %q", got)
	}
}

func TestHelpersIgnoreOtherErrors(t *testing.T) {
	for _, err := range []error{nil, errors.New("dial tcp: refused"), context.Canceled} {
		if IsUnauthorized(err) || IsForbidden(err) || IsNotFound(err) || IsConflict(err) || IsPreconditionFailed(err) || IsRateLimited(err) || IsPlanUpgradeRequired(err) ||
			IsMissingCapability(err) || IsIdempotencyKeyReused(err) || HasCode(err, CodeAWSAccessPending) {
			t.Errorf("%v matched an API error helper", err)
		}
	}

	wrapped := fmt.Errorf("creating provider: %w", &CostnativeError{Status: 409})
	if !IsConflict(wrapped) || statusOf(wrapped) != 409 {
		t.Errorf("a wrapped CostnativeError was not recognised")
	}
}

func TestHasCodeReadsTheErrorEntries(t *testing.T) {
	c, _ := testClient(t, stub{409, `{"title":"Provider connection is not ready","status":409,"code":"conflict",
		"isRetryable":true,"errors":[{"field":"datasetId","reason":"The billing export dataset is not shared yet.",
		"code":"gcp_access_pending"}]}`})

	_, err := c.triggerThing(context.Background(), "prv_1")
	if !HasCode(err, CodeGCPAccessPending) {
		t.Fatalf("err = %v, want %s", err, CodeGCPAccessPending)
	}
	if HasCode(err, CodeAWSAccessPending) || HasCode(err, CodeAzureAccessPending) {
		t.Error("matched a code the response did not carry")
	}
	if HasCode(err, "conflict") {
		t.Error("matched the problem's top-level code; HasCode reads the error entries")
	}
}

func TestMalformedProblemKeepsTheRawBody(t *testing.T) {
	c, _ := testClient(t,
		stub{400, `{"title": "truncated`},
		stub{500, ""},
	)

	_, err := c.triggerThing(context.Background(), "prv_1")
	var apiErr *CostnativeError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 || apiErr.Detail != `{"title": "truncated` {
		t.Fatalf("err = %#v", err)
	}

	_, err = c.triggerThing(context.Background(), "prv_1")
	if !errors.As(err, &apiErr) || apiErr.Message() != "Internal Server Error" {
		t.Fatalf("an empty 500 body gave %v", err)
	}
}

func TestMissingCapabilityNamesTheCapabilityA403Lacks(t *testing.T) {
	for name, entry := range map[string]string{
		"in params":                      `{"field":null,"reason":"The API token lacks a capability.","code":"missing_capability","params":{"capability":"manageTeam"}}`,
		"in reason, from an older API":   `{"field":null,"reason":"manageTeam","code":"missing_capability"}`,
		"in reason, beside other params": `{"field":null,"reason":"manageTeam","code":"missing_capability","params":{"addedLater":"x"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := testClient(t, stub{403, `{"title":"Forbidden","status":403,"code":"forbidden",
				"detail":"API token lacks capability: manageTeam","errors":[` + entry + `]}`})

			_, err := c.createThing(context.Background(), "n")
			capability, ok := MissingCapability(err)
			if !ok || capability != "manageTeam" {
				t.Errorf("MissingCapability() = %q, %v; want manageTeam, true", capability, ok)
			}
			if !IsMissingCapability(err) {
				t.Errorf("IsMissingCapability false for %v", err)
			}
		})
	}
}

func TestFieldErrorCarriesTheValuesOfARefusal(t *testing.T) {
	c, _ := testClient(t, stub{422, `{"title":"Limit Exceeded","status":422,"code":"limit_exceeded","detail":"Too many.",
		"errors":[{"field":null,"reason":"Too many.","code":"plan_limit_reached","params":{"limit":"maxConnections","allowed":"3"}},
		{"field":"name","reason":"Taken."}]}`})

	_, err := c.createThing(context.Background(), "n")
	var apiErr *CostnativeError
	if !errors.As(err, &apiErr) || len(apiErr.FieldErrors) != 2 {
		t.Fatalf("err = %v, want a CostnativeError with two entries", err)
	}
	if got := apiErr.FieldErrors[0].Params; !maps.Equal(got, map[string]string{"limit": "maxConnections", "allowed": "3"}) {
		t.Errorf("Params = %v", got)
	}
	if got := apiErr.FieldErrors[1].Params; got != nil {
		t.Errorf("Params of an entry without any = %v, want nil", got)
	}
}

func TestMissingCapabilityIgnoresEveryOtherRefusal(t *testing.T) {
	for name, err := range map[string]error{
		"a scope 403":                            &CostnativeError{Status: 403, Detail: "Workspace token cannot access other workspaces"},
		"a plan 403":                             &CostnativeError{Status: 403, FieldErrors: []FieldError{{Field: "plan", Reason: "pro", Code: "plan_upgrade_required"}}},
		"a 400 naming a field called capability": &CostnativeError{Status: 400, FieldErrors: []FieldError{{Field: "capability", Reason: "viewCosts", Code: "missing_capability"}}},
		"a 403 whose capability entry is not errors[0]": &CostnativeError{Status: 403, FieldErrors: []FieldError{
			{Field: "plan", Reason: "pro", Code: "plan_upgrade_required"},
			{Field: "capability", Reason: "viewCosts", Code: "missing_capability"},
		}},
		"not an API error": fmt.Errorf("network down"),
	} {
		if IsMissingCapability(err) {
			t.Errorf("%s: IsMissingCapability = true", name)
		}
		if _, ok := MissingCapability(err); ok {
			t.Errorf("%s: MissingCapability ok = true", name)
		}
	}
}

// Only the API's problem details say an object is gone. A 404 in any other media type is the edge
// answering for a backend that is not routed yet, such as Traefik's "404 page not found" while a
// container is recreated, and a caller that took it as gone would drop a resource that exists.
func TestOnlyAProblemDetails404IsNotFound(t *testing.T) {
	cases := []struct {
		contentType string
		body        string
		notFound    bool
	}{
		{"application/problem+json", `{"status":404,"title":"Not Found","code":"not_found"}`, true},
		{"Application/Problem+JSON; charset=utf-8", `{"status":404,"title":"Not Found","code":"not_found"}`, true},
		{"text/plain; charset=utf-8", "404 page not found\n", false},
		{"text/html", "<html><body>Not Found</body></html>", false},
		{"application/json", `{"status":404,"title":"Not Found","code":"not_found"}`, false},
		{"", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.contentType, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.contentType != "" {
					w.Header().Set("Content-Type", tc.contentType)
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			c := newTestClient(t, "key", WithBaseURL(srv.URL))
			slept := recordSleeps(c)

			_, err := c.getThing(context.Background(), "thg_1")
			var apiErr *CostnativeError
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v, want a CostnativeError", err)
			}
			if IsNotFound(err) != tc.notFound {
				t.Errorf("IsNotFound = %v, want %v", IsNotFound(err), tc.notFound)
			}
			if apiErr.Status != http.StatusNotFound {
				t.Errorf("status %d, want 404", apiErr.Status)
			}
			if tc.notFound {
				if calls.Load() != 1 || isRetryable(err) {
					t.Errorf("sent %d times, retryable %v: a problem details 404 is final", calls.Load(), isRetryable(err))
				}
				return
			}
			if calls.Load() != 4 || len(slept.all()) != 3 || !isRetryable(err) {
				t.Errorf("sent %d times after waits %v, retryable %v: want the edge's 404 retried like a 5xx",
					calls.Load(), slept.all(), isRetryable(err))
			}
		})
	}
}

// A 404 says an object is missing only with the API's code for it, not_found. Any other 404 the API
// answers, such as one for a path it does not serve, leaves the object as it was: a caller that took
// it as gone would drop from its state, or count as deleted, an object that still exists.
func TestIsNotFoundReadsTheCode(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
		notFound    bool
	}{
		{"not_found", "application/problem+json", `{"status":404,"title":"Not Found","code":"not_found"}`, true},
		{"another code", "application/problem+json", `{"status":404,"title":"Not Found","code":"operation_not_found"}`, false},
		{"no code", "application/problem+json", `{"status":404,"title":"Not Found"}`, false},
		{"a body that does not parse", "application/problem+json", `{"status":404,"code":"not_fo`, false},
		{"plain text", "text/plain; charset=utf-8", "404 page not found\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			c := newTestClient(t, "key", WithBaseURL(srv.URL))
			recordSleeps(c)

			_, err := c.getThing(context.Background(), "thg_1")
			if statusOf(err) != http.StatusNotFound {
				t.Fatalf("err = %v, want a 404", err)
			}
			if IsNotFound(err) != tc.notFound {
				t.Errorf("IsNotFound = %v, want %v", IsNotFound(err), tc.notFound)
			}
		})
	}
}

func TestPlainTextNotFoundKeepsItsBody(t *testing.T) {
	c := retryingClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "404 page not found\n")
	})

	_, err := c.getThing(context.Background(), "thg_1")
	if err == nil || err.Error() != "costnative: 404: 404 page not found" {
		t.Fatalf("err = %v", err)
	}
}

func TestCostnativeErrorRetryAfterIsTheWaitA429AskedFor(t *testing.T) {
	now := time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		status int
		header http.Header
		want   time.Duration
	}{
		"Retry-After on a 429":      {http.StatusTooManyRequests, http.Header{"Retry-After": {"120"}}, 2 * time.Minute},
		"RateLimit-Reset alone":     {http.StatusTooManyRequests, http.Header{"Ratelimit-Reset": {"90"}}, 90 * time.Second},
		"a 429 naming no wait":      {http.StatusTooManyRequests, http.Header{}, 0},
		"Retry-After on a 503":      {http.StatusServiceUnavailable, http.Header{"Retry-After": {"30"}}, 0},
		"a 404 with no wait at all": {http.StatusNotFound, http.Header{}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			resp := &http.Response{StatusCode: c.status, Header: c.header, Body: io.NopCloser(strings.NewReader(`{"title":"refused"}`))}
			var ae *CostnativeError
			if !errors.As(parseError(resp, now), &ae) {
				t.Fatal("not a CostnativeError")
			}
			if got := ae.RetryAfter; got != c.want {
				t.Errorf("RetryAfter() = %s, want %s", got, c.want)
			}
		})
	}
}

func TestIsPlanUpgradeRequiredReadsTheStatusAndCode(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"the plan refusal", http.StatusForbidden, `{"status":403,"title":"Plan upgrade required","code":"plan_upgrade_required"}`, true},
		{"another 403", http.StatusForbidden, `{"status":403,"title":"Forbidden","code":"forbidden"}`, false},
		{"the code on another status", http.StatusUnprocessableEntity, `{"status":422,"title":"Unprocessable","code":"plan_upgrade_required"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			c := newTestClient(t, "key", WithBaseURL(srv.URL))
			recordSleeps(c)

			_, err := c.getThing(context.Background(), "thg_1")
			if err == nil {
				t.Fatal("the refusal answered no error")
			}
			if IsPlanUpgradeRequired(err) != tc.want {
				t.Errorf("IsPlanUpgradeRequired = %v, want %v for %v", IsPlanUpgradeRequired(err), tc.want, err)
			}
		})
	}
	if IsPlanUpgradeRequired(errors.New("plan_upgrade_required")) {
		t.Error("a plain error read as the plan refusal")
	}
}

// What a customer quotes to support is on the error, whoever answered.
func TestAnErrorCarriesTheRequestID(t *testing.T) {
	for name, body := range map[string]string{
		"the API":        `{"title":"Conflict","status":409,"code":"conflict"}`,
		"a proxy's text": "upstream gone",
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestClient(t, "key", WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusConflict, Header: http.Header{"X-Request-Id": {"req_1"}},
					Body: io.NopCloser(strings.NewReader(body)), Request: r,
				}, nil
			})}))
			var info ResponseInfo
			_, err := c.getThing(context.Background(), "thg_1", ResponseInto(&info))
			if apiErr := apiError(err); apiErr == nil || apiErr.RequestID != "req_1" {
				t.Fatalf("err = %#v, want RequestID req_1", err)
			}
			if info.RequestID != "req_1" || info.Status != http.StatusConflict {
				t.Errorf("info = %+v", info)
			}
		})
	}
}
