package framing

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestDecompressedBodyAllowsStreamingZstdWindow(t *testing.T) {
	// Streaming zstd encoders default to an 8 MiB window (> MaxDecompressedSize)
	// even for small payloads. Decoding must still accept them while capping
	// decompressed output at MaxDecompressedSize.
	for _, size := range []int{64, MaxDecompressedSize, MaxDecompressedSize + 1} {
		var buf bytes.Buffer
		enc, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := enc.Write(make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}

		body, err := (&S2SFrame{Compression: CompressionZstd, Body: buf.Bytes()}).DecompressedBody()
		if size <= MaxDecompressedSize {
			if err != nil || len(body) != size {
				t.Fatalf("streaming zstd size %d: got %d bytes, err %v", size, len(body), err)
			}
			continue
		}
		if !errors.Is(err, ErrDecompressedTooLarge) {
			t.Fatalf("streaming zstd size %d: expected ErrDecompressedTooLarge, got %d bytes, err %v", size, len(body), err)
		}
	}
}

func encodeStreamingZstd(t *testing.T, payload []byte, windowSize int) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithWindowSize(windowSize))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(payload); err != nil {
		t.Fatal(err)
	}
	// Flush before Close so the frame header declares windowSize instead of
	// collapsing to a single-segment frame with a tiny window.
	if err := enc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// spec: r1 C6
func TestDecompressZstdRejectsEmptyAndOversizedWindow(t *testing.T) {
	// 0-byte zstd input has no frame header and must fail with unexpected EOF
	// on both frame and unary paths, while a valid empty frame still decodes.
	if out, err := (&S2SFrame{Compression: CompressionZstd, Body: nil}).DecompressedBody(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("frame DecompressedBody(empty zstd) = %d bytes, %v, want io.ErrUnexpectedEOF", len(out), err)
	}
	if out, err := DecompressBounded(nil, CompressionZstd, maxZstdWindowSize); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("DecompressBounded(empty zstd) = %d bytes, %v, want io.ErrUnexpectedEOF", len(out), err)
	}

	emptyFrame, err := Compress(nil, CompressionZstd)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := (&S2SFrame{Compression: CompressionZstd, Body: emptyFrame}).DecompressedBody(); err != nil || len(out) != 0 {
		t.Fatalf("frame DecompressedBody(valid empty zstd) = %d bytes, %v, want 0 bytes, nil", len(out), err)
	}

	// Zstd window sizes above the 8 MiB ceiling must fail with
	// ErrWindowSizeExceeded on both frame and unary paths.
	payload := []byte("bounded zstd window check")
	oversizedWindow := encodeStreamingZstd(t, payload, maxZstdWindowSize*2)
	if out, err := (&S2SFrame{Compression: CompressionZstd, Body: oversizedWindow}).DecompressedBody(); !errors.Is(err, zstd.ErrWindowSizeExceeded) {
		t.Fatalf("16 MiB window frame decode = %d bytes, %v, want zstd.ErrWindowSizeExceeded", len(out), err)
	}
	if out, err := DecompressBounded(oversizedWindow, CompressionZstd, 1024); !errors.Is(err, zstd.ErrWindowSizeExceeded) {
		t.Fatalf("16 MiB window unary decode = %d bytes, %v, want zstd.ErrWindowSizeExceeded", len(out), err)
	}

	// DecompressBounded enforces exact maxBytes limits across every encoding.
	const limit = 128
	for _, comp := range []CompressionType{CompressionNone, CompressionGzip, CompressionZstd} {
		fitRaw := bytes.Repeat([]byte("a"), limit)
		fitEncoded, err := Compress(fitRaw, comp)
		if err != nil {
			t.Fatal(err)
		}
		if out, err := DecompressBounded(fitEncoded, comp, limit); err != nil || !bytes.Equal(out, fitRaw) {
			t.Fatalf("comp=%v at limit: got %d bytes, %v", comp, len(out), err)
		}

		overRaw := bytes.Repeat([]byte("a"), limit+1)
		overEncoded, err := Compress(overRaw, comp)
		if err != nil {
			t.Fatal(err)
		}
		if out, err := DecompressBounded(overEncoded, comp, limit); !errors.Is(err, ErrDecompressedTooLarge) {
			t.Fatalf("comp=%v over limit: got %d bytes, %v, want ErrDecompressedTooLarge", comp, len(out), err)
		}
	}
}
