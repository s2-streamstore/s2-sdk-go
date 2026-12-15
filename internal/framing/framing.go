package framing

// S2S Protocol Frame Format:
//
// REGULAR MESSAGE:
//
//	┌─────────────┬────────────┬─────────────────────────────┐
//	│   LENGTH    │   FLAGS    │        PAYLOAD DATA         │
//	│  (3 bytes)  │  (1 byte)  │     (variable length)       │
//	├─────────────┼────────────┼─────────────────────────────┤
//	│ 0x00 00 XX  │ 0 CA XXXXX │  Compressed proto message   │
//	└─────────────┴────────────┴─────────────────────────────┘
//
// TERMINAL MESSAGE:
//
//	┌─────────────┬────────────┬─────────────┬───────────────┐
//	│   LENGTH    │   FLAGS    │ STATUS CODE │   JSON BODY   │
//	│  (3 bytes)  │  (1 byte)  │  (2 bytes)  │  (variable)   │
//	├─────────────┼────────────┼─────────────┼───────────────┤
//	│ 0x00 00 XX  │ 1 CA XXXXX │   HTTP Code │   JSON data   │
//	└─────────────┴────────────┴─────────────┴───────────────┘
//
// LENGTH = size of (FLAGS + PAYLOAD), does NOT include length header itself
// Protocol maximum: 2.5 MiB

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/protobuf/proto"
)

// ErrMalformedFrame reports a violation of the S2S wire framing format.
var ErrMalformedFrame = errors.New("malformed s2s frame")

const (
	// Maximum S2S frame length (flag + body), 2.5 MiB per protocol spec.
	MaxFrameSize = 5 * 512 * 1024

	// Maximum size a frame body may decompress to, per protocol spec.
	MaxDecompressedSize = MaxFrameSize - 1

	// Minimum spare buffer capacity offered to each network read.
	readChunkSize = 64 * 1024

	// Flag byte layout:
	//   ┌───┬───┬───┬───┬───┬───┬───┬───┐
	//   │ 7 │ 6 │ 5 │ 4 │ 3 │ 2 │ 1 │ 0 │
	//   ├───┼───┴───┼───┼───┴───┴───┴───┤
	//   │ T │  C C  │ R │ Reserved (0s) │
	//   └───┴───────┴───┴───────────────┘
	flagTerminal         = 0x80 // bit 7
	flagCompressionMask  = 0x60 // bits 6-5
	flagCompressionShift = 5
	flagReconnectAdvised = 0x10 // bit 4, regular frames only
)

// S2SFrame represents a parsed S2S protocol frame.
type S2SFrame struct {
	Terminal    bool
	Compression CompressionType
	StatusCode  *int // Only for terminal frames
	Body        []byte
	// ReconnectAdvised asks the client to move this session to a new connection.
	ReconnectAdvised bool
}

type S2SFrameParser struct {
	buffer []byte
	// off is the start of unconsumed data in buffer. Consumed frames advance
	// the offset instead of compacting the buffer; compaction happens lazily
	// in ensureSpare when more room is needed.
	off int
	// need is the total size of the pending incomplete frame (0 when
	// unknown), so readFrom can size the buffer for it in one allocation.
	need int
}

// NewS2SFrameParser creates a new frame parser.
func NewS2SFrameParser() *S2SFrameParser {
	return &S2SFrameParser{
		buffer: make([]byte, 0, 8192), // Start with 8KB capacity
	}
}

// ensureSpare guarantees at least n bytes of spare capacity past len(buffer),
// compacting consumed data first and growing only if that is not enough.
func (p *S2SFrameParser) ensureSpare(n int) {
	if cap(p.buffer)-len(p.buffer) >= n {
		return
	}

	unread := len(p.buffer) - p.off
	if p.off > 0 {
		copy(p.buffer, p.buffer[p.off:])
		p.buffer = p.buffer[:unread]
		p.off = 0
	}

	if cap(p.buffer)-len(p.buffer) >= n {
		return
	}

	// Grow: double size or accommodate new data
	newCap := cap(p.buffer) * 2
	if newCap < unread+n {
		newCap = unread + n
	}
	newBuffer := make([]byte, unread, newCap)
	copy(newBuffer, p.buffer)
	p.buffer = newBuffer
}

// Push adds data to the parser buffer.
func (p *S2SFrameParser) Push(data []byte) {
	p.ensureSpare(len(data))
	p.buffer = append(p.buffer, data...)
}

