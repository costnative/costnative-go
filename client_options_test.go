package costnative

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

type optionsTable struct {
	Options []struct {
		Name, Go       string
		Default        any
		DefaultSeconds float64
	}
	Construct []struct {
		Name, URL, BaseURL, Authorization string
		Token                             *string
		TimeoutSeconds                    *float64
		Refused                           bool
	}
	UserAgent []struct {
		Name, UserAgent, Prefix string
	}
	Agents []struct {
		Name, UserAgent string
		Agent           *string
	}
	Calls     []tableCall
	Redirects []struct {
		Name, Send, To, Detail string
		Status                 int
	}
	Lists []struct {
		Name, Detail string
		Links        []string
		Requests     int
	}
}

type tableCall struct {
	Name, Send              string
	MaxRetries              *int
	MaxRateLimitWaitSeconds *int
	TimeoutSeconds          *float64
	CallTimeoutSeconds      *float64
	LimitSeconds            *float64
	Replies                 []tableReply
	Attempts                int
	Waits                   []*float64
	Failure                 *tableFailure
	Refused                 bool
}

type tableReply struct {
	Status        int
	Headers       map[string]string
	Problem, JSON json.RawMessage
	Text, HTML    string
	Lost, Timeout bool
	Empty, Cut    bool
}

type tableFailure struct {
	Status                           int
	Code, Detail, TraceID, RequestID *string
	Message                          *string
	IsRetryable                      *bool
	RetryAfterSeconds                *float64
	FieldErrors                      *[]FieldError
	Is                               *[]string
	MissingCapability, HasCode       *string
	Connection                       *struct{ Timeout bool }
}

func readOptionsTable(t *testing.T) optionsTable {
	t.Helper()
	raw, err := os.ReadFile("testdata/client-options.json")
	if err != nil {
		t.Fatal(err)
	}
	var table optionsTable
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	return table
}

func TestTheTableNamesEveryOption(t *testing.T) {
	options := map[string]any{
		"WithWorkspaceID": WithWorkspaceID, "WithAgent": WithAgent, "WithBaseURL": WithBaseURL, "WithTimeout": WithTimeout, "WithMaxRetries": WithMaxRetries,
		"WithMaxRateLimitWait": WithMaxRateLimitWait, "WithUserAgent": WithUserAgent, "WithHTTPClient": WithHTTPClient, "New": New,
	}
	defaults := map[string]any{"WithBaseURL": DefaultBaseURL, "WithTimeout": DefaultTimeout, "WithMaxRateLimitWait": defaultMaxRetryAfter}
	table := readOptionsTable(t)
	if len(table.Options) != len(options) {
		t.Errorf("the table has %d options, want %d", len(table.Options), len(options))
	}
	for _, option := range table.Options {
		if options[option.Go] == nil {
			t.Errorf("%s: this client has no %s", option.Name, option.Go)
		}
		want := option.Default
		if option.DefaultSeconds != 0 {
			want = time.Duration(option.DefaultSeconds) * time.Second
		}
		if got, ok := defaults[option.Go]; ok && got != want {
			t.Errorf("%s is %v by default, want %v", option.Go, got, want)
		}
	}
}

func TestClientsAreMadeAsTheTableSays(t *testing.T) {
	for _, tc := range readOptionsTable(t).Construct {
		t.Run(tc.Name, func(t *testing.T) {
			var sent, authorization string
			options := []Option{WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				sent, authorization = r.URL.String(), r.Header.Get("Authorization")
				return tableReply{Status: http.StatusOK}.response(r)
			})})}
			if tc.BaseURL != "" {
				options = append(options, WithBaseURL(tc.BaseURL))
			}
			if tc.TimeoutSeconds != nil {
				options = append(options, WithTimeout(seconds(*tc.TimeoutSeconds)))
			}
			token := "key"
			if tc.Token != nil {
				token = *tc.Token
			}
			c, err := New(token, options...)
			if (err != nil) != tc.Refused {
				t.Fatalf("New: %v, refused should be %t", err, tc.Refused)
			}
			if tc.Refused {
				if secret := strings.TrimSpace(token); secret != "" && tc.Token != nil && strings.Contains(err.Error(), secret) {
					t.Errorf("the error quotes the token: %v", err)
				}
				return
			}
			if _, err := c.getThing(context.Background(), "thg_1"); err != nil || sent != tc.URL {
				t.Errorf("sent to %q, %v; want %q", sent, err, tc.URL)
			}
			if tc.Authorization != "" && authorization != tc.Authorization {
				t.Errorf("Authorization = %q, want %q", authorization, tc.Authorization)
			}
		})
	}
}

