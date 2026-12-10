# Migration Guide from old to new s2 go sdk

## Upgrading from v0.29.0

### Errors

Every error the SDK returns now implements the `s2.S2Error` interface, and each kind of failure has its own type. Match them with `errors.As`.

- `S2Error` is an interface with `IsRetryable`, `HasNoSideEffects` and `RootCause`. To check for any SDK error, use a variable of type `s2.S2Error`, not `*s2.S2Error`.
- The old struct is now `*s2.ServerError`. It covers only non-2xx responses and a session's terminal error. Its `Origin` field and `IsNetworkError` are gone.
- Errors the SDK raises itself have their own types, and none carries a status or code: `*ValidationError`, `*ConnectError`, `*ConnectionLostError`, `*TimeoutError`, `*ProtocolError`, `*AbortedError`, `*SessionClosedError` and `*IndefiniteAppendError`. They used to be `*S2Error` values with made-up codes such as `VALIDATION`, `PROTOCOL`, `REQUEST_TIMEOUT` or `CONNECTION_LOST`, raw `net/http` errors, or sentinels.
- A 408 the server sends is still a `*ServerError`. A timeout the SDK detects is a `*TimeoutError`.
- Renamed:
  - `RangeNotSatisfiableError` is now `ReadUnwrittenError`, and its `Tail` is a `StreamPosition`.
  - `SeqNumMismatchError.ExpectedSeqNum` is now `AssignableSeqNum`.
  - `FencingTokenMismatchError.ExpectedFencingToken` is now `CurrentFencingToken`.
  - `AppendIndefiniteFailureError` is now `IndefiniteAppendError`, and `FinalAttemptError` is a method.
- Removed:
  - `ErrSessionClosed`: match `*SessionClosedError`, whose `Failure` method returns the session's failure, if any.
  - `ErrMaxAttemptsExhausted`: a call that runs out of attempts fails with its final attempt's error.
  - `ErrTimeout`: nothing returned it.
  - The package-level `HasNoSideEffects` function: call the method on the error.
- Canceling a context, or the context a session, Producer or `Batch` was opened with, fails with `*AbortedError`. It wraps the context's error, so `errors.Is(err, context.Canceled)` still holds.
- Messages now name the operation, basin, stream and attempts, such as `check_tail (basin=b, stream=s) after 3 attempts: ...`. Don't parse them.
- SDK errors are logged at debug level only.

#### Before
```go
var s2Err *s2.S2Error
if errors.As(err, &s2Err) && s2Err.Code == "VALIDATION" {
    // invalid input
}
if errors.As(err, &s2Err) && s2Err.IsRetryable() {
    // retry
}
if errors.Is(err, s2.ErrSessionClosed) {
    // the session closed
}
```

#### After
```go
var validationErr *s2.ValidationError
if errors.As(err, &validationErr) {
    // invalid input
}
var s2Err s2.S2Error
if errors.As(err, &s2Err) && s2Err.IsRetryable() {
    // retry
}
var closed *s2.SessionClosedError
if errors.As(err, &closed) {
    // the session closed; closed.Failure() says why, if it failed
}
```

### Creating a client

- `New` returns `(*Client, error)` and fails with `*ValidationError` instead of panicking.
- `NewFromEnvironment` is now `FromEnv`, which also returns an error. It fails if `ClientOptions.Endpoints` is set while the endpoint variables are.
- `ClientOptions.Endpoints` replaces `BaseURL` and `MakeBasinBaseURL`. An endpoint is a host with an optional `http://` or `https://`, port and trailing `/`. Paths are no longer allowed, and the SDK adds `/v1` itself. A basin endpoint that starts with `{basin}.` gets the basin name in its place.
- An endpoint without a scheme uses https, including `localhost`. Write `http://localhost:8080` for a local s2-lite.
- `EndpointsFromEnv` replaces `LoadConfigFromEnv`. `Config` and `DefaultBaseURL` are removed.
- `RetryConfig.MinBaseDelay` and `MaxBaseDelay` are `*time.Duration`, so 0 is a valid delay. Leave them nil for the defaults.
- `RequestTimeout` and `ConnectionTimeout` are `*time.Duration`, and `RetryConfig.MaxAttempts` is an `*int`. Leave them nil for the defaults, or write `new(10 * time.Second)` or `new(5)`. Before, 0 meant the default; now it fails with `*ValidationError`.
- A basin endpoint that starts with `{basin}.` no longer sends the `s2-basin` header. Any other basin endpoint does.
- Endpoint values are no longer trimmed, so surrounding whitespace fails. These rules also apply to `S2_ACCOUNT_ENDPOINT` and `S2_BASIN_ENDPOINT`, including in s2-bentobox.
- Invalid settings fail construction: a timeout that isn't positive, `MaxAttempts` below 1, unknown `Compression` or `AppendRetryPolicy` values, and a min delay above the max. A delay you leave unset counts at its default, so `MaxBaseDelay` below 100ms fails unless you also set `MinBaseDelay`, and `MinBaseDelay` above 1s fails unless you also set `MaxBaseDelay`. A stream handle's retry settings, `StreamOptions.RetryConfig`, are checked the same way, against the client's, when `StreamWithOptions` is called.

