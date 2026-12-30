package costnative

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestLinksNavigation(t *testing.T) {
	cases := []struct {
		links      Links
		next, prev bool
	}{
		{Links{Self: "/v1/x?page=1"}, false, false},
		{Links{Self: "/v1/x?page=1", Next: "/v1/x?page=2"}, true, false},
		{Links{Self: "/v1/x?page=2", Prev: "/v1/x?page=1", Next: "/v1/x?page=3"}, true, true},
		{Links{Self: "/v1/x?page=3", Prev: "/v1/x?page=2"}, false, true},
	}
	for _, tc := range cases {
		if tc.links.HasNextPage() != tc.next || tc.links.HasPrevPage() != tc.prev {
			t.Errorf("%+v: next %v prev %v", tc.links, tc.links.HasNextPage(), tc.links.HasPrevPage())
		}
	}
}

func thingsPage(next string, ids ...string) stub {
	data := make([]string, len(ids))
	for i, id := range ids {
		data[i] = fmt.Sprintf(`{"id":%q}`, id)
	}
	link := "null"
	if next != "" {
		link = fmt.Sprintf("%q", next)
	}
	return stub{200, fmt.Sprintf(`{"links":{"self":"s","next":%s},"data":[%s]}`, link, strings.Join(data, ","))}
}

func collect(t *testing.T, c *Client) ([]string, error) {
	t.Helper()
	var ids []string
	for item, err := range c.allThings(context.Background(), "ws_1") {
		if err != nil {
			return ids, err
		}
		ids = append(ids, item.ID)
	}
	return ids, nil
}

// The next link carries the state the first page was read from, and names a host the token must not
// go to: its query is kept, on the client's own base URL and the operation's own path.
func TestWalkFollowsTheNextLinksQueryOnItsOwnHost(t *testing.T) {
	c, got := testClient(t,
		thingsPage("https://elsewhere.test/gateway/v1/other?workspaceId=ws_1&page=2&limit=100&dataVersion=v7", "a", "b"),
		thingsPage("", "c"))
	ids, err := collect(t, c)
	if err != nil || !slices.Equal(ids, []string{"a", "b", "c"}) {
		t.Fatalf("got %q, %v", ids, err)
	}
	wantQuery(t, (*got)[0], "limit", "100")
	wantRequest(t, (*got)[1], http.MethodGet, "/v1/things")
	for key, value := range map[string]string{"workspaceId": "ws_1", "page": "2", "limit": "100", "dataVersion": "v7"} {
		wantQuery(t, (*got)[1], key, value)
	}
}

// Cost rows say which version of the data a page was read from, and their next link does not carry it.
func TestWalkHoldsEveryPageToTheFirstPagesDataVersion(t *testing.T) {
	versioned := func(next, version, id string) stub {
		page := thingsPage(next, id)
		page.Body = strings.Replace(page.Body, `{"links"`, fmt.Sprintf(`{"meta":{"dataVersion":%q},"links"`, version), 1)
		return page
	}
	self := "https://api.test/v1/things?workspaceId=ws_1&limit=100"
	c, got := testClient(t,
		versioned(self+"&page=2", "v7", "a"), versioned(self+"&page=3", "v7", "b"), versioned("", "v7", "c"))
	if ids, err := collect(t, c); err != nil || !slices.Equal(ids, []string{"a", "b", "c"}) {
		t.Fatalf("got %q, %v", ids, err)
	}
	if first := (*got)[0].Query["dataVersion"]; first != nil {
		t.Errorf("the first page asked for version %q, want none", first)
	}
	wantQuery(t, (*got)[1], "dataVersion", "v7")
	wantQuery(t, (*got)[2], "dataVersion", "v7")
}

func TestWalkAsksForThePageSizeItIsGiven(t *testing.T) {
	c, got := testClient(t, thingsPage(""), thingsPage(""))
	query := thingsQuery("ws_1")
	setCount(query, "limit", 7)
	items := walk[thing](context.Background(), c, listThings, call{query: query}, nil)
	// Ranging again starts over: an iterator keeps no place in the list.
	for range 2 {
		for _, err := range items {
			t.Fatal(err)
		}
	}
	for _, request := range *got {
		wantQuery(t, request, "limit", "7")
		if request.Query["page"] != nil {
			t.Errorf("asked for page %q, want the first", request.Query["page"])
		}
	}
}

func TestWalkReadsNoFurtherPageOnceTheCallerStops(t *testing.T) {
	c, got := testClient(t, thingsPage("https://api.test/v1/things?page=2", "a", "b"))
	for item, err := range c.allThings(context.Background(), "ws_1") {
		if err != nil {
			t.Fatal(err)
		}
		if item.ID == "b" {
			break
		}
	}
	if len(*got) != 1 {
		t.Fatalf("sent %d requests, want 1", len(*got))
	}
}

func TestWalkEnds(t *testing.T) {
	self := "https://api.test/v1/things?workspaceId=ws_1&limit=100"
	t.Run("on an empty page that links on", func(t *testing.T) {
		c, _ := testClient(t, thingsPage(self+"&page=2", "a"), thingsPage(self+"&page=3"))
		if ids, err := collect(t, c); err != nil || !slices.Equal(ids, []string{"a"}) {
			t.Fatalf("got %q, %v", ids, err)
		}
	})
	t.Run("with an error on a page that links to itself", func(t *testing.T) {
		c, _ := testClient(t, thingsPage(self, "a"))
		if ids, err := collect(t, c); !errors.Is(err, errRepeatedPage) || !slices.Equal(ids, []string{"a"}) {
			t.Fatalf("got %q, %v", ids, err)
		}
	})
	t.Run("with an error on pages that link in a circle", func(t *testing.T) {
		c, _ := testClient(t, thingsPage(self+"&page=2", "a"), thingsPage(self+"&page=3", "b"), thingsPage(self+"&page=2", "c"))
		if ids, err := collect(t, c); !errors.Is(err, errRepeatedPage) || !slices.Equal(ids, []string{"a", "b", "c"}) {
			t.Fatalf("got %q, %v", ids, err)
		}
	})
	t.Run("with the API's error on a later page", func(t *testing.T) {
		c, _ := testClient(t, thingsPage(self+"&page=2", "a"), stub{403, `{"status":403,"code":"forbidden"}`})
		if ids, err := collect(t, c); statusOf(err) != http.StatusForbidden || !slices.Equal(ids, []string{"a"}) {
			t.Fatalf("got %q, %v", ids, err)
		}
	})
	t.Run("with an error on a link that is no URL", func(t *testing.T) {
		c, _ := testClient(t, thingsPage("https://api.test/%zz", "a"))
		if ids, err := collect(t, c); err == nil || !slices.Equal(ids, []string{"a"}) {
			t.Fatalf("got %q, %v", ids, err)
		}
	})
}
