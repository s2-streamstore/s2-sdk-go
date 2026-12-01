# Migration Guide from old to new s2 go sdk

## Upgrading to v0.30.0

### Validation and protocol errors

Invalid input now fails with `*s2.ValidationError`, and a response or session message the SDK can't use fails with `*s2.ProtocolError`. Most of these used to be `*s2.S2Error` values with `Origin` set to `"sdk"` and the code `VALIDATION` or `PROTOCOL`. A few, such as a `nil` metrics argument or an append batch larger than the session's inflight byte limit, were plain errors.

`errors.As(err, &s2Err)` with `*s2.S2Error` no longer matches them, and their `Error()` text is now just the message.

#### Before
```go
var s2Err *s2.S2Error
if errors.As(err, &s2Err) && s2Err.Code == "VALIDATION" {
    // ...
}
```

#### After
```go
var validationErr *s2.ValidationError
if errors.As(err, &validationErr) {
    // ...
}
```

### Timeouts

An SDK timeout now fails with `*s2.TimeoutError`. That covers a unary request that runs past `RequestTimeout`, an append session waiting for an ack, and a read session waiting for its response or its next message. Before:
- The session timeouts were `*s2.S2Error` values with status 408 and the code `REQUEST_TIMEOUT` or `TIMEOUT`.
- A unary request that timed out waiting for its response failed with the raw `net/http` error, and one that timed out reading its body failed with a `CONNECTION_LOST` `*s2.S2Error`.

Timeouts are still retried. The unused `ErrTimeout` sentinel is gone. A 408 sent by the server is still an `*s2.S2Error`.

#### Before
```go
var s2Err *s2.S2Error
if errors.As(err, &s2Err) && s2Err.Status == 408 {
    // ...
}
```

#### After
```go
var timeoutErr *s2.TimeoutError
var s2Err *s2.S2Error
if errors.As(err, &timeoutErr) || (errors.As(err, &s2Err) && s2Err.Status == 408) {
    // ...
}
```

## Client Initialization

### Before
```go
import "github.com/s2-streamstore/s2-sdk-go/s2"

client, err := s2.NewClient(
    authToken,
    s2.WithEndpoints(s2.EndpointsForCloud(s2.CloudAWS)),
    s2.WithConnectTimeout(3*time.Second),
    s2.WithMaxAttempts(3),
)
```

### After
```go
import "github.com/s2-streamstore/s2-sdk-go/s2"

client := s2.New(authToken, &s2.ClientOptions{
    BaseURL:           s2.DefaultBaseURL,
    ConnectionTimeout: 3 * time.Second,
    RetryConfig: &s2.RetryConfig{
        MaxAttempts: 3,
    },
})

// Or from environment variables (S2_ACCESS_TOKEN, S2_ACCOUNT_ENDPOINT, S2_BASIN_ENDPOINT)
client := s2.NewFromEnvironment(nil)
```

## Basin and Stream Clients

### Before
```go
basinClient, err := client.BasinClient("my-basin")
if err != nil {
    return err
}

streamClient := basinClient.StreamClient("my-stream")
```

### After
```go
basinClient := client.Basin("my-basin")
streamClient := basinClient.Stream("my-stream")
```

## Account Operations

### Before
```go
// List basins
resp, err := client.ListBasins(ctx, &s2.ListBasinsRequest{})

// Create basin
info, err := client.CreateBasin(ctx, &s2.CreateBasinRequest{
    Basin: "my-basin",
})
```

### After
```go
// List basins
iter := client.Basins.Iter(ctx, nil)
for iter.Next() {
    basin := iter.Value()
    // ...
}
if err := iter.Err(); err != nil {
    return err
}

// Create basin
info, err := client.Basins.Create(ctx, s2.CreateBasinArgs{
    Basin: "my-basin",
})
```

## Stream Operations

### Before
```go
// List streams
resp, err := basinClient.ListStreams(ctx, &s2.ListStreamsRequest{})

// Create stream
info, err := basinClient.CreateStream(ctx, &s2.CreateStreamRequest{
    Stream: "my-stream",
})
```

