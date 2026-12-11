package s2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	internalframing "github.com/s2-streamstore/s2-sdk-go/internal/framing"
	"google.golang.org/protobuf/proto"
)

const (
	maxErrorBodyBytes     = 64 * 1024       // 64 KiB
	maxUnaryResponseBytes = 8 * 1024 * 1024 // 8 MiB
)

var errUnaryResponseTooLarge = fmt.Errorf("response body exceeds %d bytes", maxUnaryResponseBytes)

// readUnaryResponseBody reads at most maxUnaryResponseBytes from body so an
// oversized unary response fails with ProtocolError instead of growing without
// bound (spec C6, T9).
func readUnaryResponseBody(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxUnaryResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxUnaryResponseBytes {
		return nil, errUnaryResponseTooLarge
	}
	return data, nil
}

const (
	provisionResultHeader = "s2-provision-result"
	retryAfterMsHeader    = "retry-after-ms"
	maxRetryAfterMs       = 60_000
)

type httpClient struct {
	client      *http.Client
	baseURL     string
	accessToken string
	logger      *slog.Logger
	basinName   string
	compression CompressionType
	// requestTimeout and connectionTimeout bound each request (spec T7a,
	// T7b). The client's own Timeout, if any, also applies.
	requestTimeout    time.Duration
	connectionTimeout time.Duration
}

type responseMeta struct {
	statusCode int
	header     http.Header
}

// snapshotBody marshals a request body once, before any attempt, so changes
// the caller makes during retries have no effect (spec C10). A nil body stays nil.
func snapshotBody(body interface{}) (interface{}, error) {
	if body == nil {
		return nil, nil
	}
	data, err := marshalRequestJSON(body, "request body")
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

// marshalRequestJSON encodes v, part of a request. It fails with a
// [ValidationError], which explains itself when a field cannot be sent, such
// as a union of a kind this SDK version does not recognize.
func marshalRequestJSON(v any, what string) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		var validationErr *ValidationError
		if errors.As(err, &validationErr) {
			return nil, validationErr
		}
		return nil, newValidationError(fmt.Sprintf("cannot marshal %s: %v", what, err))
	}
	return data, nil
}

func (h *httpClient) request(ctx context.Context, method, path string, body interface{}, result interface{}) error {
	return h.requestWithHeaders(ctx, method, path, body, result, nil)
}

func (h *httpClient) requestWithHeaders(ctx context.Context, method, path string, body interface{}, result interface{}, extraHeaders map[string]string) error {
	_, err := h.requestWithHeadersResult(ctx, method, path, body, result, extraHeaders)
	return err
}

// compressRequestBody compresses a unary request body when compression is
// enabled and the body is at least CompressionThreshold bytes, falling back to
// uncompressed if compression does not reduce its size (spec C6).
func compressRequestBody(data []byte, compression CompressionType) ([]byte, bool, error) {
	if compression == CompressionNone || len(data) < internalframing.CompressionThreshold {
		return data, false, nil
	}
	compressed, err := internalframing.Compress(data, compression)
	if err != nil {
		return nil, false, err
	}
	if len(compressed) >= len(data) {
		return data, false, nil
	}
	return compressed, true, nil
}