// readFrom reads once from r directly into the parser buffer's spare
// capacity, avoiding an intermediate chunk allocation and copy.
func (p *S2SFrameParser) readFrom(r io.Reader) (int, error) {
	spare := readChunkSize
	if p.need > 0 {
		// The pending frame's size is known: demand exactly the bytes that
		// complete it. Larger frames grow the buffer in one allocation;
		// nearly-complete ones avoid growing at all.
		if rem := p.need - (len(p.buffer) - p.off); rem > 0 {
			spare = rem
		}
	}
	p.ensureSpare(spare)
	n, err := r.Read(p.buffer[len(p.buffer):cap(p.buffer)])
	p.buffer = p.buffer[:len(p.buffer)+n]
	return n, err
}

// ParseFrame tries to parse the next frame from the buffer.
// Returns nil if not enough data is available.
func (p *S2SFrameParser) ParseFrame() (*S2SFrame, error) {
	buf := p.buffer[p.off:]

	// Need at least 3 bytes to decode and validate the length prefix.
	if len(buf) < 3 {
		return nil, nil
	}

	// Read 3-byte length prefix (big-endian)
	length := uint32(buf[0])<<16 | uint32(buf[1])<<8 | uint32(buf[2])

	// Reset the size hint; it is re-derived below if the frame is incomplete,
	// so it can never go stale on the validation-error returns.
	p.need = 0

	// Validate frame size
	if length == 0 {
		return nil, fmt.Errorf("%w: length must be at least 1 (flag byte)", ErrMalformedFrame)
	}
	if length > MaxFrameSize {
		return nil, fmt.Errorf("%w: frame too large: %d bytes (max %d)", ErrMalformedFrame, length, MaxFrameSize)
	}

	// Check if we have the full message
	totalSize := 3 + int(length) // 3-byte prefix + message
	if len(buf) < totalSize {
		p.need = totalSize
		return nil, nil // Not enough data, need more
	}

	// Read flag byte
	flag := buf[3]
	terminal := (flag & flagTerminal) != 0

	// Terminal frames are never compressed and their non-terminal flag bits
	// are ignored on receive per s2s.md.
	compression := CompressionNone
	if !terminal {
		compressionBits := (flag & flagCompressionMask) >> flagCompressionShift
		switch compressionBits {
		case 0:
			compression = CompressionNone
		case 1:
			compression = CompressionZstd
		case 2:
			compression = CompressionGzip
		default:
			return nil, fmt.Errorf("%w: unknown compression type: %d", ErrMalformedFrame, compressionBits)
		}
	}

	// Payload view into the buffer (length includes flag byte, so payload is
	// length - 1 bytes)
	payload := buf[4 : 4+int(length)-1]

	var statusCode *int

	// For terminal frames, extract status code (2 bytes)
	if terminal {
		if len(payload) < 2 {
			return nil, fmt.Errorf("%w: terminal frame missing status code", ErrMalformedFrame)
		}
		status := int(binary.BigEndian.Uint16(payload[0:2]))
		statusCode = &status
		payload = payload[2:]
	}

	// Single exactly-sized copy so the frame owns its body independently of
	// the parser buffer.
	body := make([]byte, len(payload))
	copy(body, payload)

	// Consume the frame by advancing the offset; compaction happens lazily
	// when more buffer space is needed.
	p.off += totalSize
	if p.off == len(p.buffer) {
		p.buffer = p.buffer[:0]
		p.off = 0
	}

	return &S2SFrame{
		Terminal:         terminal,
		Compression:      compression,
		StatusCode:       statusCode,
		Body:             body,
		ReconnectAdvised: !terminal && flag&flagReconnectAdvised != 0,
	}, nil
}

// HasData returns true if the parser has buffered data.
func (p *S2SFrameParser) HasData() bool {
	return len(p.buffer) > p.off
}

// FrameReader provides frame reading from an io.Reader.
type FrameReader struct {
	reader     io.Reader
	parser     *S2SFrameParser
	pendingErr error
}

// NewFrameReader creates a new frame reader.
func NewFrameReader(reader io.Reader) *FrameReader {
	return &FrameReader{
		reader: reader,
		parser: NewS2SFrameParser(),
	}
}

// TryReadFrame returns a frame or buffered end-of-stream error already present
// in the parser buffer without reading from the underlying reader.
func (fr *FrameReader) TryReadFrame() (*S2SFrame, bool, error) {
	frame, err := fr.parser.ParseFrame()
	if err != nil {
		return nil, true, err
	}
	if frame != nil {
		return frame, true, nil
	}
	if fr.pendingErr != nil {
		return nil, true, fr.endErr()
	}
	return nil, false, nil
}

