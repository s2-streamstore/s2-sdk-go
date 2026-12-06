package s2

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// spec: r1 C9, D5
func TestInvalidManagementInputsFailBeforeSending(t *testing.T) {
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints})
	client.httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("sent a request")
		return nil, errors.New("sent a request")
	})}
	streams := client.Basin("my-basin").Streams
	ctx := context.Background()
	negative := Ptr(-1)
	calls := map[string]func() error{
		"Basins.List negative limit": func() error {
			_, err := client.Basins.List(ctx, &ListBasinsArgs{Limit: negative})
			return err
		},
		"Streams.List negative limit": func() error {
			_, err := streams.List(ctx, &ListStreamsArgs{Limit: negative})
			return err
		},
		"AccessTokens.List negative limit": func() error {
			_, err := client.AccessTokens.List(ctx, &ListAccessTokensArgs{Limit: negative})
			return err
		},
		"NetworkPolicies.List negative limit": func() error {
			_, err := client.NetworkPolicies.List(ctx, &ListNetworkPoliciesArgs{Limit: negative})
			return err
		},
		"AccessTokens.Issue invalid scope basin": func() error {
			_, err := client.AccessTokens.Issue(ctx, IssueAccessTokenArgs{
				ID:    "tok",
				Scope: AccessTokenScope{Basins: &ResourceSet{Exact: Ptr("Not_A_Basin!")}},
			})
			return err
		},
		`Streams.Delete "."`:        func() error { return streams.Delete(ctx, ".") },
		`Streams.GetConfig ".."`:    func() error { _, err := streams.GetConfig(ctx, ".."); return err },
		`AccessTokens.Revoke ".."`:  func() error { return client.AccessTokens.Revoke(ctx, RevokeAccessTokenArgs{ID: ".."}) },
		"NetworkPolicies.Get empty": func() error { _, err := client.NetworkPolicies.Get(ctx, ""); return err },
		"NetworkPolicies.Delete empty": func() error {
			return client.NetworkPolicies.Delete(ctx, "")
		},
	}
	for name, call := range calls {
		var validation *ValidationError
		if err := call(); !errors.As(err, &validation) {
			t.Errorf("%s: got %v, want a ValidationError", name, err)
		}
	}
}

// spec: r1 D4
func TestIssueAccessTokenSendsExpiresAtInUTC(t *testing.T) {
	var body string
	client := newTestClient(t, &ClientOptions{Endpoints: testEndpoints})
	client.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		body = string(data)
		return jsonResponse(http.StatusCreated, "", `{"access_token":"t"}`), nil
	})}
	// 9999-12-31T23:30Z, which is year 10000 in this zone.
	expiresAt := time.Date(10000, 1, 1, 0, 30, 0, 0, time.FixedZone("", 3600))
	if _, err := client.AccessTokens.Issue(context.Background(), IssueAccessTokenArgs{ID: "tok", ExpiresAt: &expiresAt}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"expires_at":"9999-12-31T23:30:00Z"`) {
		t.Fatalf("got body %s, want expires_at in UTC", body)
	}
}
