package s2_test

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/s2-streamstore/s2-sdk-go/s2"
)

func ExampleStreamClient_ReadSession() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin("my-basin").Stream("my-stream")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	session, err := stream.ReadSession(ctx, &s2.ReadOptions{
		Start: s2.ReadFromSeqNum(0), // Start from beginning
		Wait:  new(uint32(10)),      // Wait up to 10s for new records
	})
	if err != nil {
		log.Fatalf("open read session: %v", err)
	}
	defer session.Close()

	for session.Next() {
		rec := session.Record()
		fmt.Printf("seq=%d body=%q\n", rec.SeqNum, string(rec.Body))
	}
	if err := session.Err(); err != nil {
		log.Fatalf("read session error: %v", err)
	}

	if next, ok := session.NextSeqNum(); ok {
		fmt.Printf("resume from seq=%d\n", next)
	}
}

func ExampleStreamClient_ReadBatchSession() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin("my-basin").Stream("my-stream")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	session, err := stream.ReadBatchSession(ctx, &s2.ReadOptions{Start: s2.ReadFromSeqNum(0)})
	if err != nil {
		log.Fatalf("open read batch session: %v", err)
	}
	defer session.Close()

	// Read the records already on the stream, a batch at a time.
	for batch, err := range session.UntilCaughtUp() {
		if err != nil {
			log.Fatalf("read batch session error: %v", err)
		}
		first, last := batch.Records[0], batch.Records[len(batch.Records)-1]
		fmt.Printf("records %d to %d\n", first.SeqNum, last.SeqNum)
	}
}

func ExampleStreamClient_AppendSession() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin("my-basin").Stream("my-stream")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		log.Fatalf("open append session: %v", err)
	}
	defer session.Close()

	ticket, err := session.Submit(ctx, &s2.AppendInput{
		Records: []s2.AppendRecord{
			{Body: []byte("hello")},
			{Body: []byte("world")},
		},
	})
	if err != nil {
		log.Fatalf("submit: %v", err)
	}

	ack, err := ticket.Ack(ctx)
	if err != nil {
		log.Fatalf("get ack: %v", err)
	}

	fmt.Printf("appended records %d to %d\n", ack.Start.SeqNum, ack.End.SeqNum)
}

func ExampleProducer() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin("my-basin").Stream("my-stream")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	producer, err := stream.Producer(ctx, &s2.ProducerOptions{
		Linger:          new(100 * time.Millisecond),
		MaxBatchRecords: new(500),
	})
	if err != nil {
		log.Fatalf("open producer: %v", err)
	}

	tickets := make([]*s2.RecordTicket, 0, 100)
	for i := range 100 {
		ticket, err := producer.Submit(ctx, s2.AppendRecord{
			Body: []byte(fmt.Sprintf("record %d", i)),
		})
		if err != nil {
			log.Fatalf("producer submit: %v", err)
		}
		tickets = append(tickets, ticket)
	}
	for _, ticket := range tickets {
		ack, err := ticket.Ack(ctx)
		if err != nil {
			log.Fatalf("ack error: %v", err)
		}
		fmt.Printf("ack: seqNum=%d\n", ack.SeqNum)
	}
	if err := producer.Close(); err != nil {
		log.Fatalf("close producer: %v", err)
	}
}

func ExampleTicket_Ack() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin("my-basin").Stream("my-stream")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		log.Fatalf("open append session: %v", err)
	}
	defer session.Close()

	ticket, err := session.Submit(ctx, &s2.AppendInput{
		Records: []s2.AppendRecord{
			{Body: []byte("first")},
			{Body: []byte("second")},
		},
	})
	if err != nil {
		log.Fatalf("submit append: %v", err)
	}

	ack, err := ticket.Ack(ctx)
	if err != nil {
		log.Fatalf("append failed: %v", err)
	}
	fmt.Printf("acknowledged records %d-%d\n", ack.Start.SeqNum, ack.End.SeqNum-1)
}

// Basins

func ExampleBasinsClient_Create() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	info, err := client.Basins.Create(ctx, s2.CreateBasinArgs{
		Basin: "my-new-basin",
		Config: &s2.BasinConfig{
			StreamCipher: new(s2.EncryptionAlgorithmAes256Gcm),
			DefaultStreamConfig: &s2.StreamConfig{
				StorageClass: new("standard"),
			},
		},
	})
	if err != nil {
		log.Fatalf("create basin: %v", err)
	}

	fmt.Printf("created basin: %s (created_at=%s)\n", info.Name, info.CreatedAt)
}

