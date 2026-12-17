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
	streamName := s2.StreamName(os.Getenv("S2_STREAM"))
	if streamName == "" {
		log.Fatal("S2_STREAM is required")
	}

	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatal(err)
	}
	stream := client.Basin(basinName).Stream(streamName)

	batch, err := stream.Read(context.Background(), &s2.ReadOptions{
		Start: s2.ReadFromTailOffset(1),
		Count: new(uint64(1)),
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, record := range batch.Records {
		fmt.Printf("[%d] %s\n", record.SeqNum, record.Body)
	}
}
