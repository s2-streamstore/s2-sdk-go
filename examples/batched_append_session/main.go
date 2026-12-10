package main

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	basin := client.Basin("<your-basin>")
	if _, err := basin.Streams.Create(ctx, s2.CreateStreamArgs{Stream: "<your-stream>"}); err != nil {
		log.Printf("create stream (may already exist): %v", err)
	}

	stream := basin.Stream("<your-stream>")
	producer, err := stream.Producer(ctx, &s2.ProducerOptions{
		Linger:          new(1000 * time.Millisecond),
		MaxBatchRecords: new(100),
	})
	if err != nil {
		log.Fatalf("open producer: %v", err)
	}

	defer producer.Close()

	var wg sync.WaitGroup

	for i := range 5000 {
		wg.Add(1)

		go func(n int) {
			defer wg.Done()

			ticket, err := producer.Submit(ctx, s2.AppendRecord{
				Body: []byte(fmt.Sprintf("batched message #%d", n)),
			})
			if err != nil {
				log.Printf("submit error: %v", err)

				return
			}

			ack, err := ticket.Ack(ctx)
			if err != nil {
				log.Printf("ack error: %v", err)

				return
			}
			log.Printf("ack: seqNum=%d", ack.SeqNum)
		}(i + 1)

		time.Sleep(5 * time.Millisecond)
	}

	wg.Wait()
}
