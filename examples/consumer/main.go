package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"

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

	// Stop on Ctrl-C.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	session, err := stream.ReadSession(ctx, &s2.ReadOptions{Start: s2.ReadFromSeqNum(0)})
	if err != nil {
		log.Fatal(err)
	}
	defer session.Close()

	for session.Next() {
		record := session.Record()
		fmt.Printf("[%d] %s\n", record.SeqNum, record.Body)
	}
	if err := session.Err(); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
