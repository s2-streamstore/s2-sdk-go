// Documentation examples for Configuration page.
//
// Run with: go run ./examples/docs_configuration
package main

import (
	"fmt"
	"log"
	"os"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	// Example: Custom endpoints (e.g., for s2-lite local dev)
	{
		// ANCHOR: custom-endpoints
		client, err := s2.New("local-token", &s2.ClientOptions{
			Endpoints: &s2.Endpoints{
				Account: "http://localhost:8080",
				Basin:   "http://localhost:8080",
			},
		})
		if err != nil {
			log.Fatalf("create client: %v", err)
		}
		// ANCHOR_END: custom-endpoints
		fmt.Printf("Created client with custom endpoints: %+v\n", client)
	}

	// Example: Endpoints from environment variables
	if os.Getenv("S2_ACCESS_TOKEN") != "" {
		// ANCHOR: env-endpoints
		// Reads S2_ACCESS_TOKEN and, optionally, S2_ACCOUNT_ENDPOINT and S2_BASIN_ENDPOINT.
		client, err := s2.FromEnv(nil)
		if err != nil {
			log.Fatalf("create client: %v", err)
		}
		// ANCHOR_END: env-endpoints
		fmt.Printf("Created client from environment: %+v\n", client)
	}

	// Example: Custom retry configuration
	{
		accessToken := os.Getenv("S2_ACCESS_TOKEN")
		if accessToken == "" {
			accessToken = "demo"
		}
		// ANCHOR: retry-config
		client, err := s2.New(accessToken, &s2.ClientOptions{
			RetryConfig: &s2.RetryConfig{
				MaxAttempts:  new(5),
				MinBaseDelay: new(100 * time.Millisecond),
				MaxBaseDelay: new(2 * time.Second),
			},
		})
		if err != nil {
			log.Fatalf("create client: %v", err)
		}
		// ANCHOR_END: retry-config
		fmt.Printf("Created client with retry config: %+v\n", client)
	}

	// Example: Custom timeout configuration
	{
		accessToken := os.Getenv("S2_ACCESS_TOKEN")
		if accessToken == "" {
			accessToken = "demo"
		}
		// ANCHOR: timeout-config
		client, err := s2.New(accessToken, &s2.ClientOptions{
			ConnectionTimeout: new(5 * time.Second),
			RequestTimeout:    new(10 * time.Second),
		})
		if err != nil {
			log.Fatalf("create client: %v", err)
		}
		// ANCHOR_END: timeout-config
		fmt.Printf("Created client with timeout config: %+v\n", client)
	}
}
