package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"math"
	"os"
	"sync"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	client, err := s2.FromEnv(&s2.ClientOptions{
		Logger:         logger,
		RequestTimeout: new(12 * time.Second),
		RetryConfig: &s2.RetryConfig{
			MaxAttempts:       new(math.MaxInt),
			AppendRetryPolicy: s2.AppendRetryPolicyAll,
		},
	})
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin(os.Getenv("S2_BASIN")).Stream(s2.StreamName(os.Getenv("S2_STREAM")))

	session, err := stream.AppendSession(ctx, &s2.AppendSessionOptions{
		MaxUnackedBytes: new(uint64(1 << 20)), // the minimum: 1 MiB
	})
	if err != nil {
		log.Fatalf("open append session: %v", err)
	}

	defer session.Close()

	var wg sync.WaitGroup

	for i := range 10000 {
		body := fmt.Sprintf("message #%d", i+1)
		ticket, err := session.Submit(ctx, &s2.AppendInput{
			Records: []s2.AppendRecord{{Body: []byte(body)}},
		})

		if err != nil {
			log.Printf("submit error: %v", err)

			break
		}

		wg.Add(1)

		go func() {
			defer wg.Done()

			ack, err := ticket.Ack(ctx)
			if err != nil {
				log.Printf("ack error: %v", err)

				return
			}

			log.Printf("ack: end=%d tail=%d", ack.End.SeqNum, ack.Tail.SeqNum)
		}()
	}

	wg.Wait()
}
