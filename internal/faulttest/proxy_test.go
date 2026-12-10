package faulttest

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	pb "github.com/s2-streamstore/s2-sdk-go/generated"
	"github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"github.com/s2-streamstore/s2-sdk-go/s2"
	"google.golang.org/protobuf/proto"
)

const (
	beforeCommit = "before_commit"
	afterCommit  = "after_commit"
	// crashAfterCommit kills Lite where afterCommit would fail the request.
	crashAfterCommit = "crash_after_commit"

	// Read faults, after a set number of records.
	readReset       = "reset"
	readUnavailable = "unavailable"
	readTruncate    = "truncate"
)

// faultPlan is what the proxy does to one planned operation. Only the first
// attempt of an append is faulted; Reads lists one fault per read attempt.
type faultPlan struct {
	Input *s2.AppendInput
	Fault string
	Reads []readFault
}

type readFault struct {
	After int    `json:"after"`
	Kind  string `json:"kind"`
}

type observedAppend struct {
	input            *s2.AppendInput
	start, end, tail uint64
}

// faultProxy forwards each planned operation to Lite through its own
// listener, so it can tell operations and their retries apart.
type faultProxy struct {
	upstream    *url.URL
	transport   *http.Transport
	endpoints   []string
	ops         []faultPlan
	readSeen    []chan struct{}
	fragment    int
	compression s2.CompressionType
	crash       func() error

	mu        sync.Mutex
	attempts  map[int]int
	fired     map[int]int
	committed []observedAppend
	wire      []string
	corrupt   func(proto.Message)
}

func newFaultProxy(t *testing.T, endpoint string, plans []faultPlan) *faultProxy {
	t.Helper()
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	p := &faultProxy{upstream: u, ops: plans, attempts: make(map[int]int), fired: make(map[int]int)}
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)
	p.transport = &http.Transport{Protocols: protocols, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	serverProtocols := new(http.Protocols)
	serverProtocols.SetHTTP1(true)
	serverProtocols.SetHTTP2(true)
	serverProtocols.SetUnencryptedHTTP2(true)
	var conns []net.Conn
	var connMu sync.Mutex
	servers := make([]*httptest.Server, 0, len(plans))
	for id := range plans {
		p.readSeen = append(p.readSeen, make(chan struct{}, 1))
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			p.serveHTTP(id, w, req)
		}))
		server.Config.Protocols = serverProtocols
		server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connMu.Lock()
				conns = append(conns, conn)
				connMu.Unlock()
			}
		}
		server.Start()
		servers = append(servers, server)
		p.endpoints = append(p.endpoints, server.URL)
	}
	t.Cleanup(func() {
		for _, server := range servers {
			server.Close()
		}
		connMu.Lock()
		defer connMu.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
		p.transport.CloseIdleConnections()
	})
	return p
}

func (p *faultProxy) endpoint(id int) string {
	return p.endpoints[id]
}

