// Documentation examples for SDK Overview page.
//
// Run with: go run ./examples/docs_overview
// ANCHOR: create-client
package main

import (
	"log"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	basin := client.Basin("my-basin")
	_ = basin.Stream("my-stream")
}

// ANCHOR_END: create-client
