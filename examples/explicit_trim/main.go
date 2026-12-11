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
	ctx := context.Background()

	tail, err := stream.CheckTail(ctx)
	if err != nil {
		log.Fatal(err)
	}
	if tail.SeqNum == 0 {
		fmt.Println("Empty stream")
		return
	}

	if _, err := stream.Append(ctx, &s2.AppendInput{
		Records: []s2.AppendRecord{s2.NewTrimCommandRecord(tail.SeqNum-1, nil)},
	}); err != nil {
		log.Fatal(err)
	}
	fmt.Println("Trim requested")
}