func ExampleBasinsClient_List() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	resp, err := client.Basins.List(ctx, &s2.ListBasinsArgs{
		Prefix: "my-",
		Limit:  new(10),
	})
	if err != nil {
		log.Fatalf("list basins: %v", err)
	}

	for _, basin := range resp.Basins {
		fmt.Printf("basin: %s (location=%s, created_at=%s)\n", basin.Name, locationName(basin.Location), basin.CreatedAt)
	}
	fmt.Printf("has more: %v\n", resp.HasMore)
}

func ExampleBasinsClient_ListAll() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	for basin, err := range client.Basins.ListAll(ctx, &s2.ListAllBasinsArgs{Prefix: "my-"}) {
		if err != nil {
			log.Fatalf("list basins: %v", err)
		}
		fmt.Printf("basin: %s (location=%s, created_at=%s)\n", basin.Name, locationName(basin.Location), basin.CreatedAt)
	}
}

func locationName(location *s2.LocationName) string {
	if location == nil {
		return ""
	}
	return string(*location)
}

func ExampleBasinsClient_GetConfig() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	config, err := client.Basins.GetConfig(ctx, "my-basin")
	if err != nil {
		log.Fatalf("get basin config: %v", err)
	}

	fmt.Printf("basin config: %+v\n", config)
}

func ExampleBasinsClient_Reconfigure() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	config, err := client.Basins.Reconfigure(ctx, s2.ReconfigureBasinArgs{
		Basin: "my-basin",
		Config: s2.BasinReconfiguration{
			CreateStreamOnAppend: new(true),
		},
	})
	if err != nil {
		log.Fatalf("reconfigure basin: %v", err)
	}

	fmt.Printf("basin config: %+v\n", config)
}

func ExampleBasinsClient_Delete() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	if err := client.Basins.Delete(ctx, "my-basin"); err != nil {
		log.Fatalf("delete basin: %v", err)
	}

	fmt.Println("basin deleted")
}

func ExampleStreamsClient_Create() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	basin := client.Basin("my-basin")
	ctx := context.Background()

	info, err := basin.Streams.Create(ctx, s2.CreateStreamArgs{
		Stream: "my-stream",
		Config: &s2.StreamConfig{
			StorageClass: new("express"),
			RetentionPolicy: &s2.RetentionPolicy{
				Age: new(uint64(86400 * 7)), // 7 days
			},
		},
	})
	if err != nil {
		log.Fatalf("create stream: %v", err)
	}

	fmt.Printf("created stream: %s\n", info.Name)
}

func ExampleStreamsClient_List() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	basin := client.Basin("my-basin")
	ctx := context.Background()

	resp, err := basin.Streams.List(ctx, &s2.ListStreamsArgs{
		Prefix: "events-",
		Limit:  new(10),
	})
	if err != nil {
		log.Fatalf("list streams: %v", err)
	}

	for _, stream := range resp.Streams {
		fmt.Printf("stream: %s (created=%s)\n", stream.Name, stream.CreatedAt)
	}
	fmt.Printf("has more: %v\n", resp.HasMore)
}

func ExampleStreamsClient_ListAll() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	basin := client.Basin("my-basin")
	ctx := context.Background()

	for stream, err := range basin.Streams.ListAll(ctx, &s2.ListAllStreamsArgs{Prefix: "events-"}) {
		if err != nil {
			log.Fatalf("list streams: %v", err)
		}
		fmt.Printf("stream: %s (created=%s)\n", stream.Name, stream.CreatedAt)
	}
}

func ExampleStreamsClient_GetConfig() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	basin := client.Basin("my-basin")
	ctx := context.Background()

	config, err := basin.Streams.GetConfig(ctx, "my-stream")
	if err != nil {
		log.Fatalf("get stream config: %v", err)
	}

	fmt.Printf("stream config: %+v\n", config)
}

