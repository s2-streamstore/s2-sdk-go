package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func main() {
	basin := flag.String("basin", "", "Basin name")
	stream := flag.String("stream", "", "Stream name")
	flag.Parse()

	if *basin == "" || *stream == "" {
		fmt.Fprintln(os.Stderr, "Usage: starwars -basin <name> -stream <name>")
		os.Exit(1)
	}

	if err := run(context.Background(), *basin, *stream); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, basinName, streamName string) error {
	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin(basinName).Stream(s2.StreamName(streamName))

	readSession, err := stream.ReadSession(ctx, &s2.ReadOptions{Start: s2.ReadFromTailOffset(0)})
	if err != nil {
		return fmt.Errorf("read session: %w", err)
	}
	defer readSession.Close()

	producer, err := stream.Producer(ctx, &s2.ProducerOptions{
		Linger:          new(5 * time.Millisecond),
		MaxBatchRecords: new(100),
	})
	if err != nil {
		return fmt.Errorf("producer: %w", err)
	}
	defer producer.Close()

	go func() {
		if err := appendFrames(ctx, producer); err != nil {
			fmt.Fprintln(os.Stderr, "Append error:", err)
		}
	}()

	for readSession.Next() {
		os.Stdout.Write(readSession.Record().Body)
	}

	return readSession.Err()
}

func appendFrames(ctx context.Context, producer *s2.Producer) error {
	conn, err := net.Dial("tcp", "starwars.s2.dev:23")
	if err != nil {
		return err
	}
	defer conn.Close()

	buf := make([]byte, 4096)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			producer.Submit(ctx, s2.AppendRecord{Body: chunk})
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}
