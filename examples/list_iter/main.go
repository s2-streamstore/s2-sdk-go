package main

import (
	"context"
	"fmt"
	"log"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	fmt.Println("Basins:")
	for basin, err := range client.Basins.ListAll(ctx, &s2.ListAllBasinsArgs{Prefix: "h"}) {
		if err != nil {
			log.Fatalf("list basins: %v", err)
		}
		fmt.Printf("  - %s\n", basin.Name)
	}

	fmt.Println("Streams:")
	basin := client.Basin("hello-world")
	for stream, err := range basin.Streams.ListAll(ctx, nil) {
		if err != nil {
			log.Fatalf("list streams: %v", err)
		}
		fmt.Printf("  - %s\n", stream.Name)
	}

	fmt.Println("Access tokens:")
	for token, err := range client.AccessTokens.ListAll(ctx, nil) {
		if err != nil {
			log.Fatalf("list access tokens: %v", err)
		}
		fmt.Printf("  - %s\n", token.ID)
	}
}
