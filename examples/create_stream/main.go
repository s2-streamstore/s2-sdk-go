package main

import (
	"context"
	"encoding/json"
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
	streamName := s2.StreamName(os.Getenv("S2_STREAM"))
	if streamName == "" {
		log.Fatal("S2_STREAM is required")
	}

	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatal(err)
	}
	basin := client.Basin(basinName)
	ctx := context.Background()

	streamInfo, err := basin.Streams.Create(ctx, s2.CreateStreamArgs{
		Stream: streamName,
		Config: &s2.StreamConfig{
			Timestamping: &s2.TimestampingConfig{Mode: new(s2.TimestampingModeClientRequire)},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	printJSON(streamInfo)

	streamConfig, err := basin.Streams.GetConfig(ctx, streamName)
	if err != nil {
		log.Fatal(err)
	}
	printJSON(streamConfig)
}

func printJSON(v any) {
	out, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(out))
}
