//go:build specvectors

package s2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"testing"

	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

type frameVector struct {
	vectorCase
	Bytes []struct {
		Hex   string `json:"hex"`
		Zeros int    `json:"zeros"`
	} `json:"bytes"`
	Expect struct {
		Messages []struct {
			PayloadHex       *string `json:"payload_hex"`
			PayloadLen       *int    `json:"payload_len"`
			PayloadSHA256    *string `json:"payload_sha256"`
			ReconnectAdvised bool    `json:"reconnect_advised"`
		} `json:"messages"`
		End struct {
			Type    string  `json:"type"`
			Status  int     `json:"status"`
			Code    *string `json:"code"`
			Message *string `json:"message"`
		} `json:"end"`
	} `json:"expect"`
}

type frameMessage struct {
	payload          []byte
	reconnectAdvised bool
}

// spec: r1 C6, E2, F1, T9
func TestSpecVectorsS2SFrames(t *testing.T) {
	runVectors(t, "s2s-frames.json", func(t *testing.T, c frameVector) {
		var wire []byte
		for _, piece := range c.Bytes {
			wire = append(wire, mustHex(t, piece.Hex)...)
			wire = append(wire, make([]byte, piece.Zeros)...)
		}

		// The payloads are opaque, so the frame decoder reads the regular
		// messages, and a read session then reads the remaining bytes to
		// classify how the stream ends.
		messages, rest := decodeFrames(wire)
		if len(messages) != len(c.Expect.Messages) {
			t.Errorf("got %d messages, want %d", len(messages), len(c.Expect.Messages))
		}
		for i := range min(len(messages), len(c.Expect.Messages)) {
			got, want := messages[i], c.Expect.Messages[i]
			if got.reconnectAdvised != want.ReconnectAdvised {
				t.Errorf("message %d: reconnect_advised: got %t, want %t", i, got.reconnectAdvised, want.ReconnectAdvised)
			}
			if want.PayloadHex != nil && hex.EncodeToString(got.payload) != *want.PayloadHex {
				t.Errorf("message %d: payload: got %x, want %s", i, got.payload, *want.PayloadHex)
			}
			if want.PayloadLen != nil && len(got.payload) != *want.PayloadLen {
				t.Errorf("message %d: payload length: got %d, want %d", i, len(got.payload), *want.PayloadLen)
			}
			if want.PayloadSHA256 != nil {
				if sum := sha256.Sum256(got.payload); hex.EncodeToString(sum[:]) != *want.PayloadSHA256 {
					t.Errorf("message %d: payload sha256: got %x, want %s", i, sum, *want.PayloadSHA256)
				}
			}
		}

		client, rec := newRecordingClient(t)
		rec.respond = func() *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"s2s/proto"}},
				Body:       io.NopCloser(bytes.NewReader(rest)),
			}
		}
		session, err := client.Basin("my-basin").Stream("s").ReadSession(context.Background(), &ReadOptions{Count: new(uint64(1))})
		if err != nil {
			t.Fatalf("ReadSession: %v", err)
		}
		defer session.Close()
		if session.Next() {
			t.Fatalf("end: got record %d, want %s", session.Record().SeqNum, c.Expect.End.Type)
		}
		end := c.Expect.End
		if end.Type == outcomeClean {
			if err := session.Err(); err != nil {
				t.Errorf("end: got %s, want clean", errorKind(err))
			}
			return
		}
		if session.Err() == nil {
			t.Fatalf("end: got clean, want %s", end.Type)
		}
		checkServerError(t, session.Err(), end.Type, end.Status, end.Code, end.Message)
	})
}

// decodeFrames returns the regular messages at the start of wire, and the
// bytes from the first frame that isn't one: a terminal message, or a frame
// that is malformed, cut off or fails to decompress.
func decodeFrames(wire []byte) ([]frameMessage, []byte) {
	var messages []frameMessage
	parser := internalframing.NewS2SFrameParser()
	parser.Push(wire)
	offset := 0
	for {
		frame, err := parser.ParseFrame()
		if err != nil || frame == nil || frame.Terminal {
			return messages, wire[offset:]
		}
		payload, err := frame.DecompressedBody()
		if err != nil {
			return messages, wire[offset:]
		}
		messages = append(messages, frameMessage{payload: payload, reconnectAdvised: frame.ReconnectAdvised})
		length := int(wire[offset])<<16 | int(wire[offset+1])<<8 | int(wire[offset+2])
		offset += 3 + length
	}
}
