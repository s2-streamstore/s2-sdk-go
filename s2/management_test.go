package s2

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"testing"
)

// spec: r1 M3
func TestReconfigureSendsOnlyChangedFields(t *testing.T) {
	var body string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPatch {
			t.Errorf("method %s, want PATCH", req.Method)
		}
		data, _ := io.ReadAll(req.Body)
		body = string(data)
		return jsonResponse(http.StatusOK, "", `{"retention_policy":{"age":100},"storage_class":"standard","create_stream_on_read":true}`), nil
	})
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints, HTTPClient: &http.Client{Transport: rt}})
	ctx := context.Background()

	streamConfig, err := client.Basin("my-basin").Streams.Reconfigure(ctx, ReconfigureStreamArgs{
		Stream: "s",
		Config: StreamReconfiguration{
			RetentionPolicy:   &RetentionPolicy{Age: new(uint64(100))},
			ClearStorageClass: true,
			Timestamping:      &TimestampingReconfiguration{ClearMode: true, Uncapped: new(true)},
		},
	})
	if err != nil {
		t.Fatalf("reconfigure stream: %v", err)
	}
	assertJSONEqual(t, body, `{"retention_policy":{"age":100},"storage_class":null,"timestamping":{"mode":null,"uncapped":true}}`)
	if streamConfig.RetentionPolicy == nil || streamConfig.RetentionPolicy.Age == nil || *streamConfig.RetentionPolicy.Age != 100 ||
		streamConfig.StorageClass == nil || *streamConfig.StorageClass != "standard" {
		t.Fatalf("got stream config %+v, want the server's", streamConfig)
	}

	basinConfig, err := client.Basins.Reconfigure(ctx, ReconfigureBasinArgs{
		Basin: "my-basin",
		Config: BasinReconfiguration{
			CreateStreamOnRead:        new(true),
			ClearCreateStreamOnAppend: true,
			ClearDefaultStreamConfig:  true,
		},
	})
	if err != nil {
		t.Fatalf("reconfigure basin: %v", err)
	}
	assertJSONEqual(t, body, `{"create_stream_on_read":true,"create_stream_on_append":null,"default_stream_config":null}`)
	if basinConfig.CreateStreamOnRead == nil || !*basinConfig.CreateStreamOnRead {
		t.Fatalf("got basin config %+v, want the server's", basinConfig)
	}

	if _, err := client.Basins.Reconfigure(ctx, ReconfigureBasinArgs{
		Basin: "my-basin",
		Config: BasinReconfiguration{
			CreateStreamOnAppend:      new(true),
			ClearCreateStreamOnAppend: true,
			CreateStreamOnRead:        new(true),
			ClearCreateStreamOnRead:   true,
		},
	}); err != nil {
		t.Fatalf("reconfigure basin: %v", err)
	}
	assertJSONEqual(t, body, `{"create_stream_on_append":null,"create_stream_on_read":null}`)
}

func assertJSONEqual(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("decode %s: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("decode %s: %v", want, err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("sent %s, want %s", got, want)
	}
}

// Listing a page returns it as the server sent it: List neither drops items
// being deleted nor checks that the page advances, as ListAll does.
//
// spec: r1 M6
func TestListReturnsOnePageAsSent(t *testing.T) {
	var queries []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		queries = append(queries, req.URL.RawQuery)
		const items = `[{"name":"a","created_at":"2026-01-01T00:00:00Z"},
			{"name":"b","created_at":"2026-01-01T00:00:00Z","deleted_at":"2026-01-02T00:00:00Z"}]`
		return jsonResponse(http.StatusOK, "", `{"has_more":true,"basins":`+items+`,"streams":`+items+`}`), nil
	})
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints, HTTPClient: &http.Client{Transport: rt}})
	ctx := context.Background()

	basins, err := client.Basins.List(ctx, &ListBasinsArgs{Prefix: "p", StartAfter: "m", Limit: new(2)})
	if err != nil {
		t.Fatalf("list basins: %v", err)
	}
	if len(basins.Basins) != 2 || basins.Basins[0].Name != "a" || basins.Basins[1].Name != "b" || basins.Basins[1].DeletedAt == nil || !basins.HasMore {
		t.Fatalf("got basins %+v, want the page as sent", basins)
	}
	streams, err := client.Basin("my-basin").Streams.List(ctx, &ListStreamsArgs{Prefix: "p", StartAfter: "m", Limit: new(2)})
	if err != nil {
		t.Fatalf("list streams: %v", err)
	}
	if len(streams.Streams) != 2 || streams.Streams[0].Name != "a" || streams.Streams[1].Name != "b" || streams.Streams[1].DeletedAt == nil || !streams.HasMore {
		t.Fatalf("got streams %+v, want the page as sent", streams)
	}
	if want := []string{"limit=2&prefix=p&start_after=m", "limit=2&prefix=p&start_after=m"}; !reflect.DeepEqual(queries, want) {
		t.Fatalf("sent queries %q, want %q", queries, want)
	}
}
