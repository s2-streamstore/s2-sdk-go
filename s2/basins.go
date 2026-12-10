package s2

import (
	"context"
	"fmt"
	"iter"
	"net/url"
	"regexp"
	"unicode/utf8"
)

// BasinsClient lists, creates, ensures, deletes and configures basins.
// Use it through Client.Basins.
type BasinsClient struct {
	client *Client
}

type ensureBasinRequest struct {
	Config   *BasinConfig  `json:"config,omitempty"`
	Location *LocationName `json:"location,omitempty"`
}

// List basins.
func (b *BasinsClient) List(ctx context.Context, args *ListBasinsArgs) (*ListBasinsResponse, error) {
	op := accountOp("list_basins", true).on(b.client)
	if args == nil {
		args = &ListBasinsArgs{}
	}
	return b.list(ctx, op, *args, false)
}

// list makes one list call. An empty page with has_more set fails with a
// [ProtocolError]. With checkOrder, so does a page that does not advance past
// args.StartAfter, or one with more to come whose last key can't start the
// next page.
func (b *BasinsClient) list(ctx context.Context, op opScope, args ListBasinsArgs, checkOrder bool) (*ListBasinsResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateListFilters("basin", args.Prefix, args.StartAfter, args.Limit, basinNameFilterProblem); err != nil {
		return nil, op.fail(err, 0)
	}
	path := "/basins" + buildQuery(args.Prefix, args.StartAfter, args.Limit)

	return withRetries(ctx, op, b.client.retryConfig, b.client.logger, func(ctx context.Context) (*ListBasinsResponse, error) {
		httpClient := &httpClient{
			client:            b.client.httpClient,
			requestTimeout:    b.client.requestTimeout,
			connectionTimeout: b.client.connectionTimeout,
			baseURL:           b.client.baseURL,
			accessToken:       b.client.accessToken,
			logger:            b.client.logger,
			compression:       b.client.compression,
		}

		var result ListBasinsResponse
		err := httpClient.request(ctx, "GET", path, nil, &result)
		if err != nil {
			return nil, err
		}
		if err := checkPage(result.Basins, result.HasMore, args.StartAfter, basinKey, basinNameFilterProblem, checkOrder); err != nil {
			return nil, err
		}

		return &result, nil
	})
}

func basinKey(basin BasinInfo) string { return string(basin.Name) }

// ListAll lists every matching basin, fetching each page only when the range
// needs it. A page that fails ends iteration with its error. Basins being
// deleted are left out unless args.IncludeDeleted is set.
func (b *BasinsClient) ListAll(ctx context.Context, args *ListAllBasinsArgs) iter.Seq2[BasinInfo, error] {
	op := accountOp("list_all_basins", true).on(b.client)
	var base ListAllBasinsArgs
	if args != nil {
		base = *args
	}
	return listAll(base.StartAfter, func(startAfter string) (listPage[BasinInfo], error) {
		resp, err := b.list(ctx, op, ListBasinsArgs{Prefix: base.Prefix, StartAfter: startAfter}, true)
		if err != nil {
			return listPage[BasinInfo]{}, err
		}
		return listPage[BasinInfo]{items: resp.Basins, hasMore: resp.HasMore}, nil
	}, basinKey, func(basin BasinInfo) bool {
		return base.IncludeDeleted || basin.DeletedAt == nil
	})
}

