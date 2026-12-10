package s2

import (
	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
)

// CompressionType is the compression algorithm a client uses for request and
// response bodies. Set it with ClientOptions.Compression.
type CompressionType = internalframing.CompressionType

const (
	// No compression (default).
	CompressionNone CompressionType = internalframing.CompressionNone
	// Zstandard compression.
	CompressionZstd CompressionType = internalframing.CompressionZstd
	// Gzip compression.
	CompressionGzip CompressionType = internalframing.CompressionGzip
)
