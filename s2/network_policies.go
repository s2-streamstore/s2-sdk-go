package s2

import (
	"context"
	"fmt"
	"iter"
	"net/url"
)

// NetworkPoliciesClient lists, creates, gets and deletes network policies.
// Use it through Client.NetworkPolicies.
type NetworkPoliciesClient struct {
	client *Client
}

func (n *NetworkPoliciesClient) http() *httpClient {
	return &httpClient{
		client:            n.client.httpClient,
		requestTimeout:    n.client.requestTimeout,
		connectionTimeout: n.client.connectionTimeout,
		baseURL:           n.client.baseURL,
		accessToken:       n.client.accessToken.reveal(),
		logger:            n.client.logger,
		compression:       n.client.compression,
	}
}

// List network policies.
func (n *NetworkPoliciesClient) List(ctx context.Context, args *ListNetworkPoliciesArgs) (*ListNetworkPoliciesResponse, error) {
	op := accountOp("list_network_policies", true).on(n.client)
	if args == nil {
		args = &ListNetworkPoliciesArgs{}
	}
	return n.list(ctx, op, *args, false)
}

// list makes one list call. An empty page with has_more set fails with a
// [ProtocolError]. With checkOrder, so does a page that does not advance past
// args.StartAfter, or one with more to come whose last key can't start the
// next page.
func (n *NetworkPoliciesClient) list(ctx context.Context, op opScope, args ListNetworkPoliciesArgs, checkOrder bool) (*ListNetworkPoliciesResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateListFilters("network policy", args.Prefix, args.StartAfter, args.Limit, networkPolicySlugFilterProblem); err != nil {
		return nil, op.fail(err, 0)
	}
	path := "/network-policies" + buildQuery(args.Prefix, args.StartAfter, args.Limit)

	return withRetries(ctx, op, n.client.retryConfig, n.client.logger, func(ctx context.Context) (*ListNetworkPoliciesResponse, error) {
		var result ListNetworkPoliciesResponse
		if err := n.http().request(ctx, "GET", path, nil, &result); err != nil {
			return nil, err
		}
		if err := checkPage(result.NetworkPolicies, result.HasMore, args.StartAfter, networkPolicyKey, networkPolicySlugFilterProblem, checkOrder); err != nil {
			return nil, err
		}
		return &result, nil
	})
}

// Policies are listed by slug, not by their full reference.
func networkPolicyKey(policy NetworkPolicyInfo) string { return policy.Slug }

// ListAll lists every matching network policy, fetching each page only when
// the range needs it. A page that fails ends iteration with its error.
func (n *NetworkPoliciesClient) ListAll(ctx context.Context, args *ListAllNetworkPoliciesArgs) iter.Seq2[NetworkPolicyInfo, error] {
	op := accountOp("list_all_network_policies", true).on(n.client)
	var base ListAllNetworkPoliciesArgs
	if args != nil {
		base = *args
	}
	return listAll(base.StartAfter, func(startAfter string) (listPage[NetworkPolicyInfo], error) {
		resp, err := n.list(ctx, op, ListNetworkPoliciesArgs{Prefix: base.Prefix, StartAfter: startAfter}, true)
		if err != nil {
			return listPage[NetworkPolicyInfo]{}, err
		}
		return listPage[NetworkPolicyInfo]{items: resp.NetworkPolicies, hasMore: resp.HasMore}, nil
	}, networkPolicyKey, keepAll[NetworkPolicyInfo])
}

// Create a network policy.
// Policies are immutable; create a new one to change the restriction.
func (n *NetworkPoliciesClient) Create(ctx context.Context, args CreateNetworkPolicyArgs) (*NetworkPolicyInfo, error) {
	op := accountOp("create_network_policy", false).on(n.client)
	if ctx == nil {
		ctx = context.Background()
	}

	reqBody, err := snapshotBody(args)
	if err != nil {
		return nil, op.fail(err, 0)
	}
	return withDefiniteRetries(ctx, op, n.client.retryConfig, n.client.logger, func(ctx context.Context) (*NetworkPolicyInfo, error) {
		var result NetworkPolicyInfo
		if err := n.http().request(ctx, "POST", "/network-policies", reqBody, &result); err != nil {
			return nil, err
		}
		return &result, nil
	})
}

// Get a network policy by its slug or full `<slug>.<nonce>` reference.
func (n *NetworkPoliciesClient) Get(ctx context.Context, id string) (*NetworkPolicyInfo, error) {
	op := accountOp("get_network_policy", true).on(n.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateNetworkPolicyID(id); err != nil {
		return nil, op.fail(err, 0)
	}

	path := fmt.Sprintf("/network-policies/%s", url.PathEscape(id))

	return withRetries(ctx, op, n.client.retryConfig, n.client.logger, func(ctx context.Context) (*NetworkPolicyInfo, error) {
		var result NetworkPolicyInfo
		if err := n.http().request(ctx, "GET", path, nil, &result); err != nil {
			return nil, err
		}
		return &result, nil
	})
}

// Delete a network policy by its slug or full `<slug>.<nonce>` reference.
func (n *NetworkPoliciesClient) Delete(ctx context.Context, id string) error {
	op := accountOp("delete_network_policy", false).on(n.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateNetworkPolicyID(id); err != nil {
		return op.fail(err, 0)
	}

	path := fmt.Sprintf("/network-policies/%s", url.PathEscape(id))

	_, err := withRetries(ctx, op, n.client.retryConfig, n.client.logger, func(ctx context.Context) (*struct{}, error) {
		if err := n.http().request(ctx, "DELETE", path, nil, nil); err != nil {
			return nil, err
		}
		return &struct{}{}, nil
	})
	return deleteResult(err, ErrorCodeNetworkPolicyNotFound)
}

func validateNetworkPolicyID(id string) error {
	if id == "" {
		return newValidationError("network policy slug or reference must not be empty")
	}
	// url.PathEscape leaves '.' unescaped, so "." or ".." would normalize out
	// of the /network-policies/ path segment.
	if id == "." || id == ".." {
		return newValidationError(`network policy slug or reference must not be "." or ".."`)
	}
	return nil
}
