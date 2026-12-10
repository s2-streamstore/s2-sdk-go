/*
Go SDK for S2.

The Go SDK provides ergonomic wrappers and utilities to interact with the S2 API.

# Installation

	go get github.com/s2-streamstore/s2-sdk-go/s2@latest

# Authentication

Generate an authentication token by logging onto the web console at s2.dev.

# Quick Start

	package main

	import (
		"context"
		"fmt"
		"log"

		"github.com/s2-streamstore/s2-sdk-go/s2"
	)

	func main() {
		ctx := context.Background()
		client, err := s2.New("your-access-token", nil)
		if err != nil {
			log.Fatal(err)
		}

		stream := client.Basin("my-basin").Stream("my-stream")

		ack, err := stream.Append(ctx, &s2.AppendInput{
			Records: []s2.AppendRecord{
				{Body: []byte("first record")},
				{Body: []byte("second record")},
			},
		})
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("wrote records at seq %d\n", ack.Start.SeqNum)

		session, err := stream.ReadSession(ctx, &s2.ReadOptions{
			Start: s2.ReadFromSeqNum(0),
		})
		if err != nil {
			log.Fatal(err)
		}
		defer session.Close()

		for session.Next() {
			rec := session.Record()
			fmt.Printf("[%d] %s\n", rec.SeqNum, string(rec.Body))
		}
		if err := session.Err(); err != nil {
			log.Fatal(err)
		}
	}

# How the SDK is Organized

The SDK has three levels of clients:

  - [Client] — managing basins, access tokens, metrics, locations
  - [BasinClient] — managing streams within a basin
  - [StreamClient] — reading and writing records

The clients can be accessed like so:

	client, err := s2.New("token", nil)      // account level
	basin := client.Basin("my-basin")        // basin level
	stream := basin.Stream("my-stream")      // stream level

[New] fails with a [ValidationError] for an invalid token or option. [FromEnv]
reads the token and endpoints from S2_ACCESS_TOKEN, S2_ACCOUNT_ENDPOINT and
S2_BASIN_ENDPOINT. To connect somewhere other than S2 Cloud, such as s2-lite,
set [ClientOptions.Endpoints]:

	client, err := s2.New("token", &s2.ClientOptions{
		Endpoints: &s2.Endpoints{
			Account: "http://localhost:8080",
			Basin:   "http://localhost:8080",
		},
	})

Call [Client.Close] when you're done with a client. It aborts the client's
open sessions and calls, and closes its connections.

# Reading Records

Read session

	session, err := stream.ReadSession(ctx, &s2.ReadOptions{
		Start: s2.ReadFromSeqNum(0), // start from the beginning
		Wait:  new(uint32(30)),      // wait up to 30s for new records
	})
	if err != nil {
		log.Fatal(err)
	}
	defer session.Close()

	for session.Next() {
		rec := session.Record()
		// process rec
	}
	if err := session.Err(); err != nil {
		log.Fatal(err)
	}

	// resume from where you left off
	if seqNum, ok := session.NextSeqNum(); ok {
		fmt.Printf("next time, start from seq %d\n", seqNum)
	}

A session reads from the network only while you read from it, and doesn't
fetch records ahead of you. Read from a session on one goroutine at a time.

To read the records already in a stream and then stop, use UntilCaughtUp on a
new session. It stops once the session reaches the stream's tail and leaves the
session open, so you can keep reading new records with Next afterwards:

	for rec, err := range session.UntilCaughtUp() {
		if err != nil {
			log.Fatal(err)
		}
		// process rec
	}

To also see the heartbeats the server sends while a stream is quiet, use
Events. Each heartbeat holds the stream's tail:

	for event, err := range session.Events() {
		if err != nil {
			log.Fatal(err)
		}
		if event.Heartbeat != nil {
			// no new records; the session is caught up
			continue
		}
		// process event.Record
	}

Unary Read

	batch, err := stream.Read(ctx, &s2.ReadOptions{
		Start: s2.ReadFromSeqNum(0),
		Count: new(uint64(100)),
	})
	if err != nil {
		log.Fatal(err)
	}

	for _, rec := range batch.Records {
		fmt.Printf("[%d] %s\n", rec.SeqNum, rec.Body)
	}

# Writing Records

Append Session (pipelining)

	session, err := stream.AppendSession(ctx, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer session.Close()

	ticket, err := session.Submit(ctx, &s2.AppendInput{
		Records: []s2.AppendRecord{{Body: []byte("hello")}},
	})
	if err != nil {
		log.Fatal(err)
	}

	ack, err := ticket.Ack(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("written at seq %d\n", ack.Start.SeqNum)

Unary Append

	ack, err := stream.Append(ctx, &s2.AppendInput{
		Records: []s2.AppendRecord{
			{Body: []byte("hello")},
			{Body: []byte("world")},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("wrote %d records starting at seq %d\n",
		ack.End.SeqNum-ack.Start.SeqNum, ack.Start.SeqNum)

# Batching with Producer

Group records into batches by count, size, or a linger time:

	producer, _ := stream.Producer(ctx, &s2.ProducerOptions{
		Linger:          new(100 * time.Millisecond), // send after 100ms
		MaxBatchRecords: new(500),                    // or after 500 records
	})

	tickets := make([]*s2.RecordTicket, 0, 1000)
	for i := 0; i < 1000; i++ {
		ticket, err := producer.Submit(ctx, s2.AppendRecord{
			Body: []byte(fmt.Sprintf("record %d", i)),
		})
		if err != nil {
			log.Fatal(err)
		}
		tickets = append(tickets, ticket)
	}
	for _, ticket := range tickets {
		ack, err := ticket.Ack(ctx)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("seq: %d", ack.SeqNum)
	}
	if err := producer.Close(); err != nil {
		log.Fatal(err)
	}

# Managing Basins and Streams

Basins

	// Create a basin
	info, err := client.Basins.Create(ctx, s2.CreateBasinArgs{
		Basin: "my-basin",
	})

	// List basins
	for basin, err := range client.Basins.ListAll(ctx, nil) {
		if err != nil {
			return err
		}
		fmt.Println(basin.Name)
	}

	// Delete a basin
	client.Basins.Delete(ctx, "my-basin")

Streams

	basin := client.Basin("my-basin")

	// Create a stream
	info, err := basin.Streams.Create(ctx, s2.CreateStreamArgs{
		Stream: "my-stream",
		Config: &s2.StreamConfig{
			StorageClass: new("express"),
			RetentionPolicy: &s2.RetentionPolicy{
				Age: new(uint64(86400 * 7)), // keep for 7 days
			},
		},
	})

	// List streams
	for stream, err := range basin.Streams.ListAll(ctx, nil) {
		if err != nil {
			return err
		}
		fmt.Println(stream.Name)
	}

	// Delete a stream
	basin.Streams.Delete(ctx, "my-stream")

# Access Tokens

You can create scoped tokens for your applications:

	resp, err := client.AccessTokens.Issue(ctx, s2.IssueAccessTokenArgs{
		ID: "my-service",
		Scope: s2.AccessTokenScope{
			Basins: &s2.ResourceSet{Prefix: new("prod-")},
			OpGroups: &s2.PermittedOperationGroups{
				Stream: &s2.ReadWritePermissions{Read: true, Write: true},
			},
		},
	})
	fmt.Printf("token: %s\n", resp.AccessToken)

	// Revoke
	client.AccessTokens.Revoke(ctx, s2.RevokeAccessTokenArgs{ID: "my-service"})

A network policy restricts where a token may be used from:

	policy, err := client.NetworkPolicies.Create(ctx, s2.CreateNetworkPolicyArgs{
		Slug: "office",
		Policy: s2.NetworkPolicy{
			PublicNet: &s2.PublicNetPolicy{Cidrs: []string{"203.0.113.0/24"}},
		},
	})

	// Then set NetworkPolicy: policy.ID in IssueAccessTokenArgs.

# Error Handling

Every error the SDK returns implements [S2Error], and each kind of failure has
its own type: [*ServerError] for a non-2xx response, and [*ValidationError],
[*ConnectError], [*ConnectionLostError], [*TimeoutError], [*ProtocolError],
[*AbortedError], [*ClientClosedError], [*SessionClosedError] and
[*IndefiniteAppendError] for errors the SDK raises. [*SeqNumMismatchError],
[*FencingTokenMismatchError] and [*ReadUnwrittenError] are server errors that
carry extra details, and errors.As also finds the [*ServerError] inside them.
Match them with errors.As:

	ack, err := stream.Append(ctx, input)
	var serverErr *s2.ServerError
	if errors.As(err, &serverErr) {
		fmt.Printf("server error: %s (status %d, code %q)\n",
			serverErr.Message, serverErr.Status, serverErr.Code)
		if code, _ := serverErr.KnownCode(); code == s2.ErrorCodeStreamNotFound {
			// The stream doesn't exist.
		}
	}
	var s2Err s2.S2Error
	if errors.As(err, &s2Err) && s2Err.IsRetryable() && s2Err.HasNoSideEffects() {
		// Safe to try again.
	}

Canceling a call's context fails it with [*AbortedError], which wraps the
context's error. A session or [Producer] keeps the context it was opened
with. Canceling that context aborts the session or Producer and fails
everything still pending. Open one with a context that lasts as long as you
use it, and call Close to end it cleanly.

[s2.dev]: https://s2.dev
[S2]: https://s2.dev
*/
package s2
