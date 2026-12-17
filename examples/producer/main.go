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

	producer, err := stream.Producer(ctx, nil)
	if err != nil {
		log.Fatal(err)
	}

	ticket1, err := producer.Submit(ctx, s2.AppendRecord{Body: []byte("lorem")})
	if err != nil {
		log.Fatal(err)
	}
	ticket2, err := producer.Submit(ctx, s2.AppendRecord{Body: []byte("ipsum")})
	if err != nil {
		log.Fatal(err)
	}

	if err := producer.Flush(ctx); err != nil {
		log.Fatal(err)
	}

	ack1, err := ticket1.Ack(ctx)
	if err != nil {
		log.Fatal(err)
	}
	ack2, err := ticket2.Ack(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("Record 1 seq num:", ack1.SeqNum)
	fmt.Println("Record 2 seq num:", ack2.SeqNum)

	if err := producer.Close(); err != nil {
		log.Fatal(err)
	}
}