#### Before
```go
client := s2.New(token, &s2.ClientOptions{
    BaseURL:          "http://localhost:8080",
    MakeBasinBaseURL: func(string) string { return "http://localhost:8080" },
    RetryConfig:      &s2.RetryConfig{MinBaseDelay: 10 * time.Millisecond},
})
```

#### After
```go
client, err := s2.New(token, &s2.ClientOptions{
    Endpoints:   &s2.Endpoints{Account: "http://localhost:8080", Basin: "http://localhost:8080"},
    RetryConfig: &s2.RetryConfig{MinBaseDelay: new(10 * time.Millisecond)},
})
if err != nil {
    return err
}
```

### Closing a client and connections

- Call `Client.Close` when you're done with a client. It stops the client's sessions and any calls still running, and closes its connections. Calls made after `Close` fail with `*ClientClosedError`.
- If you don't set `ClientOptions.HTTPClient`, unary calls now use the same connections as sessions:
  - Changes you make to `http.DefaultTransport` no longer apply to the SDK. Set `ClientOptions.HTTPClient` instead.
  - Requests use HTTP/2. If you connect to a plain `http://` endpoint that only supports HTTP/1.1, requests to it will fail. s2-lite supports HTTP/2.
  - `HTTPS_PROXY` and `HTTP_PROXY` are ignored. To use a proxy, set `ClientOptions.HTTPClient` with a transport that has `Proxy` set. Sessions will use it too.

### Read sessions

- A read session now reads from the network only while you read from it, with `Next`, `UntilCaughtUp` or `Events`. It sends no request until you first do, and it doesn't fetch records ahead of you. Read from one goroutine at a time; `Close` and canceling the context still work from any goroutine.
- `CaughtUp()` and `CaughtUpFuture` are removed. Use `UntilCaughtUp()`, which iterates records until the session is caught up with the stream's tail, then stops and leaves the session open. If the session fails or is aborted while it isn't caught up, every `UntilCaughtUp` loop yields that error, like `Next` and `Err`.
- `IsCaughtUp()` keeps its value after the session ends, and a reconnect no longer resets it.
- A `416` response no longer changes the next read position (now `NextSeqNum()`), `LastObservedTail()`, or `IsCaughtUp()`. It always ends the session with an error, `*ReadUnwrittenError` when the response includes the tail, even on a request that resumes after a retry. Before, a resumed `416` could end the session with no error.
- If you start at a sequence number without `Clamp`, `NextSeqNum()` returns that number before you read anything. For other starts it reports false until the server reports a position.
- `Read` and `ReadSession` fail with `*ValidationError` if `Count` or `Bytes` is 0.
- `ReadOptions.IgnoreCommandRecords` is removed, as reads return each batch as the server sent it. To skip command records, check `record.IsCommandRecord()`.
- `IsOpen()` is new and reports whether the session can still return records.
- `ReadOptions.RetryPolicy` is new. `ReadRetryPolicyUnbounded` makes `Read` and `ReadSession` ignore `RetryConfig.MaxAttempts` and retry every retryable failure. The default, `ReadRetryPolicyBudgeted`, keeps the old behavior.

#### Before
```go
tail, err := session.CaughtUp().Wait(ctx)
```

#### After
```go
for rec, err := range session.UntilCaughtUp() {
    if err != nil {
        return err
    }
    // process rec
}
if session.IsCaughtUp() {
    tail := session.LastObservedTail()
    // use tail
}
```

If a stop condition such as `Count` ends the session first, the loop ends with no error and `IsCaughtUp()` is false.

### Append sessions