// Create a basin.
func (b *BasinsClient) Create(ctx context.Context, args CreateBasinArgs) (*BasinInfo, error) {
	op := basinOp("create_basin", args.Basin, false).on(b.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateBasinName(args.Basin); err != nil {
		return nil, op.fail(err, 0)
	}

	requestToken := newRequestToken()

	reqBody, err := snapshotBody(args)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return withRetries(ctx, op, b.client.retryConfig, b.client.logger, func(ctx context.Context) (*BasinInfo, error) {
		httpClient := &httpClient{
			client:            b.client.httpClient,
			requestTimeout:    b.client.requestTimeout,
			connectionTimeout: b.client.connectionTimeout,
			baseURL:           b.client.baseURL,
			accessToken:       b.client.accessToken,
			logger:            b.client.logger,
			compression:       b.client.compression,
		}

		var result BasinInfo
		if err := httpClient.requestWithHeaders(ctx, "POST", "/basins", reqBody, &result, map[string]string{
			"s2-request-token": requestToken,
		}); err != nil {
			return nil, err
		}

		return &result, nil
	})
}

// Ensure ensures a basin.
//
// It creates the basin if it doesn't exist, or ensures its config exactly matches the
// provided configuration after defaults are applied. It uses HTTP PUT semantics and is always
// idempotent.
//
// It returns [ProvisionResultCreated] with the basin info if the basin was newly created,
// [ProvisionResultUpdated] if its config changed, or [ProvisionResultNoop] if no write was needed.
// If the server does not say which, any success other than HTTP 201 Created is
// reported as [ProvisionResultUpdated], even if nothing changed.
// The result is the last attempt's, so after a retry, a basin this call created
// may be reported as updated or noop.
func (b *BasinsClient) Ensure(ctx context.Context, args EnsureBasinArgs) (*EnsureBasinResponse, error) {
	op := basinOp("ensure_basin", args.Basin, false).on(b.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateBasinName(args.Basin); err != nil {
		return nil, op.fail(err, 0)
	}

	path := fmt.Sprintf("/basins/%s", url.PathEscape(string(args.Basin)))
	var body interface{}
	if args.Config != nil || args.Location != nil {
		body = ensureBasinRequest{
			Config:   args.Config,
			Location: args.Location,
		}
	}

	reqBody, err := snapshotBody(body)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return withRetries(ctx, op, b.client.retryConfig, b.client.logger, func(ctx context.Context) (*EnsureBasinResponse, error) {
		httpClient := &httpClient{
			client:            b.client.httpClient,
			requestTimeout:    b.client.requestTimeout,
			connectionTimeout: b.client.connectionTimeout,
			baseURL:           b.client.baseURL,
			accessToken:       b.client.accessToken,
			logger:            b.client.logger,
			compression:       b.client.compression,
		}

		var basin BasinInfo
		meta, err := httpClient.requestWithHeadersResult(ctx, "PUT", path, reqBody, &basin, nil)
		if err != nil {
			return nil, err
		}

		return &EnsureBasinResponse{
			Result: provisionResultFromResponse(meta),
			Basin:  basin,
		}, nil
	})
}

// Delete a basin.
func (b *BasinsClient) Delete(ctx context.Context, basinName BasinName) error {
	op := basinOp("delete_basin", basinName, false).on(b.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateBasinName(basinName); err != nil {
		return op.fail(err, 0)
	}

	path := fmt.Sprintf("/basins/%s", url.PathEscape(string(basinName)))

	_, err := withRetries(ctx, op, b.client.retryConfig, b.client.logger, func(ctx context.Context) (*struct{}, error) {
		httpClient := &httpClient{
			client:            b.client.httpClient,
			requestTimeout:    b.client.requestTimeout,
			connectionTimeout: b.client.connectionTimeout,
			baseURL:           b.client.baseURL,
			accessToken:       b.client.accessToken,
			logger:            b.client.logger,
			compression:       b.client.compression,
		}

		err := httpClient.request(ctx, "DELETE", path, nil, nil)
		if err != nil {
			return nil, err
		}
		return &struct{}{}, nil
	})
	return deleteResult(err, ErrorCodeBasinNotFound)
}

// Get basin configuration.
func (b *BasinsClient) GetConfig(ctx context.Context, basinName BasinName) (*BasinConfig, error) {
	op := basinOp("get_basin_config", basinName, true).on(b.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateBasinName(basinName); err != nil {
		return nil, op.fail(err, 0)
	}

	path := fmt.Sprintf("/basins/%s", url.PathEscape(string(basinName)))

	return withRetries(ctx, op, b.client.retryConfig, b.client.logger, func(ctx context.Context) (*BasinConfig, error) {
		httpClient := &httpClient{
			client:            b.client.httpClient,
			requestTimeout:    b.client.requestTimeout,
			connectionTimeout: b.client.connectionTimeout,
			baseURL:           b.client.baseURL,
			accessToken:       b.client.accessToken,
			logger:            b.client.logger,
			compression:       b.client.compression,
		}

		var result BasinConfig
		err := httpClient.request(ctx, "GET", path, nil, &result)
		if err != nil {
			return nil, err
		}

		return &result, nil
	})
}

// Reconfigure a basin.
func (b *BasinsClient) Reconfigure(ctx context.Context, args ReconfigureBasinArgs) (*BasinConfig, error) {
	op := basinOp("reconfigure_basin", args.Basin, false).on(b.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateBasinName(args.Basin); err != nil {
		return nil, op.fail(err, 0)
	}

	path := fmt.Sprintf("/basins/%s", url.PathEscape(string(args.Basin)))

	reqBody, err := snapshotBody(args.Config)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return withRetries(ctx, op, b.client.retryConfig, b.client.logger, func(ctx context.Context) (*BasinConfig, error) {
		httpClient := &httpClient{
			client:            b.client.httpClient,
			requestTimeout:    b.client.requestTimeout,
			connectionTimeout: b.client.connectionTimeout,
			baseURL:           b.client.baseURL,
			accessToken:       b.client.accessToken,
			logger:            b.client.logger,
			compression:       b.client.compression,
		}

		var result BasinConfig
		if err := httpClient.request(ctx, "PATCH", path, reqBody, &result); err != nil {
			return nil, err
		}

		return &result, nil
	})
}

var basinNameRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[a-z0-9]$|^[a-z0-9]$`)

func validateBasinName(name BasinName) error {
	length := utf8.RuneCountInString(string(name))
	if length < 8 || length > 48 {
		return newValidationError(fmt.Sprintf("basin name must be between 8 and 48 characters, got %d", length))
	}
	if !basinNameRegex.MatchString(string(name)) {
		return newValidationError("basin name must contain only lowercase letters, numbers, and hyphens, and cannot begin or end with a hyphen")
	}
	return nil
}