func (p *faultProxy) serveHTTP(id int, w http.ResponseWriter, req *http.Request) {
	p.mu.Lock()
	p.attempts[id]++
	attempt := p.attempts[id]
	p.wire = append(p.wire, fmt.Sprintf("op=%d attempt=%d %s %s", id, attempt, req.Method, req.URL.RawQuery))
	corrupt := p.corrupt
	p.mu.Unlock()
	plan := p.ops[id]
	fault := plan.Fault
	if attempt != 1 {
		fault = ""
	}
	if fault == beforeCommit {
		p.injected(id, fault)
		p.replyError(w, false, http.StatusTooManyRequests, "rate_limited")
		return
	}
	request := req.Clone(req.Context())
	request.URL.Scheme, request.URL.Host = p.upstream.Scheme, p.upstream.Host
	request.Host = p.upstream.Host
	request.RequestURI = ""
	if fault == afterCommit || fault == crashAfterCommit {
		// The SDK never sees this response, so ask Lite for an uncompressed ACK.
		request.Header.Del("Accept-Encoding")
	}
	response, err := p.transport.RoundTrip(request)
	if err != nil {
		p.replyError(w, false, http.StatusServiceUnavailable, "unavailable")
		return
	}
	defer response.Body.Close()
	streaming := req.Header.Get("Content-Type") == "s2s/proto"
	appendRequest := req.Method == http.MethodPost
	if response.StatusCode == http.StatusOK && appendRequest && (fault == afterCommit || fault == crashAfterCommit) {
		// Read Lite's commit ACK, then fail the request as if it was lost.
		var data []byte
		if streaming {
			frame, readErr := framing.NewFrameReader(response.Body).ReadFrame()
			if readErr != nil || frame.Terminal {
				panic(http.ErrAbortHandler)
			}
			data, err = frame.DecompressedBody()
		} else {
			data, err = io.ReadAll(response.Body)
		}
		var ack pb.AppendAck
		if err != nil || proto.Unmarshal(data, &ack) != nil || ack.Start == nil || ack.End == nil || ack.Tail == nil {
			panic(http.ErrAbortHandler)
		}
		p.mu.Lock()
		p.committed = append(p.committed, observedAppend{input: plan.Input, start: ack.Start.SeqNum, end: ack.End.SeqNum, tail: ack.Tail.SeqNum})
		p.mu.Unlock()
		if fault == crashAfterCommit {
			if err := p.crash(); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			p.injected(id, fault)
			panic(http.ErrAbortHandler)
		}
		p.injected(id, fault)
		p.replyError(w, streaming, http.StatusServiceUnavailable, "unavailable")
		return
	}
	for name, values := range response.Header {
		w.Header()[name] = values
	}
	w.Header().Del("Content-Length")
	w.WriteHeader(response.StatusCode)
	w.(http.Flusher).Flush()
	if response.StatusCode != http.StatusOK || (fault == "" && len(plan.Reads) == 0 && corrupt == nil) {
		_, _ = io.Copy(flushWriter{w, p.fragment}, response.Body)
		return
	}
	if !streaming {
		data, err := io.ReadAll(response.Body)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		if corrupt != nil {
			if appendRequest {
				data = rewrite(data, &pb.AppendAck{}, corrupt)
			} else if !strings.HasSuffix(req.URL.Path, "/tail") {
				data = rewrite(data, &pb.ReadBatch{}, corrupt)
			}
		}
		_, _ = (flushWriter{w, p.fragment}).Write(data)
		return
	}
	readPlan := readFault{After: -1}
	if !appendRequest && attempt <= len(plan.Reads) {
		readPlan = plan.Reads[attempt-1]
	}
	frames := framing.NewFrameReader(response.Body)
	delivered := 0
	for {
		if delivered == readPlan.After {
			p.injectRead(w, id, readPlan.Kind)
			return
		}
		frame, err := frames.ReadFrame()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		data, err := frame.DecompressedBody()
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		status := 0
		if frame.StatusCode != nil {
			status = *frame.StatusCode
		}
		if !appendRequest && !frame.Terminal && len(plan.Reads) > 0 {
			var batch pb.ReadBatch
			if proto.Unmarshal(data, &batch) != nil {
				panic(http.ErrAbortHandler)
			}
			if len(batch.Records) > 0 {
				// Deliver one record per frame, and wait until the reader has
				// it, so a fault lands after an exact number of records.
				for _, record := range batch.Records {
					part, _ := proto.Marshal(&pb.ReadBatch{Records: []*pb.SequencedRecord{record}, Tail: batch.Tail})
					if !p.writeFrame(w, part, false, status, frame.ReconnectAdvised) {
						return
					}
					select {
					case <-p.readSeen[id]:
					case <-req.Context().Done():
						return
					}
					delivered++
					if delivered == readPlan.After {
						p.injectRead(w, id, readPlan.Kind)
						return
					}
				}
				continue
			}
		}
		if corrupt != nil && !frame.Terminal {
			if appendRequest {
				data = rewrite(data, &pb.AppendAck{}, corrupt)
			} else {
				data = rewrite(data, &pb.ReadBatch{}, corrupt)
			}
		}
		if !p.writeFrame(w, data, frame.Terminal, status, frame.ReconnectAdvised) || frame.Terminal {
			return
		}
	}
}

func rewrite(data []byte, message proto.Message, corrupt func(proto.Message)) []byte {
	if proto.Unmarshal(data, message) != nil {
		panic(http.ErrAbortHandler)
	}
	corrupt(message)
	data, err := proto.Marshal(message)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	return data
}

func (p *faultProxy) injectRead(w http.ResponseWriter, id int, kind string) {
	p.injected(id, kind)
	switch kind {
	case readReset:
		panic(http.ErrAbortHandler)
	case readUnavailable:
		p.replyError(w, true, http.StatusServiceUnavailable, "unavailable")
	case readTruncate:
		_, _ = (flushWriter{w, p.fragment}).Write([]byte{0, 0, 10, 0, 1})
	}
}

func (p *faultProxy) replyError(w http.ResponseWriter, streaming bool, status int, code string) {
	data, _ := json.Marshal(map[string]string{"code": code, "message": code})
	if streaming {
		p.writeFrame(w, data, true, status, false)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = (flushWriter{w, p.fragment}).Write(data)
}

func (p *faultProxy) writeFrame(w http.ResponseWriter, data []byte, terminal bool, status int, reconnect bool) bool {
	wire := framing.CreateFrameWithStatus(data, terminal, p.compression, status)
	if reconnect {
		wire[3] |= 0x10
	}
	_, err := (flushWriter{w, p.fragment}).Write(wire)
	return err == nil
}

func (p *faultProxy) injected(id int, fault string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fired[id]++
	p.wire = append(p.wire, fmt.Sprintf("op=%d injected=%s", id, fault))
}

func (p *faultProxy) attemptsFor(id int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attempts[id]
}

func (p *faultProxy) firedFor(id int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fired[id]
}

// flushWriter flushes every write, split into fragments of at most fragment
// bytes when fragment is positive.
type flushWriter struct {
	http.ResponseWriter
	fragment int
}

func (w flushWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		n := len(data)
		if w.fragment > 0 && n > w.fragment {
			n = w.fragment
		}
		count, err := w.ResponseWriter.Write(data[:n])
		written += count
		if err != nil {
			return written, err
		}
		w.ResponseWriter.(http.Flusher).Flush()
		data = data[n:]
	}
	return written, nil
}
