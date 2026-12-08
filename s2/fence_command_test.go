package s2

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// spec: r1 A2, A2c
func TestFenceCommandWithLongTokenFailsOnEveryAppendPath(t *testing.T) {
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints})
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("sent a request")
		return nil, errors.New("sent a request")
	})
	client.httpClient = &http.Client{Transport: rt}
	client.streamingClient = &http.Client{Transport: rt}
	stream := client.Basin("my-basin").Stream("s")
	ctx := context.Background()
	longToken := strings.Repeat("a", MaxFencingTokenLength+1)
	var validation *ValidationError
	if _, err := NewFenceCommandRecord(longToken, nil); !errors.As(err, &validation) {
		t.Fatalf("NewFenceCommandRecord: got %v, want a ValidationError", err)
	}
	record := AppendRecord{
		Headers: []Header{{Name: nil, Value: []byte("fence")}},
		Body:    []byte(longToken),
	}
	input := &AppendInput{Records: []AppendRecord{record}}

	calls := map[string]func() error{
		"Append": func() error { _, err := stream.Append(ctx, input); return err },
		"AppendSession.Submit": func() error {
			session, err := stream.AppendSession(ctx, nil)
			if err != nil {
				return err
			}
			defer session.Close()
			_, err = session.Submit(ctx, input)
			return err
		},
		"Producer.Submit": func() error {
			producer, err := stream.Producer(ctx, nil)
			if err != nil {
				return err
			}
			defer producer.Close()
			_, err = producer.Submit(ctx, record)
			return err
		},
		"BatchAccumulator.Push": func() error {
			accumulator, err := NewBatchAccumulator(nil)
			if err != nil {
				return err
			}
			_, err = accumulator.Push(record)
			return err
		},
		"BatchIter": func() error {
			batches, err := BatchIter(slices.Values([]AppendRecord{record}), nil)
			if err != nil {
				return err
			}
			for _, err := range batches {
				if err != nil {
					return err
				}
			}
			return nil
		},
	}
	for name, call := range calls {
		var validation *ValidationError
		if err := call(); !errors.As(err, &validation) {
			t.Errorf("%s: got %v, want a ValidationError", name, err)
		}
	}
}