// ReadFrame reads the next frame from the underlying reader.
func (fr *FrameReader) ReadFrame() (*S2SFrame, error) {
	for {
		// Try to parse a frame from current buffer
		frame, err := fr.parser.ParseFrame()
		if err != nil {
			return nil, err
		}
		if frame != nil {
			return frame, nil
		}

		if fr.pendingErr != nil {
			return nil, fr.endErr()
		}

		n, err := fr.parser.readFrom(fr.reader)

		if err != nil {
			fr.pendingErr = err
			if n > 0 {
				continue
			}
			return nil, fr.endErr()
		}
	}
}

// endErr reports a clean end of stream only on a frame boundary; EOF in the
// middle of a frame means the stream was truncated.
func (fr *FrameReader) endErr() error {
	if fr.pendingErr == io.EOF && fr.parser.HasData() {
		return io.ErrUnexpectedEOF
	}
	return fr.pendingErr
}

const (
	// CompressionThreshold is the minimum payload size in bytes before
	// compression is applied to unary request bodies and s2s frames (spec C6).
	CompressionThreshold = 1024
)

// MarshalProtoFrame encodes a regular protobuf frame.
func MarshalProtoFrame(message proto.Message, compression CompressionType) ([]byte, error) {
	if compression != CompressionNone {
		data, err := proto.Marshal(message)
		if err != nil {
			return nil, err
		}
		return CreateFrame(data, false, compression), nil
	}

	const headerLen = 4
	opts := proto.MarshalOptions{}
	size := opts.Size(message)
	frame := make([]byte, headerLen, headerLen+size)
	// The message is unchanged since Size, so its cached size is valid.
	opts.UseCachedSize = true
	frame, err := opts.MarshalAppend(frame, message)
	if err != nil {
		return nil, err
	}
	payloadLen := len(frame) - 3
	frame[0] = byte(payloadLen >> 16)
	frame[1] = byte(payloadLen >> 8)
	frame[2] = byte(payloadLen)
	return frame, nil
}

func CreateFrame(data []byte, terminal bool, compression CompressionType) []byte {
	return CreateFrameWithStatus(data, terminal, compression, 0)
}

func CreateFrameWithStatus(data []byte, terminal bool, compression CompressionType, statusCode int) []byte {
	compressedData := data
	actualCompression := CompressionNone

	if !terminal && compression != CompressionNone && len(data) >= CompressionThreshold {
		// Fall back to uncompressed if compression fails, expands the payload,
		// or pushes it past the s2s wire body limit (spec C6, s2s.md).
		compressed, err := Compress(data, compression)
		if err == nil && len(compressed) < len(data) && len(compressed) <= MaxDecompressedSize {
			compressedData = compressed
			actualCompression = compression
		}
	}

	var flag byte
	if terminal {
		flag |= flagTerminal
	}
	flag |= byte(actualCompression) << flagCompressionShift

	headerLen := 4 // 3-byte length prefix + flag byte
	if terminal {
		headerLen += 2 // status code
	}
	payloadLen := headerLen - 3 + len(compressedData) // flag (+ status) + data

	frame := make([]byte, headerLen+len(compressedData))
	frame[0] = byte(payloadLen >> 16)
	frame[1] = byte(payloadLen >> 8)
	frame[2] = byte(payloadLen)
	frame[3] = flag
	if terminal {
		binary.BigEndian.PutUint16(frame[4:6], uint16(statusCode))
	}
	copy(frame[headerLen:], compressedData)

	return frame
}

// Shared encoder for EncodeAll, which is safe for concurrent use.
// Creating an encoder per call allocates its full window each time.
var zstdEncoder = func() *zstd.Encoder {
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		panic(err)
	}
	return encoder
}()

func compressZstd(data []byte) ([]byte, error) {
	return zstdEncoder.EncodeAll(data, nil), nil
}

func compressGzip(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func Compress(data []byte, compression CompressionType) ([]byte, error) {
	switch compression {
	case CompressionNone:
		return data, nil
	case CompressionZstd:
		return compressZstd(data)
	case CompressionGzip:
		return compressGzip(data)
	default:
		return nil, fmt.Errorf("unknown compression type: %d", compression)
	}
}

func Decompress(data []byte, compression CompressionType) ([]byte, error) {
	switch compression {
	case CompressionNone:
		return data, nil
	case CompressionGzip:
		return gunzip(data)
	case CompressionZstd:
		return unzstd(data)
	default:
		return nil, fmt.Errorf("unknown compression type: %d", compression)
	}
}