func ExampleStreamsClient_Reconfigure() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	basin := client.Basin("my-basin")
	ctx := context.Background()

	config, err := basin.Streams.Reconfigure(ctx, s2.ReconfigureStreamArgs{
		Stream: "my-stream",
		Config: s2.StreamReconfiguration{
			RetentionPolicy: &s2.RetentionPolicy{
				Age: new(uint64(86400 * 30)),
			},
		},
	})
	if err != nil {
		log.Fatalf("reconfigure stream: %v", err)
	}

	fmt.Printf("stream config: %+v\n", config)
}

func ExampleStreamsClient_Delete() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	basin := client.Basin("my-basin")
	ctx := context.Background()

	if err := basin.Streams.Delete(ctx, "my-stream"); err != nil {
		log.Fatalf("delete stream: %v", err)
	}

	fmt.Println("stream deleted")
}

func ExampleStreamClient_CheckTail() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin("my-basin").Stream("my-stream")
	ctx := context.Background()

	tail, err := stream.CheckTail(ctx)
	if err != nil {
		log.Fatalf("check tail: %v", err)
	}

	fmt.Printf("tail: seq=%d ts=%d\n", tail.SeqNum, tail.Timestamp)
}

func ExampleBasinClient_StreamWithOptions() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	key, err := s2.NewEncryptionKey("AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=")
	if err != nil {
		log.Fatalf("new encryption key: %v", err)
	}

	stream, err := client.Basin("my-basin").StreamWithOptions("my-stream", &s2.StreamOptions{
		EncryptionKey: &key,
	})
	if err != nil {
		log.Fatalf("stream: %v", err)
	}
	_ = stream
}

func ExampleStreamClient_WithStreamConfig() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	base := client.Basin("my-basin").Stream("my-stream")
	// Derive a handle with a create-on-first-use stream configuration; base is unchanged.
	configured, err := base.WithStreamConfig(&s2.StreamConfig{
		RetentionPolicy: &s2.RetentionPolicy{Age: new(uint64(3600))},
	})
	if err != nil {
		log.Fatalf("with stream config: %v", err)
	}
	// Pass nil to derive a handle that omits s2-stream-config.
	cleared, err := configured.WithStreamConfig(nil)
	if err != nil {
		log.Fatalf("clear stream config: %v", err)
	}
	_, _ = configured, cleared
}

func ExampleStreamClient_WithEncryptionKey() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	key, err := s2.NewEncryptionKey("AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=")
	if err != nil {
		log.Fatalf("new encryption key: %v", err)
	}

	base := client.Basin("my-basin").Stream("my-stream")
	encrypted, err := base.WithEncryptionKey(&key)
	if err != nil {
		log.Fatalf("with encryption key: %v", err)
	}
	_ = encrypted
}

func ExampleStreamClient_Append() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin("my-basin").Stream("my-stream")
	ctx := context.Background()

	ack, err := stream.Append(ctx, &s2.AppendInput{
		Records: []s2.AppendRecord{
			{Body: []byte("hello world")},
		},
	})
	if err != nil {
		log.Fatalf("append: %v", err)
	}

	fmt.Printf("appended at seq=%d\n", ack.Start.SeqNum)
}

func ExampleStreamClient_Append_streamConfig() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	// Applied only if the basin has create-on-append enabled and an append creates the stream.
	stream, err := client.Basin("my-basin").StreamWithOptions("my-stream", &s2.StreamOptions{
		StreamConfig: &s2.StreamConfig{
			RetentionPolicy: &s2.RetentionPolicy{Age: new(uint64(3600))},
		},
	})
	if err != nil {
		log.Fatalf("stream: %v", err)
	}
	ctx := context.Background()

	ack, err := stream.Append(ctx, &s2.AppendInput{
		Records: []s2.AppendRecord{
			{Body: []byte("hello world")},
		},
	})
	if err != nil {
		log.Fatalf("append: %v", err)
	}

	fmt.Printf("appended at seq=%d\n", ack.Start.SeqNum)
}

func ExampleStreamClient_Read() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin("my-basin").Stream("my-stream")
	ctx := context.Background()

	batch, err := stream.Read(ctx, &s2.ReadOptions{
		Start: s2.ReadFromSeqNum(0),
		Count: new(uint64(100)),
	})
	if err != nil {
		log.Fatalf("read: %v", err)
	}

	for _, rec := range batch.Records {
		fmt.Printf("seq=%d body=%q\n", rec.SeqNum, string(rec.Body))
	}
}

