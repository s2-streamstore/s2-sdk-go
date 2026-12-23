package s2

import (
	"context"
	"fmt"
	"iter"
	"net/url"
	"strings"
)

// StreamsClient lists, creates, ensures, deletes and configures the streams
// in one basin. Use it through BasinClient.Streams.
type StreamsClient struct {
	basin *BasinClient
}

// List streams.
func (s *StreamsClient) List(ctx context.Context, args *ListStreamsArgs) (*ListStreamsResponse, error) {
	op := basinOp("list_streams", BasinName(s.basin.name), true).on(s.basin.client)
	if args == nil {
		args = &ListStreamsArgs{}
	}
	return s.list(ctx, op, *args, false)
}

// list makes one list call. An empty page with has_more set fails with a
// [ProtocolError]. With checkOrder, so does a page that does not advance past
// args.StartAfter, or one with more to come whose last key can't start the
// next page.
func (s *StreamsClient) list(ctx context.Context, op opScope, args ListStreamsArgs, checkOrder bool) (*ListStreamsResponse, error) {
	if err := s.basin.invalidNameErr; err != nil {
		return nil, op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateListFilters("stream", args.Prefix, args.StartAfter, args.Limit, streamNameFilterProblem); err != nil {
		return nil, op.fail(err, 0)
	}
	path := "/streams" + buildQuery(args.Prefix, args.StartAfter, args.Limit)

	return withRetries(ctx, op, s.basin.retryConfig, s.basin.logger, func(ctx context.Context) (*ListStreamsResponse, error) {
		httpClient := &httpClient{
			client:            s.basin.httpClient,
			requestTimeout:    s.basin.requestTimeout,
			connectionTimeout: s.basin.connectionTimeout,
			baseURL:           s.basin.baseURL,
			accessToken:       s.basin.accessToken.reveal(),
			logger:            s.basin.logger,
			basinName:         s.basin.basinHeaderValue(),
			compression:       s.basin.compression,
		}

		var result ListStreamsResponse
		err := httpClient.request(ctx, "GET", path, nil, &result)
		if err != nil {
			return nil, err
		}
		if err := checkPage(result.Streams, result.HasMore, args.StartAfter, streamKey, streamNameFilterProblem, checkOrder); err != nil {
			return nil, err
		}

		return &result, nil
	})
}

func streamKey(stream StreamInfo) string { return string(stream.Name) }

// ListAll lists every matching stream in the basin, fetching each page only
// when the range needs it. A page that fails ends iteration with its error.
// Streams being deleted are left out unless args.IncludeDeleted is set.
func (s *StreamsClient) ListAll(ctx context.Context, args *ListAllStreamsArgs) iter.Seq2[StreamInfo, error] {
	op := basinOp("list_all_streams", BasinName(s.basin.name), true).on(s.basin.client)
	var base ListAllStreamsArgs
	if args != nil {
		base = *args
	}
	return listAll(base.StartAfter, func(startAfter string) (listPage[StreamInfo], error) {
		resp, err := s.list(ctx, op, ListStreamsArgs{Prefix: base.Prefix, StartAfter: startAfter}, true)
		if err != nil {
			return listPage[StreamInfo]{}, err
		}
		return listPage[StreamInfo]{items: resp.Streams, hasMore: resp.HasMore}, nil
	}, streamKey, func(stream StreamInfo) bool {
		return base.IncludeDeleted || stream.DeletedAt == nil
	})
}

// Create a stream.
func (s *StreamsClient) Create(ctx context.Context, args CreateStreamArgs) (*StreamInfo, error) {
	op := streamOp("create_stream", BasinName(s.basin.name), args.Stream, false).on(s.basin.client)
	if err := s.basin.invalidNameErr; err != nil {
		return nil, op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateStreamName(args.Stream); err != nil {
		return nil, op.fail(err, 0)
	}

	requestToken := newRequestToken()

	reqBody, err := snapshotBody(args)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return withRetries(ctx, op, s.basin.retryConfig, s.basin.logger, func(ctx context.Context) (*StreamInfo, error) {
		httpClient := &httpClient{
			client:            s.basin.httpClient,
			requestTimeout:    s.basin.requestTimeout,
			connectionTimeout: s.basin.connectionTimeout,
			baseURL:           s.basin.baseURL,
			accessToken:       s.basin.accessToken.reveal(),
			logger:            s.basin.logger,
			basinName:         s.basin.basinHeaderValue(),
			compression:       s.basin.compression,
		}

		headers := map[string]string{
			"s2-request-token": requestToken,
		}

		var result StreamInfo
		if err := httpClient.requestWithHeaders(ctx, "POST", "/streams", reqBody, &result, headers); err != nil {
			return nil, err
		}

		return &result, nil
	})
}

// Ensure creates the stream if it doesn't exist, or updates its config to
// match the given one exactly, after basin and server defaults are applied.
// Repeating it has no further effect.
//
// It returns [ProvisionResultCreated] with the stream info if the stream was newly created,
// [ProvisionResultUpdated] if its config changed, or [ProvisionResultNoop] if no write was needed.
// If the server does not say which, any success other than HTTP 201 Created is
// reported as [ProvisionResultUpdated], even if nothing changed.
// The result is the last attempt's, so after a retry, a stream this call created
// may be reported as updated or noop.
func (s *StreamsClient) Ensure(ctx context.Context, args EnsureStreamArgs) (*EnsureStreamResponse, error) {
	op := streamOp("ensure_stream", BasinName(s.basin.name), args.Stream, false).on(s.basin.client)
	if err := s.basin.invalidNameErr; err != nil {
		return nil, op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateStreamName(args.Stream); err != nil {
		return nil, op.fail(err, 0)
	}

	path := fmt.Sprintf("/streams/%s", url.PathEscape(string(args.Stream)))
	var body interface{}
	if args.Config != nil {
		body = args.Config
	}

	reqBody, err := snapshotBody(body)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return withRetries(ctx, op, s.basin.retryConfig, s.basin.logger, func(ctx context.Context) (*EnsureStreamResponse, error) {
		httpClient := &httpClient{
			client:            s.basin.httpClient,
			requestTimeout:    s.basin.requestTimeout,
			connectionTimeout: s.basin.connectionTimeout,
			baseURL:           s.basin.baseURL,
			accessToken:       s.basin.accessToken.reveal(),
			logger:            s.basin.logger,
			basinName:         s.basin.basinHeaderValue(),
			compression:       s.basin.compression,
		}

		var stream StreamInfo
		meta, err := httpClient.requestWithHeadersResult(ctx, "PUT", path, reqBody, &stream, nil)
		if err != nil {
			return nil, err
		}

		return &EnsureStreamResponse{
			Result: provisionResultFromResponse(meta),
			Stream: stream,
		}, nil
	})
}

// Delete a stream.
func (s *StreamsClient) Delete(ctx context.Context, streamName StreamName) error {
	op := streamOp("delete_stream", BasinName(s.basin.name), streamName, false).on(s.basin.client)
	if err := s.basin.invalidNameErr; err != nil {
		return op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateStreamName(streamName); err != nil {
		return op.fail(err, 0)
	}

	path := fmt.Sprintf("/streams/%s", url.PathEscape(string(streamName)))

	_, err := withRetries(ctx, op, s.basin.retryConfig, s.basin.logger, func(ctx context.Context) (*struct{}, error) {
		httpClient := &httpClient{
			client:            s.basin.httpClient,
			requestTimeout:    s.basin.requestTimeout,
			connectionTimeout: s.basin.connectionTimeout,
			baseURL:           s.basin.baseURL,
			accessToken:       s.basin.accessToken.reveal(),
			logger:            s.basin.logger,
			basinName:         s.basin.basinHeaderValue(),
			compression:       s.basin.compression,
		}

		err := httpClient.request(ctx, "DELETE", path, nil, nil)
		if err != nil {
			return nil, err
		}
		return &struct{}{}, nil
	})
	return deleteResult(err, ErrorCodeStreamNotFound)
}

// Get stream configuration.
func (s *StreamsClient) GetConfig(ctx context.Context, streamName StreamName) (*StreamConfig, error) {
	op := streamOp("get_stream_config", BasinName(s.basin.name), streamName, true).on(s.basin.client)
	if err := s.basin.invalidNameErr; err != nil {
		return nil, op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateStreamName(streamName); err != nil {
		return nil, op.fail(err, 0)
	}

	path := fmt.Sprintf("/streams/%s", url.PathEscape(string(streamName)))

	return withRetries(ctx, op, s.basin.retryConfig, s.basin.logger, func(ctx context.Context) (*StreamConfig, error) {
		httpClient := &httpClient{
			client:            s.basin.httpClient,
			requestTimeout:    s.basin.requestTimeout,
			connectionTimeout: s.basin.connectionTimeout,
			baseURL:           s.basin.baseURL,
			accessToken:       s.basin.accessToken.reveal(),
			logger:            s.basin.logger,
			basinName:         s.basin.basinHeaderValue(),
			compression:       s.basin.compression,
		}

		var result StreamConfig
		err := httpClient.request(ctx, "GET", path, nil, &result)
		if err != nil {
			return nil, err
		}

		return &result, nil
	})
}

// Reconfigure a stream.
func (s *StreamsClient) Reconfigure(ctx context.Context, args ReconfigureStreamArgs) (*StreamConfig, error) {
	op := streamOp("reconfigure_stream", BasinName(s.basin.name), args.Stream, false).on(s.basin.client)
	if err := s.basin.invalidNameErr; err != nil {
		return nil, op.fail(err, 0)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateStreamName(args.Stream); err != nil {
		return nil, op.fail(err, 0)
	}

	path := fmt.Sprintf("/streams/%s", url.PathEscape(string(args.Stream)))

	reqBody, err := snapshotBody(args.Config)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return withRetries(ctx, op, s.basin.retryConfig, s.basin.logger, func(ctx context.Context) (*StreamConfig, error) {
		httpClient := &httpClient{
			client:            s.basin.httpClient,
			requestTimeout:    s.basin.requestTimeout,
			connectionTimeout: s.basin.connectionTimeout,
			baseURL:           s.basin.baseURL,
			accessToken:       s.basin.accessToken.reveal(),
			logger:            s.basin.logger,
			basinName:         s.basin.basinHeaderValue(),
			compression:       s.basin.compression,
		}

		var result StreamConfig
		if err := httpClient.request(ctx, "PATCH", path, reqBody, &result); err != nil {
			return nil, err
		}

		return &result, nil
	})
}

// New stream names are limited to 253 bytes, but streams created before the
// limit was lowered can have names up to 512 bytes and must stay usable. The
// server rejects new names that are too long.
const maxStreamNameBytes = 512

func validateStreamName(name StreamName) error {
	length := len(name)
	if length < 1 || length > maxStreamNameBytes {
		return newValidationError(fmt.Sprintf("stream name must be between 1 and %d bytes", maxStreamNameBytes))
	}
	if strings.ContainsRune(string(name), 0) {
		return newValidationError("stream name must not contain NUL bytes")
	}
	if name == "." || name == ".." {
		return newValidationError(`stream name must not be "." or ".."`)
	}
	return nil
}
