package s2

import (
	"context"
)

// LocationsClient lists the locations available to the account and gets or
// sets its default location. Use it through Client.Locations.
type LocationsClient struct {
	client *Client
}

// List locations available to the account.
func (l *LocationsClient) List(ctx context.Context) ([]LocationInfo, error) {
	op := accountOp("list_locations", true).on(l.client)
	if ctx == nil {
		ctx = context.Background()
	}

	return withRetries(ctx, op, l.client.retryConfig, l.client.logger, func(ctx context.Context) ([]LocationInfo, error) {
		httpClient := &httpClient{
			client:            l.client.httpClient,
			requestTimeout:    l.client.requestTimeout,
			connectionTimeout: l.client.connectionTimeout,
			baseURL:           l.client.baseURL,
			accessToken:       l.client.accessToken.reveal(),
			logger:            l.client.logger,
			compression:       l.client.compression,
		}

		var result []LocationInfo
		if err := httpClient.request(ctx, "GET", "/locations", nil, &result); err != nil {
			return nil, err
		}
		return result, nil
	})
}

// GetDefault returns the account's default location.
func (l *LocationsClient) GetDefault(ctx context.Context) (*LocationInfo, error) {
	op := accountOp("get_default_location", true).on(l.client)
	if ctx == nil {
		ctx = context.Background()
	}

	return withRetries(ctx, op, l.client.retryConfig, l.client.logger, func(ctx context.Context) (*LocationInfo, error) {
		httpClient := &httpClient{
			client:            l.client.httpClient,
			requestTimeout:    l.client.requestTimeout,
			connectionTimeout: l.client.connectionTimeout,
			baseURL:           l.client.baseURL,
			accessToken:       l.client.accessToken.reveal(),
			logger:            l.client.logger,
			compression:       l.client.compression,
		}

		var result LocationInfo
		if err := httpClient.request(ctx, "GET", "/locations/default", nil, &result); err != nil {
			return nil, err
		}
		return &result, nil
	})
}

// SetDefault sets the account's default location.
func (l *LocationsClient) SetDefault(ctx context.Context, location LocationName) (*LocationInfo, error) {
	op := accountOp("set_default_location", false).on(l.client)
	if ctx == nil {
		ctx = context.Background()
	}
	if location == "" {
		return nil, op.fail(newValidationError("location name cannot be empty"), 0)
	}

	return withRetries(ctx, op, l.client.retryConfig, l.client.logger, func(ctx context.Context) (*LocationInfo, error) {
		httpClient := &httpClient{
			client:            l.client.httpClient,
			requestTimeout:    l.client.requestTimeout,
			connectionTimeout: l.client.connectionTimeout,
			baseURL:           l.client.baseURL,
			accessToken:       l.client.accessToken.reveal(),
			logger:            l.client.logger,
			compression:       l.client.compression,
		}

		var result LocationInfo
		if err := httpClient.request(ctx, "PUT", "/locations/default", location, &result); err != nil {
			return nil, err
		}
		return &result, nil
	})
}
