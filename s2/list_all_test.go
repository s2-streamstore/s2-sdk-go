package s2

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// basinPages serves a basin list page for each start_after and records the
// start_after of each request.
func basinPages(t *testing.T, pages map[string]string) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var startAfters []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		startAfter := req.URL.Query().Get("start_after")
		mu.Lock()
		startAfters = append(startAfters, startAfter)
		mu.Unlock()
		page, ok := pages[startAfter]
		if !ok {
			t.Errorf("unexpected request with start_after %q", startAfter)
			page = `{"basins":[],"has_more":false}`
		}
		return jsonResponse(http.StatusOK, "", page), nil
	})
	client := newTestClient(t, &ClientOptions{
		Endpoints:  testEndpoints,
		HTTPClient: &http.Client{Transport: rt, Timeout: time.Second},
	})
	return client, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), startAfters...)
	}
}

// spec: r1 M7, M8
func TestListAllPagesLazilyPastFilteredItems(t *testing.T) {
	client, startAfters := basinPages(t, map[string]string{
		"": `{"has_more":true,"basins":[
			{"name":"basin-aaa","created_at":"2026-01-01T00:00:00Z"},
			{"name":"basin-bbb","created_at":"2026-01-01T00:00:00Z","deleted_at":"2026-01-02T00:00:00Z"}]}`,
		"basin-bbb": `{"has_more":false,"basins":[]}`,
	})

	basins := client.Basins.ListAll(context.Background(), nil)
	if got := startAfters(); len(got) != 0 {
		t.Fatalf("ListAll fetched %d pages before the range began", len(got))
	}
	names := make([]BasinName, 0, 1)
	for basin, err := range basins {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, basin.Name)
	}
	if len(names) != 1 || names[0] != "basin-aaa" {
		t.Fatalf("got %v, want only basin-aaa, without the basin being deleted", names)
	}
	if got := startAfters(); len(got) != 2 || got[1] != "basin-bbb" {
		t.Fatalf("pages started after %q, want the second after the deleted basin-bbb", got)
	}
}

// A page list-all can't continue from fails before any of its basins: one
// that repeats, or one with more to come whose last key is empty or not a
// valid name, since the next page would start after it.
//
// spec: r1 M7
func TestListAllFailsOnPageThatDoesNotAdvance(t *testing.T) {
	for _, tc := range []struct {
		name       string
		startAfter string
		page       string
	}{
		{"repeated page", "basin-mmm", `{"has_more":true,"basins":[{"name":"basin-mmm","created_at":"2026-01-01T00:00:00Z"}]}`},
		{"empty last key", "", `{"has_more":true,"basins":[{"name":"","created_at":"2026-01-01T00:00:00Z"}]}`},
		{"invalid last key", "", `{"has_more":true,"basins":[{"name":"NOT_A_BASIN","created_at":"2026-01-01T00:00:00Z"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := basinPages(t, map[string]string{tc.startAfter: tc.page})
			var yielded int
			var gotErr error
			for _, err := range client.Basins.ListAll(context.Background(), &ListAllBasinsArgs{StartAfter: tc.startAfter}) {
				if err != nil {
					gotErr = err
					break
				}
				// Without the check, the same page can repeat forever.
				if yielded++; yielded > 1 {
					break
				}
			}
			var protocolErr *ProtocolError
			if yielded != 0 || !errors.As(gotErr, &protocolErr) {
				t.Fatalf("got %d basins and %v, want a ProtocolError before any basin", yielded, gotErr)
			}
			if !strings.HasPrefix(gotErr.Error(), "list_all_basins") {
				t.Fatalf("got %q, want it to name list_all_basins", gotErr)
			}
		})
	}
}

// spec: r1 M6, M7
func TestListFailsOnEmptyPageWithHasMore(t *testing.T) {
	client, _ := basinPages(t, map[string]string{
		"":          `{"has_more":true,"basins":[{"name":"basin-aaa","created_at":"2026-01-01T00:00:00Z"}]}`,
		"basin-aaa": `{"has_more":true,"basins":[]}`,
	})
	var protocolErr *ProtocolError
	_, err := client.Basins.List(context.Background(), &ListBasinsArgs{StartAfter: "basin-aaa"})
	if !errors.As(err, &protocolErr) {
		t.Fatalf("List got %v, want a ProtocolError", err)
	}
	names := make([]BasinName, 0, 1)
	var gotErr error
	for basin, err := range client.Basins.ListAll(context.Background(), nil) {
		if err != nil {
			gotErr = err
			break
		}
		names = append(names, basin.Name)
	}
	if len(names) != 1 || !errors.As(gotErr, &protocolErr) {
		t.Fatalf("ListAll got %v then %v, want basin-aaa then a ProtocolError", names, gotErr)
	}
}
