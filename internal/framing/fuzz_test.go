package framing

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// chunkReader returns its data in reads of at most n bytes.
type chunkReader struct {
	data []byte
	n    int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.n, len(r.data))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

func sameFrame(a, b *S2SFrame) bool {
	if a.Terminal != b.Terminal || a.Compression != b.Compression || a.ReconnectAdvised != b.ReconnectAdvised {
		return false
	}
	if (a.StatusCode == nil) != (b.StatusCode == nil) || (a.StatusCode != nil && *a.StatusCode != *b.StatusCode) {
		return false
	}
	return bytes.Equal(a.Body, b.Body)
}

func checkFrame(t *testing.T, frame *S2SFrame) {
	t.Helper()
	if frame.Terminal {
		if frame.StatusCode == nil || frame.Compression != CompressionNone || frame.ReconnectAdvised {
			t.Fatalf("invalid terminal frame: %+v", frame)
		}
	} else if frame.StatusCode != nil {
		t.Fatalf("regular frame has a status code: %+v", frame)
	}
	if len(frame.Body) >= MaxFrameSize {
		t.Fatalf("body of %d bytes exceeds the frame limit", len(frame.Body))
	}
	if body, err := frame.DecompressedBody(); err == nil && len(body) > MaxDecompressedSize {
		t.Fatalf("decompressed body of %d bytes exceeds the limit", len(body))
	}
}

// FuzzFrameReader feeds arbitrary bytes as an s2s response stream. Parsing it
// from one buffer and from small reads must give the same frames and end.
func FuzzFrameReader(f *testing.F) {
	repeated := bytes.Repeat([]byte("s2 "), CompressionThreshold)
	seeds := [][]byte{
		CreateFrame([]byte("hello"), false, CompressionNone),
		CreateFrame(repeated, false, CompressionZstd),
		CreateFrame(repeated, false, CompressionGzip),
		CreateFrameWithStatus([]byte(`{"code":"unavailable"}`), true, CompressionNone, 503),
		append(CreateFrame([]byte("a"), false, CompressionNone), CreateFrame([]byte("b"), false, CompressionNone)...),
		{0, 0, 1, flagReconnectAdvised},
		{0, 0, 1, flagTerminal},
		{0, 0, 1, flagCompressionMask},
		{0, 0, 0},
		{0xff, 0xff, 0xff, 0},
	}
	for _, seed := range seeds {
		f.Add(seed, uint8(0))
		f.Add(seed, uint8(6))
	}

	f.Fuzz(func(t *testing.T, data []byte, chunk uint8) {
		p := NewS2SFrameParser()
		p.Push(data)
		var want []*S2SFrame
		var wantErr error
		for {
			frame, err := p.ParseFrame()
			if err != nil {
				wantErr = err
				break
			}
			if frame == nil {
				break
			}
			want = append(want, frame)
		}
		truncated := wantErr == nil && p.HasData()

		fr := NewFrameReader(&chunkReader{data: data, n: int(chunk%64) + 1})
		var got []*S2SFrame
		var err error
		for {
			var frame *S2SFrame
			if frame, err = fr.ReadFrame(); err != nil {
				break
			}
			got = append(got, frame)
		}

		if len(got) != len(want) {
			t.Fatalf("read %d frames from small reads, %d from one buffer", len(got), len(want))
		}
		for i := range got {
			if !sameFrame(got[i], want[i]) {
				t.Fatalf("frame %d differs: %+v vs %+v", i, got[i], want[i])
			}
			checkFrame(t, got[i])
		}
		switch {
		case wantErr != nil:
			if !errors.Is(err, ErrMalformedFrame) || err.Error() != wantErr.Error() {
				t.Fatalf("got %v from small reads, %v from one buffer", err, wantErr)
			}
		case truncated:
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("truncated stream ended with %v", err)
			}
		case err != io.EOF:
			t.Fatalf("complete stream ended with %v", err)
		}
	})
}

// FuzzDecompress feeds arbitrary compressed bodies. Output must stay within
// its limit, and the pooled and streaming zstd decoders must agree whenever
// both succeed.
func FuzzDecompress(f *testing.F) {
	payload := bytes.Repeat([]byte("s2 "), 1000)
	for _, compression := range []CompressionType{CompressionZstd, CompressionGzip} {
		compressed, err := Compress(payload, compression)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(compressed, uint16(len(payload)))
		f.Add(compressed, uint16(100))
	}
	f.Add([]byte{}, uint16(0))

	f.Fuzz(func(t *testing.T, data []byte, limit uint16) {
		for _, compression := range []CompressionType{CompressionZstd, CompressionGzip} {
			out, err := Decompress(data, compression)
			if err == nil && len(out) > MaxDecompressedSize {
				t.Fatalf("%s: decompressed %d bytes, limit %d", compression.ContentEncoding(), len(out), MaxDecompressedSize)
			}
			bounded, boundedErr := DecompressBounded(data, compression, int(limit))
			if boundedErr == nil && len(bounded) > int(limit) {
				t.Fatalf("%s: decompressed %d bytes, limit %d", compression.ContentEncoding(), len(bounded), limit)
			}
			if err == nil && boundedErr == nil && !bytes.Equal(out, bounded) {
				t.Fatalf("%s: decoders disagree: %d bytes vs %d bytes", compression.ContentEncoding(), len(out), len(bounded))
			}
		}
	})
}

// FuzzCreateFrameRoundTrip checks that every frame the SDK builds parses back
// to the same body, flags and status code.
func FuzzCreateFrameRoundTrip(f *testing.F) {
	repeated := bytes.Repeat([]byte("s2 "), CompressionThreshold)
	f.Add([]byte("hello"), false, uint8(CompressionNone), uint16(0))
	f.Add(repeated, false, uint8(CompressionZstd), uint16(0))
	f.Add(repeated, false, uint8(CompressionGzip), uint16(0))
	f.Add([]byte(`{"code":"unavailable"}`), true, uint8(CompressionNone), uint16(503))

	f.Fuzz(func(t *testing.T, data []byte, terminal bool, compression uint8, status uint16) {
		if len(data) > MaxDecompressedSize-2 {
			t.Skip()
		}
		frame := CreateFrameWithStatus(data, terminal, CompressionType(compression%3), int(status))

		p := NewS2SFrameParser()
		p.Push(frame)
		parsed, err := p.ParseFrame()
		if err != nil || parsed == nil {
			t.Fatalf("parse: frame %v, err %v", parsed, err)
		}
		if p.HasData() {
			t.Fatal("bytes left over after the frame")
		}
		checkFrame(t, parsed)
		if parsed.Terminal != terminal {
			t.Fatalf("terminal = %v, want %v", parsed.Terminal, terminal)
		}
		if terminal && *parsed.StatusCode != int(status) {
			t.Fatalf("status = %d, want %d", *parsed.StatusCode, status)
		}
		body, err := parsed.DecompressedBody()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(body, data) {
			t.Fatalf("body of %d bytes, want %d", len(body), len(data))
		}
	})
}
