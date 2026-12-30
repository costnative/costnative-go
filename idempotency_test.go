package costnative

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// A create whose answer is lost to a 5xx is resent under the same key, which the API answers with
// the first response instead of creating again.
func TestCreateRetriesUnderTheSameIdempotencyKey(t *testing.T) {
	var posts atomic.Int32
	var mu sync.Mutex
	var keys []string
	c := retryingClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"id":"thg_1","name":"Platform"}`)
			return
		}
		mu.Lock()
		keys = append(keys, r.Header.Get(idempotencyKeyHeader))
		mu.Unlock()
		if posts.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"thg_1","name":"Platform"}`)
	})

	folder, err := c.createThing(context.Background(), "Platform")
	if err != nil || folder.ID != "thg_1" {
		t.Fatalf("folder %+v, err %v", folder, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 3 || keys[0] == "" || keys[1] != keys[0] || keys[2] != keys[0] {
		t.Fatalf("sent keys %q, want one key on all three attempts", keys)
	}
}

func TestIsIdempotencyKeyReused(t *testing.T) {
	c := retryingClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"status":422,"code":"idempotency_key_reused","detail":"used with another request"}`)
	})

	_, err := c.createThing(context.Background(), "Platform")
	if !IsIdempotencyKeyReused(err) {
		t.Fatalf("err = %v, want idempotency_key_reused", err)
	}
	if IsIdempotencyKeyReused(nil) {
		t.Fatal("a nil error is not a reused key")
	}
}

func TestEachCreateMakesAKeyOfItsOwnUnlessItIsGivenOne(t *testing.T) {
	c, got := testClient(t, stub{201, `{}`}, stub{201, `{}`}, stub{201, `{}`}, stub{201, `{}`}, stub{200, `{}`})
	ctx := context.Background()
	for _, opts := range [][]RequestOption{nil, nil, {IdempotencyKey("nightly-2026-12-25")}, {IdempotencyKey("")}} {
		if _, err := c.createThing(ctx, "n", opts...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.triggerThing(ctx, "thg_1"); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, r := range *got {
		keys = append(keys, r.Header.Get(idempotencyKeyHeader))
	}
	if len(keys[0]) != 32 || len(keys[1]) != 32 || keys[0] == keys[1] || len(keys[3]) != 32 {
		t.Errorf("made keys %q, want a new 32-character one each", keys)
	}
	if keys[2] != "nightly-2026-12-25" {
		t.Errorf("sent key %q, want the caller's", keys[2])
	}
	if keys[4] != "" {
		t.Errorf("an operation without a key sent %q", keys[4])
	}
}

// A trigger that ignored the key in silence would run twice for a caller who thinks it cannot.
func TestIdempotencyKeyIsRefusedWhereTheAPITakesNone(t *testing.T) {
	c, got := testClient(t)
	_, err := c.triggerThing(context.Background(), "thg_1", IdempotencyKey("k"))
	if err == nil || !strings.Contains(err.Error(), "TriggerThing takes no IdempotencyKey") || len(*got) != 0 {
		t.Fatalf("err = %v after %d requests", err, len(*got))
	}
}

func TestResponseIntoTellsAReplayFromACreate(t *testing.T) {
	for replayed, header := range map[bool]http.Header{false: {}, true: {"Idempotent-Replayed": {"true"}}} {
		c := newTestClient(t, "key", WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusCreated, Header: header, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
		})}))
		var info ResponseInfo
		if _, err := c.createThing(context.Background(), "n", ResponseInto(&info)); err != nil {
			t.Fatal(err)
		}
		if info.IsReplayed != replayed || info.Status != http.StatusCreated {
			t.Errorf("info = %+v, want IsReplayed %v and 201", info, replayed)
		}
	}
}
