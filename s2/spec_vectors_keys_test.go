//go:build specvectors

package s2

import (
	"context"
	"testing"
)

type keyVector struct {
	vectorCase
	Text     *string `json:"text"`
	BytesHex *string `json:"bytes_hex"`
	Expect   struct {
		Header string `json:"header"`
		Error  string `json:"error"`
	} `json:"expect"`
}

// spec: r1 C4
func TestSpecVectorsKeys(t *testing.T) {
	runVectors(t, "keys.json", func(t *testing.T, c keyVector) {
		var key EncryptionKey
		var err error
		if c.Text != nil {
			key, err = NewEncryptionKey(*c.Text)
		} else {
			key, err = NewEncryptionKeyFromBytes(mustHex(t, *c.BytesHex))
		}
		if c.Expect.Error != "" {
			expectOutcome(t, "new key", openOutcome(err), c.Expect.Error)
			return
		}
		if err != nil {
			t.Fatalf("new key: %v", err)
		}

		client, rec := newRecordingClient(t)
		stream, err := client.Basin("my-basin").StreamWithOptions("s", &StreamOptions{EncryptionKey: &key})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		_, _ = stream.Append(context.Background(), &AppendInput{Records: []AppendRecord{{Body: []byte("x")}}})
		reqs := rec.take()
		if len(reqs) != 1 {
			t.Fatalf("append sent %d requests, want 1", len(reqs))
		}
		if got := reqs[0].Header.Get(s2EncryptionKeyHeader); got != c.Expect.Header {
			t.Errorf("%s header: got %q, want %q", s2EncryptionKeyHeader, got, c.Expect.Header)
		}
	})
}