func (h *httpClient) requestWithHeadersResult(ctx context.Context, method, path string, body interface{}, result interface{}, extraHeaders map[string]string) (*responseMeta, error) {
	logDebug(h.logger, "s2 http request",
		"method", method,
		"path", path,
		"url", h.baseURL+path,
		"extra_headers", len(extraHeaders),
	)

	var reqBody io.Reader
	compressedBody := false
	if body != nil {
		jsonData, err := json.Marshal(body)
		if err != nil {
			return nil, newValidationError(fmt.Sprintf("cannot marshal request body: %v", err))
		}
		jsonData, compressedBody, err = compressRequestBody(jsonData, h.compression)
		if err != nil {
			return nil, newValidationError(fmt.Sprintf("cannot compress request body: %v", err))
		}
		reqBody = bytes.NewReader(jsonData)
	}

	url := h.baseURL + path
	reqCtx, done := withRequestTimeout(ctx, h.requestTimeout, h.connectionTimeout)
	defer done()
	// On the session pool, record which connection serves the request so a
	// server_draining, hot_server, or timeout can retire it (spec T6c, T7).
	reqCtx, connection := capturePoisonHandle(reqCtx)
	req, err := http.NewRequestWithContext(reqCtx, method, url, reqBody)
	if err != nil {
		return nil, newValidationError(fmt.Sprintf("cannot create request: %v", err))
	}
	// Without GetBody, net/http can't resend the request with its body. It
	// would resend after a stream reset such as PROTOCOL_ERROR, which doesn't
	// mean the server skipped the request, outside the retry policy and with
	// the same s2-attempt (spec T2c, T2d, T4). It doesn't say which reset it
	// got, so this also gives up its resend after REFUSED_STREAM or a GOAWAY,
	// though the server skipped those. The SDK's retries decide instead.
	req.GetBody = nil

	req.Header.Set("Authorization", "Bearer "+h.accessToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		if compressedBody {
			req.Header.Set("Content-Encoding", h.compression.ContentEncoding())
		}
	}
	req.Header.Set("Accept-Encoding", h.compression.AcceptEncoding())

	if h.basinName != "" {
		req.Header.Set("s2-basin", h.basinName)
	}

	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := h.client.Do(req)
	if err != nil {
		logDebug(h.logger, "s2 http perform error", "error", err, "method", method, "path", path)
		if timeoutErr := requestTimeoutError(reqCtx, err, "request", h.requestTimeout, h.connectionTimeout); timeoutErr != nil {
			if shouldRetireConnection(timeoutErr) {
				connection.poison()
			}
			return nil, timeoutErr
		}
		if timeoutErr, ok := asRequestTimeout(ctx, reqCtx, err); ok {
			connection.poison()
			return nil, timeoutErr
		}
		return nil, transportError(reqCtx, err, "request")
	}
	defer resp.Body.Close()

	logDebug(h.logger, "s2 http response", "method", method, "path", path, "status", resp.StatusCode)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := parseHTTPError(resp, h.compression)
		if shouldRetireConnection(apiErr) || errors.Is(context.Cause(reqCtx), errRequestTimedOut) {
			connection.poison()
		}
		logDebug(h.logger, "s2 http error response", "method", method, "path", path, "status", resp.StatusCode, "message", apiErr.Error())
		return nil, apiErr
	}
	if err := checkResponseEncoding(resp.Header, h.compression); err != nil {
		return nil, err
	}

	if result != nil {
		if resp.StatusCode == http.StatusNoContent {
			return nil, makeProtocolError(errors.New("unexpected 204 No Content response"), "json response body decode")
		}
		data, err := readUnaryResponseBody(resp.Body)
		if err != nil {
			if errors.Is(err, errUnaryResponseTooLarge) {
				return nil, makeProtocolError(err, "response body read")
			}
			logDebug(h.logger, "s2 http read response error", "error", err, "method", method, "path", path)
			if timeoutErr := requestTimeoutError(reqCtx, err, "request", h.requestTimeout, h.connectionTimeout); timeoutErr != nil {
				if shouldRetireConnection(timeoutErr) {
					connection.poison()
				}
				return nil, timeoutErr
			}
			if timeoutErr, ok := asRequestTimeout(ctx, reqCtx, err); ok {
				connection.poison()
				return nil, timeoutErr
			}
			return nil, makeConnectionLostError(err, "response body read")
		}
		data, err = decompressResponseBody(resp, data, h.compression)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, result); err != nil {
			logDebug(h.logger, "s2 http decode response error", "error", err, "method", method, "path", path)
			return nil, makeProtocolError(err, "json response body decode")
		}
	}

	return &responseMeta{statusCode: resp.StatusCode, header: resp.Header.Clone()}, nil
}

func provisionResultFromResponse(meta *responseMeta) ProvisionResult {
	if meta == nil {
		return ProvisionResultUpdated
	}
	switch result := ProvisionResult(meta.header.Get(provisionResultHeader)); result {
	case ProvisionResultCreated, ProvisionResultUpdated, ProvisionResultNoop:
		return result
	}
	if meta.statusCode == http.StatusCreated {
		return ProvisionResultCreated
	}
	return ProvisionResultUpdated
}

