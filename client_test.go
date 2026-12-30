package costnative

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestResolveWorkspacePrefersTheExplicitID(t *testing.T) {
	cases := []struct {
		name     string
		client   *Client
		explicit string
		want     string
	}{
		{"explicit over default", newTestClient(t, "key", WithWorkspaceID("ws_default")), "ws_explicit", "ws_explicit"},
		{"default when empty", newTestClient(t, "key", WithWorkspaceID("ws_default")), "", "ws_default"},
		{"explicit without default", newTestClient(t, "key"), "ws_explicit", "ws_explicit"},
		{"neither", newTestClient(t, "key"), "", ""},
		{"scoped clone's default", newTestClient(t, "key", WithWorkspaceID("ws_a")).WithWorkspaceID("ws_b"), "", "ws_b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.client.ResolveWorkspace(tc.explicit); got != tc.want {
				t.Errorf("ResolveWorkspace(%q) = %q, want %q", tc.explicit, got, tc.want)
			}
		})
	}
}

// agentServer answers a DELETE with 204 and any other request with an object holding an id, and
// records each request's method, path and AgentHeader.
func agentServer(t *testing.T) (string, func() []agentRequest) {
	t.Helper()
	var mu sync.Mutex
	var got []agentRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, agentRequest{r.Method, r.URL.Path, r.Header.Get(AgentHeader), r.Header.Values(AgentHeader) != nil})
		mu.Unlock()
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"obj_1"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []agentRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]agentRequest(nil), got...)
	}
}

type agentRequest struct {
	method, path, agent string
	marked              bool
}

// agentCalls sends a read, a list, a create, an update, an action and a delete, each built a different way.
func agentCalls(t *testing.T, c *Client) {
	t.Helper()
	ctx := context.Background()
	_, read := c.getThing(ctx, "thg_1")
	_, list := c.listThings(ctx, "")
	_, create := c.createThing(ctx, "n")
	_, update := c.updateThing(ctx, "thg_1", "n")
	_, trigger := c.triggerThing(ctx, "thg_1")
	for _, err := range []error{read, list, create, update, trigger, c.deleteThing(ctx, "thg_1")} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgentMarksEveryRequestOfItsCopyAndNoneOfTheParents(t *testing.T) {
	url, requests := agentServer(t)
	parent := newTestClient(t, "key", WithBaseURL(url), WithWorkspaceID("ws_default"), WithUserAgent("costnative-mcp/1.4.0"))
	agent := parent.WithAgent("assistant/3.0")

	agentCalls(t, agent)
	marked := requests()
	if len(marked) != 6 {
		t.Fatalf("%d requests, want 6", len(marked))
	}
	for _, r := range marked {
		if r.agent != "assistant/3.0" {
			t.Errorf("%s %s carries %s %q, want assistant/3.0", r.method, r.path, AgentHeader, r.agent)
		}
	}

	agentCalls(t, parent)
	for _, r := range requests()[len(marked):] {
		if r.marked {
			t.Errorf("the parent's %s %s carries %s %q", r.method, r.path, AgentHeader, r.agent)
		}
	}
	if got := agent.ResolveWorkspace(""); got != "ws_default" {
		t.Errorf("the agent copy's workspace = %q, want the parent's ws_default", got)
	}
}

func TestAgentKeepsItsMarkerThroughAWorkspaceCopyAndAWorkspaceCopyKeepsItsWorkspace(t *testing.T) {
	url, requests := agentServer(t)
	base := newTestClient(t, "key", WithBaseURL(url), WithUserAgent("costnative/2.0.1"))

	if _, err := base.WithAgent("assistant/3.0").WithWorkspaceID("ws_a").listThings(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := base.WithWorkspaceID("ws_b").WithAgent("assistant/3.0").listThings(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	for _, r := range requests() {
		if r.agent != "assistant/3.0" {
			t.Errorf("%s %s carries %q", r.method, r.path, r.agent)
		}
	}
}