func TestUserAgentsAreAsTheTableSays(t *testing.T) {
	for _, tc := range readOptionsTable(t).UserAgent {
		url, got := headerServer(t)
		options := []Option{WithBaseURL(url)}
		if tc.UserAgent != "" {
			options = append(options, WithUserAgent(tc.UserAgent))
		}
		if _, err := newTestClient(t, "key", options...).getThing(context.Background(), "thg_1"); err != nil {
			t.Fatal(err)
		}
		if ua := (*got)[0].Get("User-Agent"); ua != tc.Prefix+DefaultUserAgent {
			t.Errorf("%s: User-Agent = %q", tc.Name, ua)
		}
	}
}

func TestAnAgentIsMarkedAsTheTableSays(t *testing.T) {
	for _, tc := range readOptionsTable(t).Agents {
		url, got := headerServer(t)
		options := []Option{WithBaseURL(url), WithUserAgent(tc.UserAgent)}
		if tc.Agent != nil {
			options = append(options, WithAgent(*tc.Agent))
		}
		if _, err := newTestClient(t, "key", options...).getThing(context.Background(), "thg_1"); err != nil {
			t.Fatal(err)
		}
		sent := (*got)[0].Values(AgentHeader)
		if tc.Agent == nil && sent != nil || tc.Agent != nil && !slices.Equal(sent, []string{*tc.Agent}) {
			t.Errorf("%s: %s = %q", tc.Name, AgentHeader, sent)
		}
	}
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func (reply tableReply) response(r *http.Request) (*http.Response, error) {
	if reply.Lost {
		return nil, io.ErrUnexpectedEOF
	}
	if reply.Timeout {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	header, body := http.Header{}, cmp.Or(reply.Text, `{"id":"thg_1"}`)
	switch {
	case reply.Problem != nil:
		header.Set("Content-Type", problemMediaType)
		body = string(reply.Problem)
	case reply.JSON != nil:
		header.Set("Content-Type", "application/json")
		body = string(reply.JSON)
	case reply.HTML != "":
		header.Set("Content-Type", "text/html")
		body = reply.HTML
	case reply.Empty:
		body = ""
	case reply.Text != "" || reply.Status >= 400:
		header.Set("Content-Type", "text/plain")
	default:
		header.Set("Content-Type", "application/json")
	}
	for name, value := range reply.Headers {
		header.Set(name, value)
	}
	answer := io.Reader(strings.NewReader(body))
	if reply.Cut {
		answer = io.MultiReader(strings.NewReader(`{"id":`), iotest.ErrReader(io.ErrUnexpectedEOF))
	}
	return &http.Response{StatusCode: reply.Status, Header: header, Body: io.NopCloser(answer), Request: r}, nil
}

func (tc tableCall) run(c *Client) error {
	ctx, id := context.Background(), "thg_1"
	var err error
	var options []RequestOption
	if tc.CallTimeoutSeconds != nil {
		options = append(options, Timeout(seconds(*tc.CallTimeoutSeconds)))
	}
	switch tc.Send {
	case "read":
		_, err = c.getThing(ctx, id, options...)
	case "create":
		_, err = c.createThing(ctx, "a")
	case "action":
		_, err = c.triggerThing(ctx, id)
	case "update":
		_, err = c.updateThing(ctx, id, "a")
	case "updateIfMatch":
		_, err = c.updateThing(ctx, id, "a", IfMatch(`"1"`))
	case "delete":
		err = c.deleteThing(ctx, id)
	case "deleteIfMatch":
		err = c.deleteThing(ctx, id, IfMatch(`"1"`))
	case "deleteWithEmptyIfMatch":
		err = c.deleteThing(ctx, id, IfMatch(""))
	case "readWithoutId":
		_, err = c.getThing(ctx, "")
	default:
		err = errors.New("the table sends " + tc.Send + ", which this test does not know")
	}
	return err
}

func TestCallsRunAsTheTableSays(t *testing.T) {
	for _, tc := range readOptionsTable(t).Calls {
		t.Run(tc.Name, func(t *testing.T) {
			attempts := 0
			keys := map[string]bool{}
			options := []Option{WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				attempts++
				if attempts > len(tc.Replies) {
					t.Fatalf("request %d has no reply", attempts)
				}
				keys[r.Header.Get(idempotencyKeyHeader)] = true
				if tc.LimitSeconds != nil {
					checkLimit(t, r.Context(), *tc.LimitSeconds)
				}
				return tc.Replies[attempts-1].response(r)
			})})}
			if slices.ContainsFunc(tc.Replies, func(reply tableReply) bool { return reply.Timeout }) {
				options = append(options, WithTimeout(20*time.Millisecond))
			}
			if tc.TimeoutSeconds != nil {
				options = append(options, WithTimeout(seconds(*tc.TimeoutSeconds)))
			}
			if tc.MaxRetries != nil {
				options = append(options, WithMaxRetries(*tc.MaxRetries))
			}
			if tc.MaxRateLimitWaitSeconds != nil {
				options = append(options, WithMaxRateLimitWait(time.Duration(*tc.MaxRateLimitWaitSeconds)*time.Second))
			}
			c := newTestClient(t, "key", options...)
			sleeps := recordSleeps(c)

			err := tc.run(c)

			if attempts != tc.Attempts {
				t.Errorf("sent %d times, want %d", attempts, tc.Attempts)
			}
			if len(keys) > 1 {
				t.Errorf("one call was sent under the keys %v", keys)
			}
			waits := sleeps.all()
			if len(waits) != len(tc.Waits) {
				t.Fatalf("waited %v, want %d waits", waits, len(tc.Waits))
			}
			for i, want := range tc.Waits {
				if want != nil && waits[i].Seconds() != *want {
					t.Errorf("wait %d is %s, want %vs", i+1, waits[i], *want)
				}
			}
			if tc.Refused {
				if err == nil || apiError(err) != nil {
					t.Errorf("err = %v, want the call refused", err)
				}
				return
			}
			if tc.Failure == nil {
				if err != nil {
					t.Errorf("failed: %v", err)
				}
				return
			}
			tc.Failure.check(t, err)
		})
	}
}

