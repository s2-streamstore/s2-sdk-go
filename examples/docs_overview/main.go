// Documentation examples for SDK Overview page.
//
// Run with: go run ./examples/docs_overview
// ANCHOR: create-client
package main

import (
	"log"
	"os"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	client, err := s2.New(os.Getenv("S2_ACCESS_TOKEN"), nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	basin := client.Basin("my-basin")
	_ = basin.Stream("my-stream")
}

// ANCHOR_END: create-client