### After
```go
// List streams
iter := basinClient.Streams.Iter(ctx, nil)
for iter.Next() {
    stream := iter.Value()
    // ...
}

// Create stream
info, err := basinClient.Streams.Create(ctx, s2.CreateStreamArgs{
    Stream: "my-stream",
})
```

## Reading Records

### Before
```go
recv, err := streamClient.ReadSession(ctx, &s2.ReadSessionRequest{
    Start: s2.ReadStartSeqNum(0),
})
if err != nil {
    return err
}

for {
    output, err := recv.Recv()
    if err != nil {
        return err
    }

    switch o := output.(type) {
    case s2.ReadOutputBatch:
        for _, record := range o.Records {
            // process record
        }
    }
}
```

### After
```go
session, err := streamClient.ReadSession(ctx, &s2.ReadOptions{
    SeqNum: s2.Ptr(uint64(0)),
})
if err != nil {
    return err
}
defer session.Close()

for session.Next() {
    record := session.Record()
    // process record
}
if err := session.Err(); err != nil {
    return err
}
```

## Appending Records

### Unary Append

#### Before
```go
output, err := streamClient.Append(ctx, &s2.AppendInput{
    Records: []s2.AppendRecord{{Body: []byte("hello")}},
})
```

#### After
```go
output, err := streamClient.Append(ctx, &s2.AppendInput{
    Records: []s2.AppendRecord{{Body: []byte("hello")}},
})
```

### Streaming Append Session

#### Before
```go
sender, receiver, err := streamClient.AppendSession(ctx)
if err != nil {
    return err
}

// Send
err = sender.Send(&s2.AppendInput{
    Records: []s2.AppendRecord{{Body: []byte("hello")}},
})

// Receive acks
output, err := receiver.Recv()
```

#### After
```go
session, err := streamClient.AppendSession(ctx, nil)
if err != nil {
    return err
}
defer session.Close()

// Submit batch and wait for ack
future, err := session.Submit(&s2.AppendInput{
    Records: []s2.AppendRecord{{Body: []byte("hello")}},
})
if err != nil {
    return err
}

ticket, err := future.Wait(ctx)
if err != nil {
    return err
}

ack, err := ticket.Ack(ctx)
```

## Batching Records

### Before
```go
sender, _, err := streamClient.AppendSession(ctx)
if err != nil {
    return err
}

batchSender, err := s2.NewAppendRecordBatchingSender(
    sender,
    s2.WithLinger(5*time.Millisecond),
    s2.WithMatchSeqNum(0),
)
if err != nil {
    return err
}
defer batchSender.Close()

err = batchSender.Send(s2.AppendRecord{Body: []byte("hello")})
```

### After

**Option 1: Using Batcher directly**
```go
batcher := s2.NewBatcher(ctx, &s2.BatchingOptions{
    Linger:      5 * time.Millisecond,
    MatchSeqNum: s2.Ptr(uint64(0)),
})

// Consume batches concurrently; Batches is closed once the batcher is closed
// and its final batch has been received.
done := make(chan struct{})
go func() {
    defer close(done)
    for batch := range batcher.Batches() {
        // Send batch.Input to append session
        if _, err := session.Submit(batch.Input); err != nil {
            log.Printf("submit: %v", err)
        }
    }
}()

// Add records
err := batcher.Add(s2.AppendRecord{Body: []byte("hello")}, nil)

// Flush remaining records, then wait for the consumer to drain them
batcher.Close()
<-done
if err != nil {
    return err
}
```

**Option 2: Using Producer (managed batching + session)**
```go
// Create batcher and session first
batcher := s2.NewBatcher(ctx, &s2.BatchingOptions{
    Linger: 5 * time.Millisecond,
})
session, err := streamClient.AppendSession(ctx, nil)
if err != nil {
    return err
}

// Producer ties them together
producer := s2.NewProducer(ctx, batcher, session)
defer producer.Close()

// Submit records - batching handled automatically
future, err := producer.Submit(s2.AppendRecord{Body: []byte("hello")})
if err != nil {
    return err
}

ticket, err := future.Wait(ctx)
if err != nil {
    return err
}

ack, err := ticket.Ack(ctx)
```
