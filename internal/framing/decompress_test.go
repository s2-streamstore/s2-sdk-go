package framing

import (
	"bytes"
	"errors"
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

func TestDecompressZstdRejectsEmptyAndOversizedWindow(t *testing.T) {
	// 0-byte zstd input has no frame header and must fail on both frame and
	// unary paths, while a valid frame encoding 0 bytes still decodes to empty.
	if out, err := (&S2SFrame{Compression: CompressionZstd, Body: nil}).DecompressedBody(); err == nil {
		t.Fatalf("frame DecompressedBody(empty zstd) = %d bytes, want error", len(out))
	}
	if out, err := DecompressBounded(nil, CompressionZstd, maxZstdWindowSize); err == nil {
		t.Fatalf("DecompressBounded(empty zstd) = %d bytes, want error", len(out))
	}

	emptyFrame, err := Compress(nil, CompressionZstd)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := (&S2SFrame{Compression: CompressionZstd, Body: emptyFrame}).DecompressedBody(); err != nil || len(out) != 0 {
		t.Fatalf("frame DecompressedBody(valid empty zstd) = %d bytes, %v, want 0 bytes, nil", len(out), err)
	}
	if out, err := DecompressBounded(emptyFrame, CompressionZstd, maxZstdWindowSize); err != nil || len(out) != 0 {
		t.Fatalf("DecompressBounded(valid empty zstd) = %d bytes, %v, want 0 bytes, nil", len(out), err)
	}

	// Zstd window sizes above the 8 MiB ceiling must fail on both frame and
	// unary paths, while an 8 MiB window succeeds.
	payload := []byte("bounded zstd window check")
	within := encodeStreamingZstd(t, payload, maxZstdWindowSize)
	if out, err := DecompressBounded(within, CompressionZstd, 1024); err != nil || !bytes.Equal(out, payload) {
		t.Fatalf("8 MiB window unary decode = %q, %v, want %q", out, err, payload)
	}
	oversizedWindow := encodeStreamingZstd(t, payload, maxZstdWindowSize*2)
	if out, err := (&S2SFrame{Compression: CompressionZstd, Body: oversizedWindow}).DecompressedBody(); err == nil {
		t.Fatalf("16 MiB window frame decode = %d bytes, want error", len(out))
	}
	if out, err := DecompressBounded(oversizedWindow, CompressionZstd, 1024); err == nil {
		t.Fatalf("16 MiB window unary decode = %d bytes, want error", len(out))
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
