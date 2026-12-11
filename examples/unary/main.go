package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin(os.Getenv("S2_BASIN")).Stream(s2.StreamName(os.Getenv("S2_STREAM")))
	ack, err := stream.Append(ctx, &s2.AppendInput{
		Records: []s2.AppendRecord{
			{
				Headers: []s2.Header{s2.NewHeader("example", "unary-demo")},
				Body:    []byte("hello from unary append"),
			},
		},
	})
	if err != nil {
		log.Fatalf("append failed: %v", err)
	}
	log.Printf("append: start=%d end=%d tail=%d", ack.Start.SeqNum, ack.End.SeqNum, ack.Tail.SeqNum)

	batch, err := stream.Read(ctx, &s2.ReadOptions{
		Start: s2.ReadFromSeqNum(ack.Start.SeqNum),
		Count: new(uint64(5)),
	})
	if err != nil {
		log.Fatalf("read failed: %v", err)
	}

	log.Printf("read: %d record(s)", len(batch.Records))

	for _, rec := range batch.Records {
		fmt.Printf("  seq=%d body=%q headers=%q\n", rec.SeqNum, string(rec.Body), rec.Headers)
	}
}
