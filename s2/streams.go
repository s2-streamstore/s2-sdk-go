package s2

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

type StreamsClient struct {
	basin *BasinClient
}

// Iterates over streams returned by [StreamsClient.Iter].
// Use Next to advance, Value to get the current item, and Err to check for errors.
type StreamsIterator struct {
	pager *pager[StreamInfo]
}

// List streams.
func (s *StreamsClient) List(ctx context.Context, args *ListStreamsArgs) (*ListStreamsResponse, error) {
	op := basinOp("list_streams", BasinName(s.basin.name), true).on(s.basin.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if args == nil {
		args = &ListStreamsArgs{}
	}

	path := "/streams" + buildQuery(args.Prefix, args.StartAfter, args.Limit)

	return withRetries(ctx, op, s.basin.retryConfig, s.basin.logger, func(ctx context.Context) (*ListStreamsResponse, error) {
		httpClient := &httpClient{
			client:      s.basin.httpClient,
			baseURL:     s.basin.baseURL,
			accessToken: s.basin.accessToken,
			logger:      s.basin.logger,
			basinName:   s.basin.basinHeaderValue(),
			compression: s.basin.compression,
		}

		var result ListStreamsResponse
		err := httpClient.request(ctx, "GET", path, nil, &result)
		if err != nil {
			return nil, err
		}

		return &result, nil
	})
}

// Iterate over streams in a basin.
// Limit, when set, is the page size for each underlying List call, not a total cap.
// Iteration drains all matching streams; break out of the loop to stop early, or use [StreamsClient.List] for a capped single-page result.
// By default, streams that are being deleted are excluded. Set IncludeDeleted to true to include them.
func (s *StreamsClient) Iter(ctx context.Context, args *ListStreamsArgs) *StreamsIterator {
	base := ListStreamsArgs{}
	if args != nil {
		base = *args
	}
	includeDeleted := base.IncludeDeleted
	fetch := func(ctx context.Context, startAfter string) (*pagedResponse[StreamInfo], error) {
		params := base
		params.StartAfter = startAfter
		resp, err := s.List(ctx, &params)
		if err != nil {
			return nil, err
		}
		// Filter out deleted streams unless IncludeDeleted is true.
		streams := resp.Streams
		if !includeDeleted {
			streams = make([]StreamInfo, 0, len(resp.Streams))
			for _, stream := range resp.Streams {
				if stream.DeletedAt == nil {
					streams = append(streams, stream)
				}
			}
		}
		next := ""
		if resp.HasMore && len(resp.Streams) > 0 {
			next = string(resp.Streams[len(resp.Streams)-1].Name)
		}
		return &pagedResponse[StreamInfo]{items: streams, nextKey: next}, nil
	}
	p := newPager(ctx, fetch)
	if args != nil {
		p.startAfter = args.StartAfter
	}
	return &StreamsIterator{pager: p}
}

// Advances the iterator to the next stream.
// Returns true if there is a next item, false when iteration is complete or an error occurred.
// Call Err after iteration to check for errors.
func (it *StreamsIterator) Next() bool {
	return it.pager.Next()
}

// Returns the current stream. Only valid after a successful call to Next.
func (it *StreamsIterator) Value() StreamInfo {
	return it.pager.Value()
}

// Returns any error encountered during iteration.
// Should be called after Next returns false to check if iteration stopped due to an error.
func (it *StreamsIterator) Err() error {
	return it.pager.Err()
}

// Create a stream.
func (s *StreamsClient) Create(ctx context.Context, args CreateStreamArgs) (*StreamInfo, error) {
	op := streamOp("create_stream", BasinName(s.basin.name), args.Stream, false).on(s.basin.client)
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
			client:      s.basin.httpClient,
			baseURL:     s.basin.baseURL,
			accessToken: s.basin.accessToken,
			logger:      s.basin.logger,
			basinName:   s.basin.basinHeaderValue(),
			compression: s.basin.compression,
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

// Ensure ensures a stream.
//
// It creates the stream if it doesn't exist, or ensures its config exactly matches the provided
// configuration after basin defaults and global defaults are applied. It uses HTTP PUT semantics
// and is always idempotent.
//
// It returns [ProvisionResultCreated] with the stream info if the stream was newly created,
// [ProvisionResultUpdated] if its config changed, or [ProvisionResultNoop] if no write was needed.
func (s *StreamsClient) Ensure(ctx context.Context, args EnsureStreamArgs) (*EnsureStreamResponse, error) {
	op := streamOp("ensure_stream", BasinName(s.basin.name), args.Stream, false).on(s.basin.client)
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
			client:      s.basin.httpClient,
			baseURL:     s.basin.baseURL,
			accessToken: s.basin.accessToken,
			logger:      s.basin.logger,
			basinName:   s.basin.basinHeaderValue(),
			compression: s.basin.compression,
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
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateStreamName(streamName); err != nil {
		return op.fail(err, 0)
	}

	path := fmt.Sprintf("/streams/%s", url.PathEscape(string(streamName)))

	_, err := withRetries(ctx, op, s.basin.retryConfig, s.basin.logger, func(ctx context.Context) (*struct{}, error) {
		httpClient := &httpClient{
			client:      s.basin.httpClient,
			baseURL:     s.basin.baseURL,
			accessToken: s.basin.accessToken,
			logger:      s.basin.logger,
			basinName:   s.basin.basinHeaderValue(),
			compression: s.basin.compression,
		}

		err := httpClient.request(ctx, "DELETE", path, nil, nil)
		if err != nil {
			return nil, err
		}
		return &struct{}{}, nil
	})
	return deleteResult(err, "stream_not_found")
}

// Get stream configuration.
func (s *StreamsClient) GetConfig(ctx context.Context, streamName StreamName) (*StreamConfig, error) {
	op := streamOp("get_stream_config", BasinName(s.basin.name), streamName, true).on(s.basin.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateStreamName(streamName); err != nil {
		return nil, op.fail(err, 0)
	}

	path := fmt.Sprintf("/streams/%s", url.PathEscape(string(streamName)))

	return withRetries(ctx, op, s.basin.retryConfig, s.basin.logger, func(ctx context.Context) (*StreamConfig, error) {
		httpClient := &httpClient{
			client:      s.basin.httpClient,
			baseURL:     s.basin.baseURL,
			accessToken: s.basin.accessToken,
			logger:      s.basin.logger,
			basinName:   s.basin.basinHeaderValue(),
			compression: s.basin.compression,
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
			client:      s.basin.httpClient,
			baseURL:     s.basin.baseURL,
			accessToken: s.basin.accessToken,
			logger:      s.basin.logger,
			basinName:   s.basin.basinHeaderValue(),
			compression: s.basin.compression,
		}

		var result StreamConfig
		if err := httpClient.request(ctx, "PATCH", path, reqBody, &result); err != nil {
			return nil, err
		}

		return &result, nil
	})
}

func validateStreamName(name StreamName) error {
	length := len(name)
	if length < 1 || length > 253 {
		return newValidationError("stream name must be between 1 and 253 bytes")
	}
	if strings.ContainsRune(string(name), 0) {
		return newValidationError("stream name must not contain NUL bytes")
	}
	return nil
}
