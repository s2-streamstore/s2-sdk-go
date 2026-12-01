package s2

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

type AccessTokensClient struct {
	client *Client
}

// Iterator over access tokens returned by [AccessTokensClient.Iter].
// Use Next to advance, Value to get the current item, and Err to check for errors.
type AccessTokenIterator struct {
	pager *pager[AccessTokenInfo]
}

// List access tokens.
func (a *AccessTokensClient) List(ctx context.Context, args *ListAccessTokensArgs) (*ListAccessTokensResponse, error) {
	op := accountOp("list_access_tokens", true).on(a.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if args == nil {
		args = &ListAccessTokensArgs{}
	}

	path := "/access-tokens" + buildQuery(args.Prefix, args.StartAfter, args.Limit)

	return withRetries(ctx, op, a.client.retryConfig, a.client.logger, func(ctx context.Context) (*ListAccessTokensResponse, error) {
		httpClient := &httpClient{
			client:      a.client.httpClient,
			baseURL:     a.client.baseURL,
			accessToken: a.client.accessToken,
			logger:      a.client.logger,
			compression: a.client.compression,
		}

		var result ListAccessTokensResponse
		err := httpClient.request(ctx, "GET", path, nil, &result)
		if err != nil {
			return nil, err
		}

		return &result, nil
	})
}

// Iterate over access tokens.
// Limit, when set, is the page size for each underlying List call, not a total cap.
// Iteration drains all matching access tokens; break out of the loop to stop early, or use [AccessTokensClient.List] for a capped single-page result.
func (a *AccessTokensClient) Iter(ctx context.Context, args *ListAccessTokensArgs) *AccessTokenIterator {
	base := ListAccessTokensArgs{}
	if args != nil {
		base = *args
	}
	fetch := func(ctx context.Context, startAfter string) (*pagedResponse[AccessTokenInfo], error) {
		params := base
		params.StartAfter = startAfter
		resp, err := a.List(ctx, &params)
		if err != nil {
			return nil, err
		}
		next := ""
		if resp.HasMore && len(resp.AccessTokens) > 0 {
			next = string(resp.AccessTokens[len(resp.AccessTokens)-1].ID)
		}
		return &pagedResponse[AccessTokenInfo]{items: resp.AccessTokens, nextKey: next}, nil
	}
	p := newPager(ctx, fetch)
	if args != nil {
		p.startAfter = args.StartAfter
	}
	return &AccessTokenIterator{pager: p}
}

// Advances the iterator to the next access token.
// Returns true if there is a next item, false when iteration is complete or an error occurred.
// Call Err after iteration to check for errors.
func (it *AccessTokenIterator) Next() bool {
	return it.pager.Next()
}

// Returns the current access token. Only valid after a successful call to Next.
func (it *AccessTokenIterator) Value() AccessTokenInfo {
	return it.pager.Value()
}

// Returns any error encountered during iteration.
// Should be called after Next returns false to check if iteration stopped due to an error.
func (it *AccessTokenIterator) Err() error {
	return it.pager.Err()
}

// Issue an access token.
func (a *AccessTokensClient) Issue(ctx context.Context, args IssueAccessTokenArgs) (*IssueAccessTokenResponse, error) {
	op := accountOp("issue_access_token", false).on(a.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateAccessTokenID(args.ID); err != nil {
		return nil, op.fail(err, 0)
	}
	if args.ExpiresAt != nil {
		year := args.ExpiresAt.UTC().Year()
		if year < 0 || year > 9999 {
			return nil, op.fail(newValidationError("access token expires_at year must be between 0000 and 9999"), 0)
		}
	}

	reqBody, err := snapshotBody(args)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return withDefiniteRetries(ctx, op, a.client.retryConfig, a.client.logger, func(ctx context.Context) (*IssueAccessTokenResponse, error) {
		httpClient := &httpClient{
			client:      a.client.httpClient,
			baseURL:     a.client.baseURL,
			accessToken: a.client.accessToken,
			logger:      a.client.logger,
			compression: a.client.compression,
		}

		var result IssueAccessTokenResponse
		err := httpClient.request(ctx, "POST", "/access-tokens", reqBody, &result)
		if err != nil {
			return nil, err
		}

		return &result, nil
	})
}

// Revoke an access token.
func (a *AccessTokensClient) Revoke(ctx context.Context, args RevokeAccessTokenArgs) error {
	op := accountOp("revoke_access_token", false).on(a.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateAccessTokenID(args.ID); err != nil {
		return op.fail(err, 0)
	}

	path := fmt.Sprintf("/access-tokens/%s", url.PathEscape(string(args.ID)))

	_, err := withRetries(ctx, op, a.client.retryConfig, a.client.logger, func(ctx context.Context) (*struct{}, error) {
		httpClient := &httpClient{
			client:      a.client.httpClient,
			baseURL:     a.client.baseURL,
			accessToken: a.client.accessToken,
			logger:      a.client.logger,
			compression: a.client.compression,
		}

		err := httpClient.request(ctx, "DELETE", path, nil, nil)
		if err != nil {
			return nil, err
		}
		return &struct{}{}, nil
	})
	return deleteResult(err, "access_token_not_found")
}

func validateAccessTokenID(id AccessTokenID) error {
	length := len(id)
	if length < 1 || length > 96 {
		return newValidationError("access token ID must be between 1 and 96 bytes")
	}
	if strings.ContainsRune(string(id), 0) {
		return newValidationError("access token ID must not contain NUL bytes")
	}
	return nil
}
