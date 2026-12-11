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

	config, err := client.Basin(basinName).Streams.Reconfigure(context.Background(), s2.ReconfigureStreamArgs{
		Stream: streamName,
		Config: s2.StreamReconfiguration{
			RetentionPolicy: &s2.RetentionPolicy{Age: new(uint64(10 * 24 * 3600))},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	out, _ := json.MarshalIndent(config, "", "  ")
	fmt.Println(string(out))
}
