package s2

import (
	"context"
	"fmt"
	"iter"
	"net/url"
	"strings"
)

// AccessTokensClient lists, issues and revokes access tokens.
// Use it through Client.AccessTokens.
type AccessTokensClient struct {
	client *Client
}

// List access tokens.
func (a *AccessTokensClient) List(ctx context.Context, args *ListAccessTokensArgs) (*ListAccessTokensResponse, error) {
	op := accountOp("list_access_tokens", true).on(a.client)
	if args == nil {
		args = &ListAccessTokensArgs{}
	}
	return a.list(ctx, op, *args, false)
}

// list makes one list call. An empty page with has_more set fails with a
// [ProtocolError]. With checkOrder, so does a page that does not advance past
// args.StartAfter, or one with more to come whose last key can't start the
// next page.
func (a *AccessTokensClient) list(ctx context.Context, op opScope, args ListAccessTokensArgs, checkOrder bool) (*ListAccessTokensResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateListFilters("access token", args.Prefix, args.StartAfter, args.Limit, accessTokenIDFilterProblem); err != nil {
		return nil, op.fail(err, 0)
	}
	path := "/access-tokens" + buildQuery(args.Prefix, args.StartAfter, args.Limit)

	return withRetries(ctx, op, a.client.retryConfig, a.client.logger, func(ctx context.Context) (*ListAccessTokensResponse, error) {
		httpClient := &httpClient{
			client:            a.client.httpClient,
			requestTimeout:    a.client.requestTimeout,
			connectionTimeout: a.client.connectionTimeout,
			baseURL:           a.client.baseURL,
			accessToken:       a.client.accessToken.reveal(),
			logger:            a.client.logger,
			compression:       a.client.compression,
		}

		var result ListAccessTokensResponse
		err := httpClient.request(ctx, "GET", path, nil, &result)
		if err != nil {
			return nil, err
		}
		if err := checkPage(result.AccessTokens, result.HasMore, args.StartAfter, accessTokenKey, accessTokenIDFilterProblem, checkOrder); err != nil {
			return nil, err
		}

		return &result, nil
	})
}

func accessTokenKey(token AccessTokenInfo) string { return string(token.ID) }

// ListAll lists every matching access token, fetching each page only when the
// range needs it. A page that fails ends iteration with its error.
func (a *AccessTokensClient) ListAll(ctx context.Context, args *ListAllAccessTokensArgs) iter.Seq2[AccessTokenInfo, error] {
	op := accountOp("list_all_access_tokens", true).on(a.client)
	var base ListAllAccessTokensArgs
	if args != nil {
		base = *args
	}
	return listAll(base.StartAfter, func(startAfter string) (listPage[AccessTokenInfo], error) {
		resp, err := a.list(ctx, op, ListAccessTokensArgs{Prefix: base.Prefix, StartAfter: startAfter}, true)
		if err != nil {
			return listPage[AccessTokenInfo]{}, err
		}
		return listPage[AccessTokenInfo]{items: resp.AccessTokens, hasMore: resp.HasMore}, nil
	}, accessTokenKey, keepAll[AccessTokenInfo])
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
		expiresAt := args.ExpiresAt.UTC()
		if year := expiresAt.Year(); year < 0 || year > 9999 {
			return nil, op.fail(newValidationError("access token expires_at year must be between 0000 and 9999"), 0)
		}
		args.ExpiresAt = &expiresAt
	}
	if basins := args.Scope.Basins; basins != nil && basins.Exact != nil && *basins.Exact != "" {
		if err := validateBasinName(BasinName(*basins.Exact)); err != nil {
			return nil, op.fail(err, 0)
		}
	}

	reqBody, err := snapshotBody(args)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return withDefiniteRetries(ctx, op, a.client.retryConfig, a.client.logger, func(ctx context.Context) (*IssueAccessTokenResponse, error) {
		httpClient := &httpClient{
			client:            a.client.httpClient,
			requestTimeout:    a.client.requestTimeout,
			connectionTimeout: a.client.connectionTimeout,
			baseURL:           a.client.baseURL,
			accessToken:       a.client.accessToken.reveal(),
			logger:            a.client.logger,
			compression:       a.client.compression,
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
			client:            a.client.httpClient,
			requestTimeout:    a.client.requestTimeout,
			connectionTimeout: a.client.connectionTimeout,
			baseURL:           a.client.baseURL,
			accessToken:       a.client.accessToken.reveal(),
			logger:            a.client.logger,
			compression:       a.client.compression,
		}

		err := httpClient.request(ctx, "DELETE", path, nil, nil)
		if err != nil {
			return nil, err
		}
		return &struct{}{}, nil
	})
	return deleteResult(err, ErrorCodeAccessTokenNotFound)
}

func validateAccessTokenID(id AccessTokenID) error {
	length := len(id)
	if length < 1 || length > 96 {
		return newValidationError("access token ID must be between 1 and 96 bytes")
	}
	if strings.ContainsRune(string(id), 0) {
		return newValidationError("access token ID must not contain NUL bytes")
	}
	if id == "." || id == ".." {
		return newValidationError(`access token ID must not be "." or ".."`)
	}
	return nil
}