// checkLimit holds an attempt to the seconds it may still take, 0 for no limit.
func checkLimit(t *testing.T, attempt context.Context, want float64) {
	t.Helper()
	deadline, limited := attempt.Deadline()
	if left := time.Until(deadline).Seconds(); limited != (want > 0) || (limited && (left > want || left < want-5)) {
		t.Errorf("the attempt has %.1f seconds left, limited %t; want %v", left, limited, want)
	}
}

func TestNoRedirectIsFollowed(t *testing.T) {
	for _, tc := range readOptionsTable(t).Redirects {
		t.Run(tc.Name, func(t *testing.T) {
			var asked, followed atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { followed.Add(1) }))
			t.Cleanup(target.Close)
			origin := map[string]string{
				"path": "",
				"port": target.URL,
				"host": strings.Replace(target.URL, "127.0.0.1", "localhost", 1),
			}[tc.To]
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				w.Header().Set("Location", origin+"/elsewhere")
				w.WriteHeader(tc.Status)
			}))
			t.Cleanup(api.Close)

			err := tableCall{Send: tc.Send}.run(newTestClient(t, "key", WithBaseURL(api.URL)))

			detail := strings.ReplaceAll(tc.Detail, "{target}", origin)
			(&tableFailure{Status: tc.Status, Detail: &detail}).check(t, err)
			if asked.Load() != 1 || followed.Load() != 0 {
				t.Errorf("the API was asked %d times and the target %d times, want 1 and 0", asked.Load(), followed.Load())
			}
		})
	}
}

