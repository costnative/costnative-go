package costnative

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// etagServer answers every request with the ETag "9", a delete without a body, and records the
// If-Match each request carried.
func etagServer(t *testing.T) (*Client, *[]string) {
	t.Helper()
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("If-Match"))
		w.Header().Set("ETag", `"9"`)
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"thg_1"}`)
	}))
	t.Cleanup(srv.Close)
	return newTestClient(t, "key", WithBaseURL(srv.URL)), &sent
}

// The contract test holds every generated resource to this: a read hands back the version a later
// write is conditional on.
func TestAReadKeepsTheETagItsResponseCarried(t *testing.T) {
	c, _ := etagServer(t)
	got, err := c.getThing(context.Background(), "thg_1")
	if err != nil || got.ETag != `"9"` {
		t.Fatalf("ETag %q, err %v; want \"9\"", got.ETag, err)
	}
}

// An action or a delete answers no object to keep the version on.
func TestResponseIntoCarriesTheETagOfAnAnswerWithoutABody(t *testing.T) {
	c, _ := etagServer(t)
	var info ResponseInfo
	if err := c.deleteThing(context.Background(), "thg_1", ResponseInto(&info)); err != nil {
		t.Fatal(err)
	}
	if info.ETag != `"9"` || info.Status != http.StatusNoContent {
		t.Fatalf("info = %+v, want the ETag and 204", info)
	}
}

func TestIfMatchIsSentAsGiven(t *testing.T) {
	c, sent := etagServer(t)
	ctx := context.Background()
	for _, opts := range [][]RequestOption{nil, {IfMatch(`"7"`)}} {
		if _, err := c.updateThing(ctx, "thg_1", "n", opts...); err != nil {
			t.Fatal(err)
		}
		if err := c.deleteThing(ctx, "thg_1", opts...); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(*sent, ","); got != `,,"7","7"` {
		t.Errorf("If-Match sent %s", got)
	}
}

// An object read from a list has no ETag: its caller asked for the check and must not lose it unseen.
func TestAnEmptyIfMatchIsRefused(t *testing.T) {
	c, sent := etagServer(t)
	err := c.deleteThing(context.Background(), "thg_1", IfMatch(""))
	if err == nil || !strings.Contains(err.Error(), "the IfMatch of DeleteThing is empty") || len(*sent) != 0 {
		t.Fatalf("err = %v after %d requests", err, len(*sent))
	}
}

// A write that ignored the condition in silence would overwrite what someone else just changed.
func TestIfMatchIsRefusedWhereTheAPITakesNone(t *testing.T) {
	c, sent := etagServer(t)
	_, err := c.triggerThing(context.Background(), "thg_1", IfMatch(`"7"`))
	if err == nil || !strings.Contains(err.Error(), "TriggerThing takes no IfMatch") || len(*sent) != 0 {
		t.Fatalf("err = %v after %d requests", err, len(*sent))
	}
}

func TestIfMatchThatNoLongerHoldsIsPreconditionFailed(t *testing.T) {
	c, got := testClient(t, stub{412, `{"status":412,"code":"precondition_failed","detail":"changed since"}`})
	_, err := c.updateThing(context.Background(), "thg_1", "n", IfMatch(`"7"`))
	if !IsPreconditionFailed(err) || IsConflict(err) || len(*got) != 1 {
		t.Fatalf("err = %v after %d requests, want one 412", err, len(*got))
	}
}