- `Submit` takes a context and returns the ticket directly: `Submit(ctx, input) (*Ticket, error)`. It waits for capacity and accepts the batch before it returns. `SubmitFuture` is gone, and `BatchSubmitTicket` is now `Ticket`.
- Canceling `ctx` while `Submit` waits accepts nothing and returns `*AbortedError`. If the session is closing or closed, `Submit` fails with `*SessionClosedError`.
- `AppendSessionOptions.MaxInflightBytes` is now `MaxUnackedBytes`, a `*uint64`. Leave it nil for the default of 5 MiB; 0 fails with `*ValidationError`. `MaxInflightBatches` is removed; capacity is limited by bytes only.
- `LastAckedPosition()` is removed. `State()` returns a snapshot of the session, with every field from the same moment: `Status` (open, closing, closed or failed), `Failure` once it has failed, `UnackedBytes`, `UnackedBatches`, `AckedBatches`, and `LastAck`.

#### Before
```go
future, err := session.Submit(input)
if err != nil {
    return err
}
ticket, err := future.Wait(ctx)
if err != nil {
    return err
}
ack, err := ticket.Ack(ctx)
```

#### After
```go
ticket, err := session.Submit(ctx, input)
if err != nil {
    return err
}
ack, err := ticket.Ack(ctx)
```

### Producer

