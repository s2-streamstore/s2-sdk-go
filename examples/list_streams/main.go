package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	basinName := os.Getenv("S2_BASIN")
	if basinName == "" {
		log.Fatal("S2_BASIN is required")
	}

	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatal(err)
	}

	page, err := client.Basin(basinName).Streams.List(context.Background(), &s2.ListStreamsArgs{Prefix: "my-"})
	if err != nil {
		log.Fatal(err)
	}
	for _, stream := range page.Streams {
		fmt.Println(stream.Name)
	}
	fmt.Println("More:", page.HasMore)
}
