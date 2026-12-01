package s2

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"unicode/utf8"
)

type BasinsClient struct {
	client *Client
}

type ensureBasinRequest struct {
	Config   *BasinConfig  `json:"config,omitempty"`
	Location *LocationName `json:"location,omitempty"`
}

// Iterator over basins returned by [BasinsClient.Iter].
// Use Next to advance, Value to get the current item, and Err to check for errors.
type BasinsIterator struct {
	pager *pager[BasinInfo]
}

// List basins.
func (b *BasinsClient) List(ctx context.Context, args *ListBasinsArgs) (*ListBasinsResponse, error) {
	op := accountOp("list_basins", true).on(b.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if args == nil {
		args = &ListBasinsArgs{}
	}

	path := "/basins" + buildQuery(args.Prefix, args.StartAfter, args.Limit)

	return withRetries(ctx, op, b.client.retryConfig, b.client.logger, func(ctx context.Context) (*ListBasinsResponse, error) {
		httpClient := &httpClient{
			client:      b.client.httpClient,
			baseURL:     b.client.baseURL,
			accessToken: b.client.accessToken,
			logger:      b.client.logger,
			compression: b.client.compression,
		}

		var result ListBasinsResponse
		err := httpClient.request(ctx, "GET", path, nil, &result)
		if err != nil {
			return nil, err
		}

		return &result, nil
	})
}

// Iterate over basins.
// Limit, when set, is the page size for each underlying List call, not a total cap.
// Iteration drains all matching basins; break out of the loop to stop early, or use [BasinsClient.List] for a capped single-page result.
// By default, basins that are being deleted are excluded. Set IncludeDeleted to true to include them.
func (b *BasinsClient) Iter(ctx context.Context, args *ListBasinsArgs) *BasinsIterator {
	base := ListBasinsArgs{}
	if args != nil {
		base = *args
	}
	includeDeleted := base.IncludeDeleted
	fetch := func(ctx context.Context, startAfter string) (*pagedResponse[BasinInfo], error) {
		params := base
		params.StartAfter = startAfter
		resp, err := b.List(ctx, &params)
		if err != nil {
			return nil, err
		}
		// Filter out deleted basins unless IncludeDeleted is true.
		basins := resp.Basins
		if !includeDeleted {
			basins = make([]BasinInfo, 0, len(resp.Basins))
			for _, basin := range resp.Basins {
				if basin.DeletedAt == nil {
					basins = append(basins, basin)
				}
			}
		}
		next := ""
		if resp.HasMore && len(resp.Basins) > 0 {
			next = string(resp.Basins[len(resp.Basins)-1].Name)
		}
		return &pagedResponse[BasinInfo]{items: basins, nextKey: next}, nil
	}
	p := newPager(ctx, fetch)
	if args != nil {
		p.startAfter = args.StartAfter
	}
	return &BasinsIterator{pager: p}
}

// Advances the iterator to the next basin.
// Returns true if there is a next item, false when iteration is complete or an error occurred.
// Call Err after iteration to check for errors.
func (it *BasinsIterator) Next() bool {
	return it.pager.Next()
}

// Returns the current basin. Only valid after a successful call to Next.
func (it *BasinsIterator) Value() BasinInfo {
	return it.pager.Value()
}

// Returns any error encountered during iteration.
// Should be called after Next returns false to check if iteration stopped due to an error.
func (it *BasinsIterator) Err() error {
	return it.pager.Err()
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
			client:      b.client.httpClient,
			baseURL:     b.client.baseURL,
			accessToken: b.client.accessToken,
			logger:      b.client.logger,
			compression: b.client.compression,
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
			client:      b.client.httpClient,
			baseURL:     b.client.baseURL,
			accessToken: b.client.accessToken,
			logger:      b.client.logger,
			compression: b.client.compression,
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
			client:      b.client.httpClient,
			baseURL:     b.client.baseURL,
			accessToken: b.client.accessToken,
			logger:      b.client.logger,
			compression: b.client.compression,
		}

		err := httpClient.request(ctx, "DELETE", path, nil, nil)
		if err != nil {
			return nil, err
		}
		return &struct{}{}, nil
	})
	return deleteResult(err, "basin_not_found")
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
			client:      b.client.httpClient,
			baseURL:     b.client.baseURL,
			accessToken: b.client.accessToken,
			logger:      b.client.logger,
			compression: b.client.compression,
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
			client:      b.client.httpClient,
			baseURL:     b.client.baseURL,
			accessToken: b.client.accessToken,
			logger:      b.client.logger,
			compression: b.client.compression,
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