func (want *tableFailure) check(t *testing.T, err error) {
	t.Helper()
	got := apiError(err)
	if want.Connection != nil {
		var netErr net.Error
		if err == nil || got != nil || (errors.As(err, &netErr) && netErr.Timeout()) != want.Connection.Timeout {
			t.Errorf("err = %v, want a lost connection, timeout %t", err, want.Connection.Timeout)
		}
		return
	}
	if got == nil {
		t.Fatalf("err = %v, want a CostnativeError", err)
	}
	if got.Status != want.Status {
		t.Errorf("Status = %d, want %d", got.Status, want.Status)
	}
	texts := []struct {
		name string
		got  string
		want *string
	}{{"Code", got.Code, want.Code}, {"Detail", got.Detail, want.Detail}, {"TraceID", got.TraceID, want.TraceID}, {"RequestID", got.RequestID, want.RequestID}, {"Error()", err.Error(), want.Message}}
	for _, text := range texts {
		if text.want != nil && text.got != *text.want {
			t.Errorf("%s = %q, want %q", text.name, text.got, *text.want)
		}
	}
	if want.IsRetryable != nil && got.IsRetryable != *want.IsRetryable {
		t.Errorf("IsRetryable = %t", got.IsRetryable)
	}
	if want.RetryAfterSeconds != nil && got.RetryAfter.Seconds() != *want.RetryAfterSeconds {
		t.Errorf("RetryAfter = %s, want %vs", got.RetryAfter, *want.RetryAfterSeconds)
	}
	if want.FieldErrors != nil && !slices.EqualFunc(got.FieldErrors, *want.FieldErrors, func(a, b FieldError) bool { return reflect.DeepEqual(a, b) }) {
		t.Errorf("FieldErrors = %v, want %v", got.FieldErrors, *want.FieldErrors)
	}
	if want.HasCode != nil && !HasCode(err, *want.HasCode) {
		t.Errorf("HasCode(%q) is false", *want.HasCode)
	}
	capability, _ := MissingCapability(err)
	if want.MissingCapability != nil && capability != *want.MissingCapability {
		t.Errorf("MissingCapability = %q, want %q", capability, *want.MissingCapability)
	}
	tests := map[string]func(error) bool{
		"notFound": IsNotFound, "conflict": IsConflict, "preconditionFailed": IsPreconditionFailed, "rateLimited": IsRateLimited,
		"missingCapability": IsMissingCapability, "planUpgradeRequired": IsPlanUpgradeRequired, "idempotencyKeyReused": IsIdempotencyKeyReused,
		"unauthorized": IsUnauthorized, "forbidden": IsForbidden, "agentWritesDisabled": IsAgentWritesDisabled,
	}
	if want.Is == nil {
		return
	}
	for _, name := range *want.Is {
		if tests[name] == nil {
			t.Errorf("this client has no test %s", name)
		}
	}
	for name, is := range tests {
		if is(err) != slices.Contains(*want.Is, name) {
			t.Errorf("%s is %t", name, is(err))
		}
	}
}

func TestAListWithoutAnEndFailsAsTheTableSays(t *testing.T) {
	for _, tc := range readOptionsTable(t).Lists {
		t.Run(tc.Name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			asked := 0
			c := newTestClient(t, "key", WithWorkspaceID("wsp_1"), WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				link := tc.Links[asked%len(tc.Links)]
				if asked++; asked > 10 {
					cancel()
				}
				body := json.RawMessage(fmt.Sprintf(`{"links":{"next":"https://api.test/v1/things%s"},"data":[{"id":"thg_1"}]}`, link))
				return tableReply{Status: http.StatusOK, JSON: body}.response(r)
			})}))
			var failed error
			for _, err := range c.allThings(ctx, "") {
				failed = err
			}
			if asked != tc.Requests || failed == nil || !strings.Contains(failed.Error(), tc.Detail) {
				t.Errorf("asked %d times, %v; want %d and %q", asked, failed, tc.Requests, tc.Detail)
			}
		})
	}
}
