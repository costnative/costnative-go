package costnative

import (
	"context"
	"encoding/json"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

// The hand-written half is tested on operations of its own, one for each way a request is built, so
// that a renamed operation of the document never touches these tests.
var (
	getThing     = operation{name: "GetThing", method: http.MethodGet, path: "/v1/things/{thingId}"}
	listThings   = operation{name: "ListThings", method: http.MethodGet, path: "/v1/things", defaultWorkspace: true, needsWorkspace: true, largestPage: 100}
	createThing  = operation{name: "CreateThing", method: http.MethodPost, path: "/v1/things", idempotencyKey: true}
	updateThing  = operation{name: "UpdateThing", method: http.MethodPatch, path: "/v1/things/{thingId}", ifMatch: true}
	deleteThing  = operation{name: "DeleteThing", method: http.MethodDelete, path: "/v1/things/{thingId}", ifMatch: true}
	triggerThing = operation{name: "TriggerThing", method: http.MethodPost, path: "/v1/things/{thingId}/sync"}
	removePart   = operation{name: "RemovePart", method: http.MethodDelete, path: "/v1/things/{thingId}/parts/{partId}"}
)

type thing struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	ETag string `json:"-"`
}

func (t *thing) setETag(etag string) { t.ETag = etag }

func (c *Client) getThing(ctx context.Context, id string, opts ...RequestOption) (*thing, error) {
	return send[thing](ctx, c, getThing, call{ids: []string{id}}, opts)
}

func (c *Client) listThings(ctx context.Context, workspaceID string, opts ...RequestOption) (*Page[thing], error) {
	return send[Page[thing]](ctx, c, listThings, call{query: thingsQuery(workspaceID)}, opts)
}

func (c *Client) allThings(ctx context.Context, workspaceID string, opts ...RequestOption) iter.Seq2[thing, error] {
	return walk[thing](ctx, c, listThings, call{query: thingsQuery(workspaceID)}, opts)
}

func thingsQuery(workspaceID string) url.Values {
	q := url.Values{}
	setText(q, "workspaceId", workspaceID)
	return q
}

func (c *Client) createThing(ctx context.Context, name string, opts ...RequestOption) (*thing, error) {
	return send[thing](ctx, c, createThing, call{body: map[string]any{"name": name}}, opts)
}

func (c *Client) updateThing(ctx context.Context, id, name string, opts ...RequestOption) (*thing, error) {
	return send[thing](ctx, c, updateThing, call{ids: []string{id}, body: map[string]any{"name": name}}, opts)
}

func (c *Client) deleteThing(ctx context.Context, id string, opts ...RequestOption) error {
	return exec(ctx, c, deleteThing, call{ids: []string{id}}, opts)
}

func (c *Client) triggerThing(ctx context.Context, id string, opts ...RequestOption) (*thing, error) {
	return send[thing](ctx, c, triggerThing, call{ids: []string{id}}, opts)
}

func newTestClient(t *testing.T, token string, opts ...Option) *Client {
	t.Helper()
	c, err := New(token, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func statusOf(err error) int {
	if apiErr := apiError(err); apiErr != nil {
		return apiErr.Status
	}
	return 0
}

func isServerError(err error) bool { return statusOf(err) >= 500 }

func isRetryable(err error) bool {
	apiErr := apiError(err)
	return apiErr != nil && apiErr.IsRetryable
}

// exchange is one request a test server received and the answer it gave.
type exchange struct {
	Method, Path string
	Query        map[string][]string
	Header       http.Header
	Body         map[string]any
}

type stub struct {
	Status int
	Body   string
}

// testClient serves each request with the next stub in order and records what it received.
func testClient(t *testing.T, stubs ...stub) (*Client, *[]exchange) {
	t.Helper()
	var mu sync.Mutex
	var got []exchange
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		ex := exchange{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Header: r.Header.Clone()}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &ex.Body); err != nil {
				t.Errorf("request body is not a JSON object: %s", raw)
			}
		}
		mu.Lock()
		n := len(got)
		got = append(got, ex)
		mu.Unlock()
		if n >= len(stubs) {
			t.Errorf("unexpected request %d: %s %s", n+1, r.Method, r.URL)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s := stubs[n]
		if s.Status >= 400 {
			w.Header().Set("Content-Type", "application/problem+json")
		} else if s.Body != "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(s.Status)
		_, _ = io.WriteString(w, s.Body)
	}))
	t.Cleanup(srv.Close)
	return newTestClient(t, "key", WithBaseURL(srv.URL), WithWorkspaceID("ws_default")), &got
}

func wantRequest(t *testing.T, got exchange, method, path string) {
	t.Helper()
	if got.Method != method || got.Path != path {
		t.Fatalf("request %s %s, want %s %s", got.Method, got.Path, method, path)
	}
}

func wantQuery(t *testing.T, got exchange, key, value string) {
	t.Helper()
	if v := got.Query[key]; len(v) != 1 || v[0] != value {
		t.Errorf("query %s = %v, want %q", key, v, value)
	}
}
