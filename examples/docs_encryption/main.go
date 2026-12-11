// Documentation examples for Encryption page.
//
// Run with: go run ./examples/docs_encryption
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
	ctx := context.Background()
	basinName := s2.BasinName(os.Getenv("S2_BASIN"))
	if basinName == "" {
		log.Fatal("S2_BASIN is required")
	}

	client, err := s2.FromEnv(nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	basin := client.Basin(string(basinName))

	{
		// ANCHOR: basin-cipher
		_, err := client.Basins.Create(ctx, s2.CreateBasinArgs{
			Basin: basinName,
			Config: &s2.BasinConfig{
				StreamCipher: new(s2.EncryptionAlgorithmAegis256),
			},
		})
		if err != nil {
			log.Fatal(err)
		}

		_, err = client.Basins.Reconfigure(ctx, s2.ReconfigureBasinArgs{
			Basin: basinName,
			Config: s2.BasinReconfiguration{
				StreamCipher: new(s2.EncryptionAlgorithmAes256Gcm),
			},
		})
		if err != nil {
			log.Fatal(err)
		}
		// ANCHOR_END: basin-cipher
	}

	streamName := fmt.Sprintf("docs-encryption-%d", time.Now().UnixMilli())
	basin.Streams.Create(ctx, s2.CreateStreamArgs{Stream: s2.StreamName(streamName)})

	{
		// ANCHOR: append-read
		key, err := s2.NewEncryptionKey(os.Getenv("S2_ENCRYPTION_KEY"))
		if err != nil {
			log.Fatalf("S2_ENCRYPTION_KEY: %v", err)
		}

		stream, err := basin.StreamWithOptions(s2.StreamName(streamName), &s2.StreamOptions{
			EncryptionKey: &key,
		})
		if err != nil {
			log.Fatalf("stream: %v", err)
		}

		_, _ = stream.Append(ctx, &s2.AppendInput{
			Records: []s2.AppendRecord{
				{Body: []byte("top secret")},
			},
		})

		batch, _ := stream.Read(ctx, &s2.ReadOptions{
			Start: s2.ReadFromSeqNum(0),
			Count: new(uint64(10)),
		})
		// ANCHOR_END: append-read

		fmt.Printf("Encryption examples ok %d records\n", len(batch.Records))
	}

	// Cleanup
	basin.Streams.Delete(ctx, s2.StreamName(streamName))
	client.Basins.Delete(ctx, basinName)

	fmt.Println("Encryption examples completed")
}