func (h *httpClient) requestProto(
	ctx context.Context,
	method, path string,
	body proto.Message,
	result proto.Message,
	encryptionKey *EncryptionKey,
	streamConfig *StreamConfig,
) error {
	const protoContentType = "application/protobuf"
	logDebug(h.logger, "s2 http proto request",
		"method", method,
		"path", path,
		"url", h.baseURL+path,
		"encryption", encryptionKey != nil,
		"stream_config", streamConfig != nil,
		"compression", h.compression.ContentEncoding(),
	)

	var reqBody io.Reader
	compressedBody := false
	if body != nil {
		data, err := proto.Marshal(body)
		if err != nil {
			return newValidationError(fmt.Sprintf("cannot marshal proto body: %v", err))
		}

		data, compressedBody, err = compressRequestBody(data, h.compression)
		if err != nil {
			return newValidationError(fmt.Sprintf("cannot compress request body: %v", err))
		}

		reqBody = bytes.NewReader(data)
	}

	url := h.baseURL + path
	reqCtx, done := withRequestTimeout(ctx, h.requestTimeout, h.connectionTimeout)
	defer done()
	// On the session pool, record which connection serves the request so a
	// server_draining, hot_server, or timeout can retire it (spec T6c, T7).
	reqCtx, connection := capturePoisonHandle(reqCtx)
	req, err := http.NewRequestWithContext(reqCtx, method, url, reqBody)
	if err != nil {
		return newValidationError(fmt.Sprintf("cannot create request: %v", err))
	}
	// Without GetBody, net/http can't resend the request with its body. It
	// would resend after a stream reset such as PROTOCOL_ERROR, which doesn't
	// mean the server skipped the request, outside the retry policy and with
	// the same s2-attempt (spec T2c, T2d, T4). It doesn't say which reset it
	// got, so this also gives up its resend after REFUSED_STREAM or a GOAWAY,
	// though the server skipped those. The SDK's retries decide instead.
	req.GetBody = nil

	req.Header.Set("Authorization", "Bearer "+h.accessToken)
	if body != nil {
		req.Header.Set("Content-Type", protoContentType)
		if compressedBody {
			req.Header.Set("Content-Encoding", h.compression.ContentEncoding())
		}
	}
	if result != nil {
		req.Header.Set("Accept", protoContentType)
	}
	req.Header.Set("Accept-Encoding", h.compression.AcceptEncoding())

	if h.basinName != "" {
		req.Header.Set("s2-basin", h.basinName)
	}
	setEncryptionKeyHeader(req.Header, encryptionKey)
	if err := setStreamConfigHeader(req.Header, streamConfig); err != nil {
		return err
	}

	resp, err := h.client.Do(req)
	if err != nil {
		logDebug(h.logger, "s2 http proto perform error", "error", err, "method", method, "path", path)
		if timeoutErr := requestTimeoutError(reqCtx, err, "request", h.requestTimeout, h.connectionTimeout); timeoutErr != nil {
			if shouldRetireConnection(timeoutErr) {
				connection.poison()
			}
			return timeoutErr
		}
		if timeoutErr, ok := asRequestTimeout(ctx, reqCtx, err); ok {
			connection.poison()
			return timeoutErr
		}
		return transportError(reqCtx, err, "request")
	}
	defer resp.Body.Close()

	logDebug(h.logger, "s2 http proto response", "method", method, "path", path, "status", resp.StatusCode)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := parseHTTPError(resp, h.compression)
		if shouldRetireConnection(apiErr) || errors.Is(context.Cause(reqCtx), errRequestTimedOut) {
			connection.poison()
		}
		logDebug(h.logger, "s2 http proto error response", "method", method, "path", path, "status", resp.StatusCode, "message", apiErr.Error())
		return apiErr
	}
	if err := checkResponseEncoding(resp.Header, h.compression); err != nil {
		return err
	}

	if result != nil {
		if resp.StatusCode == http.StatusNoContent {
			return makeProtocolError(errors.New("unexpected 204 No Content response"), "proto response body decode")
		}
		data, err := readUnaryResponseBody(resp.Body)
		if err != nil {
			if errors.Is(err, errUnaryResponseTooLarge) {
				return makeProtocolError(err, "response body read")
			}
			if timeoutErr := requestTimeoutError(reqCtx, err, "request", h.requestTimeout, h.connectionTimeout); timeoutErr != nil {
				if shouldRetireConnection(timeoutErr) {
					connection.poison()
				}
				return timeoutErr
			}
			if timeoutErr, ok := asRequestTimeout(ctx, reqCtx, err); ok {
				connection.poison()
				return timeoutErr
			}
			return makeConnectionLostError(err, "response body read")
		}

		data, err = decompressResponseBody(resp, data, h.compression)
		if err != nil {
			return err
		}

		if err := proto.Unmarshal(data, result); err != nil {
			return makeProtocolError(err, "proto response body decode")
		}
	}

	return nil
}

func buildQuery(prefix, startAfter string, limit *int) string {
	params := url.Values{}
	if prefix != "" {
		params.Add("prefix", prefix)
	}
	if startAfter != "" {
		params.Add("start_after", startAfter)
	}
	if limit != nil {
		params.Add("limit", strconv.Itoa(*limit))
	}

	query := params.Encode()
	if query != "" {
		return "?" + query
	}
	return ""
}
