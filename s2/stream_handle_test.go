package s2

import (
	"context"
	"errors"
	"testing"
)

// spec: r1 C2, C4
func TestStreamWithOptionsRejectsInvalidOptions(t *testing.T) {
	basin := newTestClient(t, &ClientOptions{Endpoints: testEndpoints}).Basin("my-basin")
	for _, tc := range []struct {
		name   string
		stream StreamName
		opts   *StreamOptions
	}{
		{"empty name", "", nil},
		{"zero encryption key", "s", &StreamOptions{EncryptionKey: &EncryptionKey{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := basin.StreamWithOptions(tc.stream, tc.opts)
			var validation *ValidationError
			if !errors.As(err, &validation) || stream != nil {
				t.Fatalf("got stream=%v err=%v, want a ValidationError", stream, err)
			}
		})
	}
}

func TestStreamWithEmptyNameFailsEveryCall(t *testing.T) {
	stream := newTestClient(t, &ClientOptions{Endpoints: testEndpoints}).Basin("my-basin").Stream("")
	ctx := context.Background()
	input := &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}}
	calls := map[string]func() error{
		"Append": func() error { _, err := stream.Append(ctx, input); return err },
		"Read":   func() error { _, err := stream.Read(ctx, nil); return err },
		"CheckTail": func() error {
			_, err := stream.CheckTail(ctx)
			return err
		},
		"ReadSession":   func() error { _, err := stream.ReadSession(ctx, nil); return err },
		"AppendSession": func() error { _, err := stream.AppendSession(ctx, nil); return err },
		"Producer":      func() error { _, err := stream.Producer(ctx, nil); return err },
	}
	for name, call := range calls {
		var validation *ValidationError
		if err := call(); !errors.As(err, &validation) {
			t.Errorf("%s: got %v, want a ValidationError", name, err)
		}
	}
}
