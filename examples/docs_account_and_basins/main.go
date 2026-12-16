// Documentation examples for Account and Basins page.
//
// Run with: go run ./examples/docs_account_and_basins
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	ctx := context.Background()
	basinName := os.Getenv("S2_BASIN")
	if basinName == "" {
		log.Fatal("S2_BASIN is required")
	}

	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	{
		// ANCHOR: basin-operations
		// List basins
		basins, _ := client.Basins.List(ctx, nil)

		// Create a basin
		client.Basins.Create(ctx, s2.CreateBasinArgs{Basin: "my-events"})

		// Get configuration
		config, _ := client.Basins.GetConfig(ctx, "my-events")

		// Delete
		client.Basins.Delete(ctx, "my-events")
		// ANCHOR_END: basin-operations
		fmt.Printf("Basins: %+v, config: %+v\n", basins, config)
	}

	basin := client.Basin(basinName)

	{
		// ANCHOR: stream-operations
		// List streams
		streams, _ := basin.Streams.List(ctx, &s2.ListStreamsArgs{Prefix: "user-"})

		// Create a stream
		// Optionally, set Config to a StreamConfig.
		basin.Streams.Create(ctx, s2.CreateStreamArgs{Stream: "user-actions"})

		// Get configuration
		config, _ := basin.Streams.GetConfig(ctx, "user-actions")

		// Delete
		basin.Streams.Delete(ctx, "user-actions")
		// ANCHOR_END: stream-operations
		fmt.Printf("Streams: %+v, config: %+v\n", streams, config)
	}

	// ANCHOR: access-token-basic
	// List tokens (returns metadata, not the secret)
	tokens, _ := client.AccessTokens.List(ctx, nil)

	// Issue a token scoped to streams under "users/1234/"
	expires := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	token, _ := client.AccessTokens.Issue(ctx, s2.IssueAccessTokenArgs{
		ID: "user-1234-rw-token",
		Scope: s2.AccessTokenScope{
			Basins:  &s2.ResourceSet{Prefix: new("")}, // all basins
			Streams: &s2.ResourceSet{Prefix: new("users/1234/")},
			OpGroups: &s2.PermittedOperationGroups{
				Stream: &s2.ReadWritePermissions{Read: true, Write: true},
			},
		},
		ExpiresAt: &expires,
	})

	// Revoke a token
	client.AccessTokens.Revoke(ctx, s2.RevokeAccessTokenArgs{ID: "user-1234-rw-token"})
	// ANCHOR_END: access-token-basic
	fmt.Printf("Tokens: %+v, issued: %+v\n", tokens, token)

	// ANCHOR: access-token-restricted
	_, err = client.AccessTokens.Issue(ctx, s2.IssueAccessTokenArgs{
		ID: "restricted-token",
		Scope: s2.AccessTokenScope{
			Basins:  &s2.ResourceSet{Exact: new("production")},
			Streams: &s2.ResourceSet{Prefix: new("logs/")},
			OpGroups: &s2.PermittedOperationGroups{
				Stream: &s2.ReadWritePermissions{Read: true},
			},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	// ANCHOR_END: access-token-restricted
	client.AccessTokens.Revoke(ctx, s2.RevokeAccessTokenArgs{ID: "restricted-token"})

	// Pagination examples - not executed by default
	if false {
		// ANCHOR: pagination
		// Iterate through all streams with automatic pagination
		for stream, err := range basin.Streams.ListAll(ctx, nil) {
			if err != nil {
				log.Fatal(err)
			}
			fmt.Println(stream.Name)
		}
		// ANCHOR_END: pagination

		// ANCHOR: pagination-filtering
		// List streams with a prefix filter
		for stream, err := range basin.Streams.ListAll(ctx, &s2.ListAllStreamsArgs{Prefix: "events/"}) {
			if err != nil {
				log.Fatal(err)
			}
			fmt.Println(stream.Name)
		}
		// ANCHOR_END: pagination-filtering

		// ANCHOR: pagination-deleted
		// Include streams that are being deleted
		for stream, err := range basin.Streams.ListAll(ctx, &s2.ListAllStreamsArgs{IncludeDeleted: true}) {
			if err != nil {
				log.Fatal(err)
			}
			fmt.Println(stream.Name, stream.DeletedAt)
		}
		// ANCHOR_END: pagination-deleted

		_ = storageClassesExample(ctx, client)
	}
}

func storageClassesExample(ctx context.Context, client *s2.Client) error {
	// ANCHOR: storage-classes
	locations, err := client.Locations.List(ctx)
	if err != nil {
		return err
	}
	config := s2.StreamConfig{StorageClass: new("express")}
	// ANCHOR_END: storage-classes
	fmt.Printf("Locations: %+v, config: %+v\n", locations, config)
	return nil
}
