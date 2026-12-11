package framing

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/klauspost/compress/zstd"
)

// ErrDecompressedTooLarge reports a payload whose decompressed size exceeds
// the allowed limit.
var ErrDecompressedTooLarge = errors.New("decompressed size exceeds limit")

// Returns the frame payload after applying the compression
// described in the frame header.
func (f *S2SFrame) DecompressedBody() ([]byte, error) {
	switch f.Compression {
	case CompressionNone:
		return f.Body, nil
	case CompressionGzip:
		return gunzip(f.Body)
	case CompressionZstd:
		return unzstd(f.Body)
	default:
		return nil, fmt.Errorf("unknown compression type %d", f.Compression)
	}
}

func readBounded(r io.Reader, maxBytes int) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid max decompressed size: %d", maxBytes)
	}
	limit := int64(maxBytes)
	if limit < math.MaxInt64 {
		limit++
	}
	out, err := io.ReadAll(io.LimitReader(r, limit))
	if err != nil {
		return nil, err
	}
	if len(out) > maxBytes {
		return nil, fmt.Errorf("%w (%d bytes)", ErrDecompressedTooLarge, maxBytes)
	}
	return out, nil
}

func gunzip(data []byte) ([]byte, error) {
	return gunzipBounded(data, MaxDecompressedSize)
}

func gunzipBounded(data []byte, maxBytes int) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("gzip reader: %w", err)
	}
	defer reader.Close()

	out, err := readBounded(reader, maxBytes)
	if err != nil {
		if errors.Is(err, ErrDecompressedTooLarge) {
			return nil, err
		}
		return nil, fmt.Errorf("gzip decompress: %w", err)
	}
	return out, nil
}

// Shared decoder for DecodeAll, which is safe for concurrent use and spawns
// no goroutines (those are streaming-only). Concurrency 0 (GOMAXPROCS) sets
// the number of pooled decoder states, bounding concurrent DecodeAll calls.
var zstdDecoder = func() *zstd.Decoder {
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(0), zstd.WithDecoderMaxMemory(MaxDecompressedSize))
	if err != nil {
		panic(err)
	}
	return decoder
}()

// Maximum zstd window accepted when decoding (8 MiB, RFC 9659 windowLog=23).
const maxZstdWindowSize = 8 << 20

func unzstd(data []byte) ([]byte, error) {
	// Reject empty input explicitly: klauspost/compress treats 0 bytes as EOF
	// with empty output, but RFC 8878 requires at least one frame header.
	if len(data) == 0 {
		return nil, fmt.Errorf("zstd decompress: %w", io.ErrUnexpectedEOF)
	}
	out, err := zstdDecoder.DecodeAll(data, nil)
	if errors.Is(err, zstd.ErrWindowSizeExceeded) {
		return unzstdStreamBounded(data, MaxDecompressedSize)
	}
	if errors.Is(err, zstd.ErrDecoderSizeExceeded) {
		return nil, fmt.Errorf("%w (%d bytes)", ErrDecompressedTooLarge, MaxDecompressedSize)
	}
	if err != nil {
		return nil, fmt.Errorf("zstd decompress: %w", err)
	}
	return out, nil
}

// unzstdStreamBounded decodes a zstd stream while bounding both the decoder
// window (8 MiB) and the decompressed output size (maxBytes).
func unzstdStreamBounded(data []byte, maxBytes int) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("zstd decompress: %w", io.ErrUnexpectedEOF)
	}
	reader, err := zstd.NewReader(
		bytes.NewReader(data),
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxWindow(maxZstdWindowSize),
	)
	if err != nil {
		return nil, fmt.Errorf("zstd reader: %w", err)
	}
	defer reader.Close()

	out, err := readBounded(reader, maxBytes)
	if err != nil {
		if errors.Is(err, ErrDecompressedTooLarge) {
			return nil, err
		}
		return nil, fmt.Errorf("zstd decompress: %w", err)
	}
	return out, nil
}

// DecompressBounded decompresses a unary response body up to maxBytes,
// enforcing the 8 MiB zstd window ceiling and rejecting empty compressed
// payloads. Unary zstd always uses the streaming decoder so both the window
// ceiling and caller-chosen maxBytes apply without a separate pooled decoder.
func DecompressBounded(data []byte, compression CompressionType, maxBytes int) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid max decompressed size: %d", maxBytes)
	}
	switch compression {
	case CompressionNone:
		if len(data) > maxBytes {
			return nil, fmt.Errorf("%w (%d bytes)", ErrDecompressedTooLarge, maxBytes)
		}
		return data, nil
	case CompressionGzip:
		return gunzipBounded(data, maxBytes)
	case CompressionZstd:
		return unzstdStreamBounded(data, maxBytes)
	default:
		return nil, fmt.Errorf("unknown compression type: %d", compression)
	}
}