func ExampleNewFenceCommandRecord() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin("my-basin").Stream("my-stream")
	ctx := context.Background()

	fenceRecord, err := s2.NewFenceCommandRecord("my-writer-id", nil)
	if err != nil {
		log.Fatalf("fence record: %v", err)
	}

	ack, err := stream.Append(ctx, &s2.AppendInput{
		Records: []s2.AppendRecord{fenceRecord},
	})
	if err != nil {
		log.Fatalf("fence: %v", err)
	}

	fmt.Printf("fence set at seq=%d\n", ack.Start.SeqNum)
}

func ExampleNewTrimCommandRecord() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	stream := client.Basin("my-basin").Stream("my-stream")
	ctx := context.Background()

	trimRecord := s2.NewTrimCommandRecord(1000, nil)

	ack, err := stream.Append(ctx, &s2.AppendInput{
		Records: []s2.AppendRecord{trimRecord},
	})
	if err != nil {
		log.Fatalf("trim: %v", err)
	}

	fmt.Printf("trim command at seq=%d\n", ack.Start.SeqNum)
}

func ExampleAccessTokensClient_Issue() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	resp, err := client.AccessTokens.Issue(ctx, s2.IssueAccessTokenArgs{
		ID: "my-service-token",
		Scope: s2.AccessTokenScope{
			Basins: &s2.ResourceSet{Prefix: new("my-")},
			OpGroups: &s2.PermittedOperationGroups{
				Stream: &s2.ReadWritePermissions{Read: true, Write: true},
			},
		},
	})
	if err != nil {
		log.Fatalf("issue token: %v", err)
	}

	fmt.Printf("issued token: %s\n", resp.AccessToken)
}

func ExampleAccessTokensClient_List() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	resp, err := client.AccessTokens.List(ctx, &s2.ListAccessTokensArgs{
		Prefix: "my-",
		Limit:  new(10),
	})
	if err != nil {
		log.Fatalf("list access tokens: %v", err)
	}

	for _, token := range resp.AccessTokens {
		fmt.Printf("token: %s\n", token.ID)
	}
	fmt.Printf("has more: %v\n", resp.HasMore)
}

func ExampleAccessTokensClient_ListAll() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	for token, err := range client.AccessTokens.ListAll(ctx, nil) {
		if err != nil {
			log.Fatalf("list tokens: %v", err)
		}
		fmt.Printf("token: %s\n", token.ID)
	}
}

func ExampleAccessTokensClient_Revoke() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	ctx := context.Background()

	if err := client.AccessTokens.Revoke(ctx, s2.RevokeAccessTokenArgs{
		ID: "my-service-token",
	}); err != nil {
		log.Fatalf("revoke token: %v", err)
	}

	fmt.Println("token revoked")
}

func ExampleMetricsClient_Account() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	metrics, err := client.Metrics.Account(context.Background(), &s2.AccountMetricsArgs{
		Set: s2.AccountMetricSetActiveBasins,
	})
	if err != nil {
		log.Fatalf("account metrics: %v", err)
	}

	for _, m := range metrics.Values {
		if m.Scalar != nil {
			fmt.Printf("%s: %.0f %s\n", m.Scalar.Name, m.Scalar.Value, m.Scalar.Unit)
		}
	}
}

func ExampleMetricsClient_Basin() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	metrics, err := client.Metrics.Basin(context.Background(), &s2.BasinMetricsArgs{
		Basin: "my-basin",
		Set:   s2.BasinMetricSetStorage,
	})
	if err != nil {
		log.Fatalf("basin metrics: %v", err)
	}

	for _, m := range metrics.Values {
		if m.Scalar != nil {
			fmt.Printf("%s: %.0f %s\n", m.Scalar.Name, m.Scalar.Value, m.Scalar.Unit)
		}
	}
}

func ExampleMetricsClient_Stream() {
	client, err := s2.New("your-access-token", nil)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	metrics, err := client.Metrics.Stream(context.Background(), &s2.StreamMetricsArgs{
		Basin:  "my-basin",
		Stream: "my-stream",
		Set:    s2.StreamMetricSetStorage,
	})
	if err != nil {
		log.Fatalf("stream metrics: %v", err)
	}

	for _, m := range metrics.Values {
		if m.Scalar != nil {
			fmt.Printf("%s: %.0f %s\n", m.Scalar.Name, m.Scalar.Value, m.Scalar.Unit)
		}
	}
}