- `stream.Producer(ctx, opts)` opens a Producer and the append session it owns. It replaces `NewProducer(ctx, batcher, session)`. `ProducerOptions` holds the batching options and `MaxUnackedBytes`, and invalid options fail with `*ValidationError`. Retries and stream config are set on the stream handle (see [Stream handles](#stream-handles)). `MaxUnackedBytes` must be at least twice `MaxBatchBytes`.
- Batching options are renamed, in `ProducerOptions` and `BatchingOptions` alike: `MaxRecords` is now `MaxBatchRecords`, `MaxMeteredBytes` is now `MaxBatchBytes`, and `Linger` is a `*time.Duration`, so `new(time.Duration(0))` sends each batch without waiting, though records submitted together can still share a batch. Before, a `Linger` of 0 meant the default. `MaxBatchRecords` is an `*int`, and `MaxBatchBytes` and `ProducerOptions.MaxUnackedBytes` are `*uint64`; leave them nil for the defaults, since 0 fails with `*ValidationError`. `ChannelBuffer` is gone.
- `Close` closes the session too. Canceling `ctx` aborts both.
- `Submit` takes a context and returns the ticket directly: `Submit(ctx, record) (*RecordTicket, error)`. `RecordSubmitFuture` is gone, and `RecordSubmitTicket` is now `RecordTicket`.
- `IndexedAppendAck` is now `RecordAck`, with `SeqNum` and `Batch` fields in place of the `SeqNum()` and `BatchAppendAck()` methods.
- `State()` returns a snapshot of the Producer, like an append session's, with `UnackedRecords` and `AckedRecords` in place of the batch counts.

#### Before
```go
session, err := stream.AppendSession(ctx, nil)
if err != nil {
    return err
}
defer session.Close()
batcher := s2.NewBatcher(ctx, &s2.BatchingOptions{MaxRecords: 500})
producer := s2.NewProducer(ctx, batcher, session)
defer producer.Close()

future, err := producer.Submit(s2.AppendRecord{Body: []byte("hello")})
if err != nil {
    return err
}
ticket, err := future.Wait(ctx)
if err != nil {
    return err
}
ack, err := ticket.Ack(ctx)
seqNum := ack.SeqNum()
```

#### After
```go
producer, err := stream.Producer(ctx, &s2.ProducerOptions{MaxBatchRecords: new(500)})
if err != nil {
    return err
}
defer producer.Close()

ticket, err := producer.Submit(ctx, s2.AppendRecord{Body: []byte("hello")})
if err != nil {
    return err
}
ack, err := ticket.Ack(ctx)
seqNum := ack.SeqNum
```

### Batching

- `Batch(ctx, records, opts)` replaces `Batcher`. Send records on a channel, close it at the end of input, and range over the result for batches. Each batch is an `*AppendInput`, and `BatchOutput` is gone.
- Invalid options fail with `*ValidationError` when `Batch` is called. `NewBatcher` panicked on a negative linger and quietly clamped other values.
- `Batch` reads no records while you handle a batch, so it needs no `Flush`, `Close` or `ChannelBuffer`. Breaking out of the range stops it.
- New: `BatchIter` batches an `iter.Seq[AppendRecord]` without linger, and `BatchAccumulator` builds batches one record at a time.

#### Before
```go
batcher := s2.NewBatcher(ctx, &s2.BatchingOptions{MaxRecords: 500})
go func() {
    for _, record := range records {
        if err := batcher.Add(record, nil); err != nil {
            break
        }
    }
    batcher.Close()
}()
for batch := range batcher.Batches() {
    if _, err := session.Submit(batch.Input); err != nil {
        return err
    }
}
```

#### After
```go
ctx, cancel := context.WithCancel(ctx)
defer cancel() // stops the sender if we return early
ch := make(chan s2.AppendRecord)
go func() {
    defer close(ch)
    for _, record := range records {
        select {
        case ch <- record:
        case <-ctx.Done():
            return
        }
    }
}()
batches, err := s2.Batch(ctx, ch, &s2.BatchingOptions{MaxBatchRecords: new(500)})
if err != nil {
    return err
}
for batch, err := range batches {
    if err != nil {
        return err
    }
    if _, err := session.Submit(ctx, batch); err != nil {
        return err
    }
}
```

If the records are already in a slice, `s2.BatchIter(slices.Values(records), opts)` needs no channel.

### Listing all basins, streams, access tokens, and network policies

- `ListAll(ctx, args)` replaces `Iter`, and returns an `iter.Seq2` you range over. `BasinsIterator`, `StreamsIterator`, `AccessTokenIterator` and `NetworkPolicyIterator` are gone.
- `ListAll` takes its own args, such as `ListAllBasinsArgs`, with `Prefix` and `StartAfter` but no `Limit`. `IncludeDeleted` moves from `ListBasinsArgs` and `ListStreamsArgs` to `ListAllBasinsArgs` and `ListAllStreamsArgs`.
- `ListAll` yields a `*ProtocolError` and stops if the server returns a page that does not move past the `StartAfter` sent for it.
- `List` and `ListAll` fail with `*ValidationError`, before any request, if `Prefix` or `StartAfter` could not be part of a valid name. For example, a basin prefix must be at most 48 bytes and use only lowercase letters, numbers, and hyphens, starting with a letter or number.

#### Before
```go
it := client.Basins.Iter(ctx, &s2.ListBasinsArgs{Prefix: "my-"})
for it.Next() {
    fmt.Println(it.Value().Name)
}
if err := it.Err(); err != nil {
    return err
}
```

#### After
```go
for basin, err := range client.Basins.ListAll(ctx, &s2.ListAllBasinsArgs{Prefix: "my-"}) {
    if err != nil {
        return err
    }
    fmt.Println(basin.Name)
}
```

### Numbers and dates

- `s2.ReadFromTailOffset` takes a `uint64`, and `ReadOptions.Wait` is a `*uint32`. `RetentionPolicy.Age` and `MinAgeSecs` are `*uint64`. Use `new(uint64(n))` or `new(uint32(n))`. Check variables for negative values before converting them, since `uint64(x)` turns a negative `x` into a huge number.
- `s2.Ptr`, `s2.Uint64`, `s2.Uint32`, `s2.String` and `s2.Bool` are removed. Go 1.26's `new` takes a value, so write `new(uint64(5))`, `new(5 * time.Millisecond)` or `new("prefix-")` instead.
- Appending a batch whose `MatchSeqNum` plus its number of records is past the largest `uint64` fails with `*ValidationError`.
- Metrics `Start` and `End` are `*time.Time`. Any fraction of a second is dropped, and a time before 1970 or at or after `2106-02-07T06:28:16Z` fails with `*ValidationError`.
- `MetricSample` has `Timestamp time.Time` and `Value float64` fields, in place of a `[2]float64`. If the server returns a timestamp outside that range, or a sample that is not a timestamp and a value, the metrics call fails with `*ProtocolError`.

#### Before
```go
now := time.Now().Unix()
start := now - 3600
metrics, err := client.Metrics.Account(ctx, &s2.AccountMetricsArgs{
    Set: s2.AccountMetricSetAccountOps, Start: &start, End: &now,
})
// metrics.Values[0].Accumulation.Values[0][0] is Unix seconds
```

#### After
```go
now := time.Now()
start := now.Add(-time.Hour)
metrics, err := client.Metrics.Account(ctx, &s2.AccountMetricsArgs{
    Set: s2.AccountMetricSetAccountOps, Start: &start, End: &now,
})
// metrics.Values[0].Accumulation.Values[0].Timestamp is a time.Time
```

### Kinds added by the server later

- `Metric`, `RetentionPolicy`, `ResourceSet`, `PrivateNet`, `PublicNetPolicy` and `PrivateNetPolicy` have an `Unknown` field. When the server returns a kind this SDK version does not recognize, `Unknown` holds its name and no other field is set. Before, every field was left unset.
- Sending a value with `Unknown` set, such as a stream config read back from the server, fails with `*ValidationError` before any request.
- A metric set that is not one of the `AccountMetricSet`, `BasinMetricSet` or `StreamMetricSet` constants fails with `*ValidationError`. A `TimeseriesInterval` the SDK does not recognize is sent as given, where before it failed. The basin and stream storage sets no longer check the interval, so the server decides.
- `Metric.Record` holds the new `RecordMetric`, which the `AccountMetricSetTokenActivity` set returns for the access tokens in `AccountMetricsArgs.TokenIDs`.

### Stream handles

- `StreamWithOptions` returns `(*StreamClient, error)`. It fails with `*ValidationError` for an empty name, an empty encryption key, or an invalid option. Before, it panicked.
- `Stream("")` no longer panics. Calls through the handle fail with `*ValidationError`.
- Stream config moved to `StreamOptions.StreamConfig`. The `StreamConfig` fields on `AppendInput`, `ReadOptions` and `AppendSessionOptions` are removed. The config is sent on every append, read and check-tail through the handle, including each request of a session. Before, an append session ignored `AppendInput.StreamConfig`.
- Retry overrides moved to `StreamOptions.RetryConfig`. The `RetryConfig` field on `AppendSessionOptions` is removed. The override applies to every call and session on the handle, reads included.

#### Before
```go
stream := basin.StreamWithOptions("events", &s2.StreamOptions{EncryptionKey: &key})
session, err := stream.AppendSession(ctx, &s2.AppendSessionOptions{
    RetryConfig:  &s2.RetryConfig{MaxAttempts: 5},
    StreamConfig: &s2.StreamConfig{RetentionPolicy: &s2.RetentionPolicy{Age: s2.Int64(3600)}},
})
```

#### After
```go
stream, err := basin.StreamWithOptions("events", &s2.StreamOptions{
    EncryptionKey: &key,
    RetryConfig:   &s2.RetryConfig{MaxAttempts: new(5)},
    StreamConfig:  &s2.StreamConfig{RetentionPolicy: &s2.RetentionPolicy{Age: new(uint64(3600))}},
})
if err != nil {
    return err
}
session, err := stream.AppendSession(ctx, nil)
```

### Reading

- `ReadOptions.Start` replaces `SeqNum`, `Timestamp` and `TailOffset`. Set it with `s2.ReadFromSeqNum`, `s2.ReadFromTimestamp` or `s2.ReadFromTailOffset`. The zero value starts at the tail, as leaving all three unset did.
- `CheckTail` returns `(s2.StreamPosition, error)`. Before, it returned a `*TailResponse`, which is no longer exported.
- `ReadSession.NextSeqNum() (uint64, bool)` replaces `NextReadPosition()`. The position's timestamp could be a placeholder 0, so `NextSeqNum` returns only the sequence number.

#### Before
```go
session, err := stream.ReadSession(ctx, &s2.ReadOptions{SeqNum: s2.Uint64(0)})
// ...
if pos := session.NextReadPosition(); pos != nil {
    resumeFrom = pos.SeqNum
}
tail, err := stream.CheckTail(ctx)
fmt.Println(tail.Tail.SeqNum)
```

#### After
```go
session, err := stream.ReadSession(ctx, &s2.ReadOptions{Start: s2.ReadFromSeqNum(0)})
// ...
if next, ok := session.NextSeqNum(); ok {
    resumeFrom = next
}
tail, err := stream.CheckTail(ctx)
fmt.Println(tail.SeqNum)
```

### Other changes

- Responses must be uncompressed or use the configured `Compression`. With `CompressionNone`, requests now send `Accept-Encoding: identity`. A response or session frame in another encoding fails with `*ProtocolError`, or, for an error response, with a `*ServerError` that has only its status. Before, the SDK decompressed gzip or zstd whatever the setting.
- `AppendRetryPolicyNoSideEffects` is now `"no_side_effects"`. The old value `"noSideEffects"` fails with `*ValidationError`.
- `MeteredBytes` methods on `AppendRecord`, `AppendInput` and `SequencedRecord` replace `MeteredPayloadBytes`, `MeteredBatchBytes` and `MeteredSequencedRecordBytes`. All return `uint64`; `MeteredBatchBytes` returned `int64`. For a slice of records, write `s2.AppendInput{Records: records}.MeteredBytes()`.
- Removed: `DefaultRetryConfig` (`New` applies the defaults), `ErrorInfo`, and the `Int32` and `Int64` helpers (use `new(int64(n))`).
- `RequestTimeout` now starts once a call has a connection, so connecting no longer uses it up. A call that gets no connection within `ConnectionTimeout` fails with `*ConnectError`.
- `RequestTimeout` and `ConnectionTimeout` now also apply to calls made through `ClientOptions.HTTPClient`. Before, only that client's own `Timeout` applied.
- A `ServerError` has a `Code` only when the body is the API's error object, with string `code` and `message` fields. Any other body is the `Message` as sent, no longer trimmed.
- `Stream` and `StreamWithOptions` now reject a stream name over 253 bytes, `"."` or `".."`. Before, they rejected only an empty name, and the server rejected the rest.
- `NewFenceCommandRecord` now returns `(AppendRecord, error)` and fails with `*ValidationError` if the token exceeds `MaxFencingTokenLength` (36 bytes).
- These inputs now fail with `*ValidationError` before a request is sent: a negative list `Limit`, a fence command with a token over 36 bytes, and an invalid basin name in an access token's scope.
- `NewEncryptionKey` and `NewEncryptionKeyFromBytes` accept a key of any non-empty length. Before, a key over 33 bytes (44 base64 characters) failed with `*ValidationError`. The server checks the length the stream's cipher needs.
- The `User-Agent` version no longer starts with `v`: `s2-sdk-go/v1.2.3` is now `s2-sdk-go/1.2.3`.
- `MinRecordMeteredBytes` is new: the metered size of a record with no body or headers.
- A `ServerError` whose body is over 64 KiB has the status as its `Message`. Before, the message was the body's first 64 KiB.
- net/http no longer resends a unary request that has a body, such as `Append`, on its own. Before, a stream reset after the server read the body could resend it outside the retry policy, appending the records again. The SDK's retries now decide, and each retry counts toward `MaxAttempts`. The SDK still retries on HTTP/2 `REFUSED_STREAM` (which guarantees the server did not process the stream), while a `GOAWAY` reset fails as possibly applied under `AppendRetryPolicyNoSideEffects`.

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

client, err := s2.New(authToken, &s2.ClientOptions{
    ConnectionTimeout: new(3 * time.Second),
    RetryConfig: &s2.RetryConfig{
        MaxAttempts: new(3),
    },
})

// Or from environment variables (S2_ACCESS_TOKEN, S2_ACCOUNT_ENDPOINT, S2_BASIN_ENDPOINT)
client, err := s2.FromEnv(nil)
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
for basin, err := range client.Basins.ListAll(ctx, nil) {
    if err != nil {
        return err
    }
    // ...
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
for stream, err := range basinClient.Streams.ListAll(ctx, nil) {
    if err != nil {
        return err
    }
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
    Start: s2.ReadFromSeqNum(0),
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
ticket, err := session.Submit(ctx, &s2.AppendInput{
    Records: []s2.AppendRecord{{Body: []byte("hello")}},
})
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

**Option 1: Using Batch directly**
```go
ctx, cancel := context.WithCancel(ctx)
defer cancel() // stops the sender if we return early
records := make(chan s2.AppendRecord)
go func() {
    defer close(records) // ends the input, so the last batch is yielded
    select {
    case records <- s2.AppendRecord{Body: []byte("hello")}:
    case <-ctx.Done():
    }
}()

batches, err := s2.Batch(ctx, records, &s2.BatchingOptions{
    Linger:      new(5 * time.Millisecond),
    MatchSeqNum: new(uint64(0)),
})
if err != nil {
    return err
}
for batch, err := range batches {
    if err != nil {
        return err
    }
    if _, err := session.Submit(ctx, batch); err != nil {
        return err
    }
}
```

**Option 2: Using Producer (managed batching + session)**
```go
// The Producer opens and owns its session
producer, err := streamClient.Producer(ctx, &s2.ProducerOptions{
    Linger: new(5 * time.Millisecond),
})
if err != nil {
    return err
}
defer producer.Close()

// Submit records - batching handled automatically
ticket, err := producer.Submit(ctx, s2.AppendRecord{Body: []byte("hello")})
if err != nil {
    return err
}

ack, err := ticket.Ack(ctx)
```
