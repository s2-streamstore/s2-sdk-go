# Changelog

All notable changes to this project will be documented in this file.

## [v0.34.0] - 2026-12-24

### Features

- *(client)* Add `BasinClient.WithAccessToken` and `StreamClient.WithAccessToken` to switch access tokens on a basin or stream handle while sharing connections and close lifecycle ([#604](https://github.com/s2-streamstore/s2-sdk-go/pull/604))
- *(errors)* Add `ErrorCodeBasinExportConflict`, `ErrorCodeBasinImportPending`, and `ErrorCodeExportNotFound` as non-retryable with no side effects ([#602](https://github.com/s2-streamstore/s2-sdk-go/pull/602))

### Bug Fixes

- *(streams)* Accept existing stream names up to 512 bytes, so calls on older streams with names over 253 bytes no longer fail and `Streams.ListAll` no longer stops partway through ([#601](https://github.com/s2-streamstore/s2-sdk-go/pull/601))
- *(errors)* Limit error response bodies to 64 KiB after decompression, so a small compressed error can't expand into a very large `ServerError.Message` ([#605](https://github.com/s2-streamstore/s2-sdk-go/pull/605))

### Testing

- *(faulttest)* Test the SDK against S2 Lite with injected append and read faults, linearizability checks on concurrent operations, and server crashes ([#557](https://github.com/s2-streamstore/s2-sdk-go/pull/557), [#558](https://github.com/s2-streamstore/s2-sdk-go/pull/558), [#559](https://github.com/s2-streamstore/s2-sdk-go/pull/559))

### Miscellaneous Tasks

- *(deps)* Bump `google.golang.org/protobuf` to v1.36.12, `github.com/klauspost/compress` to v1.21.0, `golang.org/x/net` to v0.65.0, and `github.com/tidwall/btree` to v1.8.2 ([#608](https://github.com/s2-streamstore/s2-sdk-go/pull/608))
- Add daily `govulncheck` runs and weekly Dependabot updates ([#606](https://github.com/s2-streamstore/s2-sdk-go/pull/606))
- Run tests with the race detector on Go 1.26 and 1.27, and fuzz the fault tests nightly ([#610](https://github.com/s2-streamstore/s2-sdk-go/pull/610))

## [v0.33.0] - 2026-12-17

### Features

- *(retry)* Add `RetryConfig.OnRetry` and `RetryEvent` to observe each retry before its backoff, across unary calls, appends, read and append sessions, and the Producer ([#566](https://github.com/s2-streamstore/s2-sdk-go/pull/566))

### Bug Fixes

- *(deps)* Bump `golang.org/x/net` to v0.64.0 for CVE-2026-97044 and CVE-2026-97047 ([#595](https://github.com/s2-streamstore/s2-sdk-go/pull/595))

### Testing

- *(framing)* Add fuzz tests for frame parsing and decompression, run on pull requests that touch framing and every 12 hours ([#597](https://github.com/s2-streamstore/s2-sdk-go/pull/597))

### Miscellaneous Tasks

- Pin the Bento integration job to upstream Bento ([#594](https://github.com/s2-streamstore/s2-sdk-go/pull/594))
- Harden the release workflow ([#596](https://github.com/s2-streamstore/s2-sdk-go/pull/596))

## [v0.32.0] - 2026-12-16

### Features

- *(errors)* Add `ErrorCodeUnprocessed` (`"unprocessed"`, HTTP 503) as retryable with no side effects, so appends under `AppendRetryPolicyNoSideEffects`, `AccessTokens.Issue`, and `NetworkPolicies.Create` retry it ([#592](https://github.com/s2-streamstore/s2-sdk-go/pull/592))

### Bug Fixes

- *(client)* Never print the access token when formatting `Client`, `BasinClient`, `StreamClient`, subclients, or structs holding a client ([#590](https://github.com/s2-streamstore/s2-sdk-go/pull/590))
- *(bento)* Return from a nack immediately without waiting for the stream reader, preventing deadlocks when nacking on the reading goroutine or when `MaxInFlight` is 0 ([#591](https://github.com/s2-streamstore/s2-sdk-go/pull/591))

### Refactor

- [**breaking**] Remove HTTP CONNECT and SOCKS5 proxy support from streaming sessions ([#589](https://github.com/s2-streamstore/s2-sdk-go/pull/589)). Streaming sessions now connect directly and ignore proxy settings on `ClientOptions.HTTPClient`; if you routed sessions through a forward proxy, allow direct egress or point `ClientOptions.Endpoints` at a reverse proxy instead.

### Documentation

- *(examples)* Add `storage-classes` snippet anchor to `examples/docs_account_and_basins` ([#588](https://github.com/s2-streamstore/s2-sdk-go/pull/588))

## [v0.31.0] - 2026-12-16

### Features

- *(client)* Add `Client.WithAccessToken` to derive a client handle with a different access token while sharing connections and close lifecycle ([#582](https://github.com/s2-streamstore/s2-sdk-go/pull/582))
- *(stream)* Escape non-visible-ASCII characters in the `s2-stream-config` header and add `StreamClient.WithStreamConfig` and `StreamClient.WithEncryptionKey` ([#585](https://github.com/s2-streamstore/s2-sdk-go/pull/585))

### Bug Fixes

- *(http)* Reject empty zstd payloads on unary calls and session frames, and cap unary response bodies and zstd decoder windows at 8 MiB ([#580](https://github.com/s2-streamstore/s2-sdk-go/pull/580))
- *(session)* Reject HTTP `Content-Encoding` other than `identity` on `200 OK` session responses with `*ProtocolError` ([#583](https://github.com/s2-streamstore/s2-sdk-go/pull/583))
- *(append)* Keep `AppendSession.State` and `Producer.State` consistent across idle close and concurrent session failure ([#584](https://github.com/s2-streamstore/s2-sdk-go/pull/584))
- *(http)* Leave unary request bodies under 1 KiB uncompressed, and fall back to uncompressed when compression does not reduce body size ([#581](https://github.com/s2-streamstore/s2-sdk-go/pull/581))

### Documentation

- *(examples)* Update examples to use `s2.FromEnv`, add standalone examples, and refresh the README table ([#578](https://github.com/s2-streamstore/s2-sdk-go/pull/578))
- *(examples)* Standardize example variable names and fix an undeclared variable in `docs_streams` ([#579](https://github.com/s2-streamstore/s2-sdk-go/pull/579))

## [v0.30.0] - 2026-12-10

This release rebuilds the SDK's core around typed errors, predictable sessions and Go 1.26 idioms, and brings it level with the Rust SDK.

> **Upgrading:** this release breaks a lot of code. The [migration guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#upgrading-from-v0290) walks through each change with before-and-after code.

### Highlights

- **Typed errors.** Every failure has its own type behind the `S2Error` interface, so `errors.As` tells a timeout apart from a rejected append or a lost connection.
- **Predictable sessions.** `Submit(ctx, …)` returns a ticket directly, `Flush` waits for everything you've submitted, `State()` takes a consistent snapshot, and the `Producer` owns its session.
- **Reads on your schedule.** Read sessions fetch only while you iterate. `UntilCaughtUp` reads to the tail, `ReadBatchSession` returns whole batches, and `Events` follows quiet streams.
- **One connection pool.** Unary calls and sessions share HTTP/2 connections, and `Client.Close` shuts them all down.
- **Go iterators.** `ListAll`, `Batch` and `BatchIter` return iterators you `range` over.

### Breaking changes

- **Errors:** the SDK returns a distinct type for each failure, such as `*ServerError`, `*ValidationError`, `*TimeoutError`, `*ProtocolError`, `*AbortedError` and `*SessionClosedError`, and drops its sentinel errors and made-up codes. ([#508](https://github.com/s2-streamstore/s2-sdk-go/pull/508), [#509](https://github.com/s2-streamstore/s2-sdk-go/pull/509), [#510](https://github.com/s2-streamstore/s2-sdk-go/pull/510)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#errors)
- **Client:** `New` and `FromEnv` return an error instead of panicking, and `ClientOptions.Endpoints` replaces `BaseURL` and `MakeBasinBaseURL`. ([#511](https://github.com/s2-streamstore/s2-sdk-go/pull/511)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#creating-a-client)
- **Connections:** unless you pass your own `HTTPClient`, the SDK uses its own HTTP/2 pool and ignores `http.DefaultTransport` and proxy environment variables. ([#514](https://github.com/s2-streamstore/s2-sdk-go/pull/514)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#closing-a-client-and-connections)
- **Settings:** timeouts, retry attempts and batching limits take pointers. Leave one nil to get the default; setting it to 0 now fails. Use `new(…)` in place of helpers such as `s2.Uint64`, which this release removes. ([#553](https://github.com/s2-streamstore/s2-sdk-go/pull/553), [#561](https://github.com/s2-streamstore/s2-sdk-go/pull/561)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#creating-a-client)
- **Read sessions:** a session reads only while you iterate, `UntilCaughtUp` replaces `CaughtUp`, and every 416 ends the session. This release removes `IgnoreCommandRecords`. ([#516](https://github.com/s2-streamstore/s2-sdk-go/pull/516), [#517](https://github.com/s2-streamstore/s2-sdk-go/pull/517), [#530](https://github.com/s2-streamstore/s2-sdk-go/pull/530)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#read-sessions)
- **Reading:** `ReadOptions.Start` replaces `SeqNum`, `Timestamp` and `TailOffset`. `CheckTail` returns a `StreamPosition`, and `NextSeqNum` replaces `NextReadPosition`. ([#537](https://github.com/s2-streamstore/s2-sdk-go/pull/537)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#reading)
- **Stream handles:** `StreamOptions` now holds stream config and retry overrides, and `StreamWithOptions` returns an error. ([#537](https://github.com/s2-streamstore/s2-sdk-go/pull/537)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#stream-handles)
- **Append sessions:** `Submit(ctx, input)` returns the `*Ticket` directly, `MaxUnackedBytes` replaces `MaxInflightBytes`, and `State()` replaces the separate getters. ([#519](https://github.com/s2-streamstore/s2-sdk-go/pull/519), [#574](https://github.com/s2-streamstore/s2-sdk-go/pull/574)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#append-sessions)
- **Producer:** `stream.Producer(ctx, opts)` opens a Producer that owns its session, `Submit` takes a context, and `RecordAck` replaces `IndexedAppendAck`. ([#523](https://github.com/s2-streamstore/s2-sdk-go/pull/523)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#producer)
- **Batching:** `Batch`, `BatchIter` and `BatchAccumulator` replace `Batcher`. ([#526](https://github.com/s2-streamstore/s2-sdk-go/pull/526)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#batching)
- **Listing:** `ListAll` replaces `Iter` and returns an iterator. ([#527](https://github.com/s2-streamstore/s2-sdk-go/pull/527)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#listing-all-basins-streams-access-tokens-and-network-policies)
- **Numbers and dates:** counts and positions use unsigned types, and metrics use `time.Time`. ([#527](https://github.com/s2-streamstore/s2-sdk-go/pull/527)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#numbers-and-dates)
- **New kinds from the server:** unions such as `Metric` and `RetentionPolicy` put an unrecognized kind's name in `Unknown` instead of leaving every field unset. ([#529](https://github.com/s2-streamstore/s2-sdk-go/pull/529)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#kinds-added-by-the-server-later)
- **Compression:** the SDK rejects a response that is neither uncompressed nor in the configured `Compression`. ([#562](https://github.com/s2-streamstore/s2-sdk-go/pull/562)) · [guide](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#other-changes)

The guide's [Other changes](https://github.com/s2-streamstore/s2-sdk-go/blob/v0.30.0/MIGRATION.md#other-changes) section lists smaller renames and removals.

### Features

- `ReadSession.Events` and `ReadBatchSession.Events` yield the server's heartbeats alongside records, so your loop keeps hearing from a stream that goes quiet. ([#575](https://github.com/s2-streamstore/s2-sdk-go/pull/575))
- `ReadBatchSession` returns records in the batches the server sent. ([#548](https://github.com/s2-streamstore/s2-sdk-go/pull/548))
- `AppendSession.Flush` waits until the server acknowledges every batch you've submitted. ([#520](https://github.com/s2-streamstore/s2-sdk-go/pull/520))
- `WithRetryConfig` overrides retry settings on a client, basin or stream handle, and keeps the parent's value for anything you leave unset. ([#555](https://github.com/s2-streamstore/s2-sdk-go/pull/555))
- `ReadRetryPolicyUnbounded` keeps a read retrying through an outage. ([#530](https://github.com/s2-streamstore/s2-sdk-go/pull/530))
- `ErrorCode` constants and `ServerError.KnownCode` let you match server error codes without string literals. ([#563](https://github.com/s2-streamstore/s2-sdk-go/pull/563))
- `AccountMetricSetTokenActivity` reports access token activity as `RecordMetric` values. ([#529](https://github.com/s2-streamstore/s2-sdk-go/pull/529))

### Fixes

**Appends**
- An append now fails with `*ProtocolError` when the ack doesn't match its batch. ([#518](https://github.com/s2-streamstore/s2-sdk-go/pull/518))
- When a session ends, the SDK gives each pending batch its own outcome, and reports only a batch that may have been appended as possibly appended. ([#522](https://github.com/s2-streamstore/s2-sdk-go/pull/522))
- The server's response now decides how a request ends. Before, a 412 could surface as a lost connection, and in rare cases a batch received another batch's ack. ([#535](https://github.com/s2-streamstore/s2-sdk-go/pull/535))
- Aborting a session that is blocked on a write no longer hangs. ([#539](https://github.com/s2-streamstore/s2-sdk-go/pull/539))
- Sessions now honor `retry-after-ms`, retry definite errors such as 429 under `AppendRetryPolicyNoSideEffects`, and act on repeated reconnect advice. ([#534](https://github.com/s2-streamstore/s2-sdk-go/pull/534))
- net/http no longer resends an append on its own, outside your retry policy, which could append the same records twice. ([#544](https://github.com/s2-streamstore/s2-sdk-go/pull/544))
- A canceled `Submit` frees its batch right away, and `Flush` with a canceled context returns the outcome that has already arrived. ([#573](https://github.com/s2-streamstore/s2-sdk-go/pull/573))

**Connections**
- A stalled write no longer holds other requests past their timeout, and the SDK stops sending new requests to a connection that timed out. ([#549](https://github.com/s2-streamstore/s2-sdk-go/pull/549))
- The pool respects the server's stream limit and stops using a connection as soon as the server says it's going away. ([#546](https://github.com/s2-streamstore/s2-sdk-go/pull/546))
- Requests over http and https to the same host no longer share a connection. ([#533](https://github.com/s2-streamstore/s2-sdk-go/pull/533))
- With the default `CompressionNone`, the server no longer gzips responses you didn't ask to compress, which cuts client CPU by about 37% on session workloads. ([#550](https://github.com/s2-streamstore/s2-sdk-go/pull/550))
- The SDK caps `retry-after-ms` waits at 60 seconds. ([#513](https://github.com/s2-streamstore/s2-sdk-go/pull/513))

**Reads and listing**
- Once a session fails, every later `UntilCaughtUp` loop yields the failure. ([#564](https://github.com/s2-streamstore/s2-sdk-go/pull/564))
- `List` and `ListAll` fail with `*ProtocolError` when a page claims more results but is empty, or ends with a key that can't start the next page. Before, a listing could stop early or loop forever. ([#552](https://github.com/s2-streamstore/s2-sdk-go/pull/552), [#573](https://github.com/s2-streamstore/s2-sdk-go/pull/573))
- `List` and `ListAll` check `Prefix` and `StartAfter` before sending. ([#528](https://github.com/s2-streamstore/s2-sdk-go/pull/528))

**Inputs**
- A `ResourceSet` or `RetentionPolicy` with both kinds set now fails with `*ValidationError` instead of sending invalid JSON. ([#573](https://github.com/s2-streamstore/s2-sdk-go/pull/573))

## [v0.29.0] - 2026-11-30

### Features

- Send the s2-attempt header on every request ([#486](https://github.com/s2-streamstore/s2-sdk-go/issues/486))

### Bug Fixes

- *(read)* Fail iteration after Close; not caught up once iteration ends ([#482](https://github.com/s2-streamstore/s2-sdk-go/issues/482)). After `Close()`, `Next()` returns false and `Err()` returns `ErrSessionClosed`. `IsCaughtUp()` is false once iteration ends.
- *(delete)* Treat the resource's own not-found code as success ([#481](https://github.com/s2-streamstore/s2-sdk-go/issues/481)). Deleting a resource that doesn't exist now succeeds. Use a get or list to check whether it exists.
- *(append)* Return the same outcome to every ticket await ([#483](https://github.com/s2-streamstore/s2-sdk-go/issues/483))
- *(client)* Never mutate caller inputs; snapshot request bodies before retrying ([#484](https://github.com/s2-streamstore/s2-sdk-go/issues/484))
- *(errors)* Typed 412/416 errors keep the body as message and have no code ([#485](https://github.com/s2-streamstore/s2-sdk-go/issues/485)). `SeqNumMismatchError`, `FencingTokenMismatchError`, and `RangeNotSatisfiableError` now have an empty `Code`, and `Message` is the response body. Match them with `errors.As` on the type.
- *(retry)* Return the final attempt's own error ([#488](https://github.com/s2-streamstore/s2-sdk-go/issues/488))
- *(delete)* Count not-found as success only with its 404 status ([#489](https://github.com/s2-streamstore/s2-sdk-go/issues/489))
- *(retry)* Default unset RetryConfig fields for every call ([#490](https://github.com/s2-streamstore/s2-sdk-go/issues/490)). A `RetryConfig` that sets only some fields now makes up to 3 attempts instead of 1.
- *(read)* Reject invalid read batches ([#492](https://github.com/s2-streamstore/s2-sdk-go/issues/492)). A read session fails with a `PROTOCOL` error on a batch that is out of order or inconsistent.
- *(producer)* Report each batch's outcome from its session ([#495](https://github.com/s2-streamstore/s2-sdk-go/issues/495))
- *(append)* Time out an append session whose upload stalls ([#494](https://github.com/s2-streamstore/s2-sdk-go/issues/494))
- *(errors)* [**breaking**] Keep an indefinite append's final error out of errors.As ([#497](https://github.com/s2-streamstore/s2-sdk-go/issues/497)). `errors.As` and `errors.Is` no longer see through `AppendIndefiniteFailureError`. Read its `FinalAttemptError` field instead.

### Documentation

- *(agents)* Add rules for PR titles, descriptions, and comments ([#493](https://github.com/s2-streamstore/s2-sdk-go/issues/493))

### Testing

- *(basins)* Scope TestListBasins_Iterator to a unique prefix ([#487](https://github.com/s2-streamstore/s2-sdk-go/issues/487))

### Miscellaneous Tasks

- Update s2-specs to 2c332ba ([#472](https://github.com/s2-streamstore/s2-sdk-go/issues/472))
- Update s2-specs to bc48348 ([#491](https://github.com/s2-streamstore/s2-sdk-go/issues/491))
- Update s2-specs to 4a882ee ([#496](https://github.com/s2-streamstore/s2-sdk-go/issues/496))

## [v0.28.0] - 2026-11-25

### Features

- Honor retry-after-ms on unary retries ([#471](https://github.com/s2-streamstore/s2-sdk-go/issues/471))

### Bug Fixes

- *(read)* Time out read session attempts that never get a response ([#473](https://github.com/s2-streamstore/s2-sdk-go/issues/473))
- *(append)* Return the session's failure from AppendSession.Close ([#475](https://github.com/s2-streamstore/s2-sdk-go/issues/475)). `Close()` used to always return nil; check its error.
- *(client)* Use spec HTTP/2 keep-alive timings on both pools ([#476](https://github.com/s2-streamstore/s2-sdk-go/issues/476))
- *(errors)* Decimal status for empty error bodies; truncated frames are lost connections ([#477](https://github.com/s2-streamstore/s2-sdk-go/issues/477))
- *(append)* Withdraw a batch when its SubmitFuture wait is canceled ([#474](https://github.com/s2-streamstore/s2-sdk-go/issues/474)). A canceled `Wait` no longer appends the batch afterwards.
- *(batcher)* Reject a negative linger ([#479](https://github.com/s2-streamstore/s2-sdk-go/issues/479)). `NewBatcher` panics on a negative `Linger`.

### Documentation

- *(agents)* Review the diff against the spec ([#478](https://github.com/s2-streamstore/s2-sdk-go/issues/478))

## [v0.27.0] - 2026-11-24

### Bug Fixes

- Resolve spec doc drift from s2-specs bc3ee92 ([#464](https://github.com/s2-streamstore/s2-sdk-go/issues/464))
- [**breaking**] Spec conformance omnibus for remaining Detail bugs ([#460](https://github.com/s2-streamstore/s2-sdk-go/issues/460)). Before upgrading:
  - Set both `BaseURL` and `MakeBasinBaseURL`, or neither. With environment variables, set both `S2_ACCOUNT_ENDPOINT` and `S2_BASIN_ENDPOINT`, or neither. Setting only one makes `New` panic.
  - Pass a nonempty access token without control characters such as a trailing newline. Otherwise `New` panics.
  - Keep reading from `Batches()` while `Batcher.Close()` runs. `Close()` now waits until the final batch is taken or the batcher's context is canceled.
  - The full list of behavior changes is in [#460](https://github.com/s2-streamstore/s2-sdk-go/pull/460)'s description.
- Close four safety gaps found in the r1 conformance audit ([#467](https://github.com/s2-streamstore/s2-sdk-go/issues/467)):
  - `Client.Basin()` validates the basin name. Before, a name such as `evil.com#` sent requests, with the access token, to another host. Calls through a handle with an invalid name now fail with a `ValidationError`, so test fixtures with short names such as `"test"` need a valid one.
  - Formatting a `Client` or `BasinClient` with `fmt` no longer prints the access token.
  - `AccessTokens.Issue` and `NetworkPolicies.Create` no longer retry after errors that may have taken effect, so a retry can't lose an issued token's secret.
  - `AppendRetryPolicy("no_side_effects")` now behaves as `AppendRetryPolicyNoSideEffects` instead of `all`.

### Refactor

- Use net/http's HTTP/2 client instead of deprecated x/net/http2 transport ([#428](https://github.com/s2-streamstore/s2-sdk-go/issues/428))

### Documentation

- Remove test matrices superseded by the SDK spec ([#465](https://github.com/s2-streamstore/s2-sdk-go/issues/465))
- List wait among ReadBatch.Records bounds ([#470](https://github.com/s2-streamstore/s2-sdk-go/issues/470))

### Miscellaneous Tasks

- Reuse a single PR for s2-specs sync updates ([#462](https://github.com/s2-streamstore/s2-sdk-go/issues/462))
- Update s2-specs to bc3ee92 ([#463](https://github.com/s2-streamstore/s2-sdk-go/issues/463))
- Update s2-specs to 9d13bef ([#466](https://github.com/s2-streamstore/s2-sdk-go/issues/466))
- Update s2-specs to 56d3b98 ([#468](https://github.com/s2-streamstore/s2-sdk-go/issues/468))

## [v0.26.0] - 2026-11-22

### Features

- *(bentobox)* Page prefixed stream discovery across paced list calls ([#443](https://github.com/s2-streamstore/s2-sdk-go/issues/443))
- Add OpenAPI doc drift check for package s2 ([#444](https://github.com/s2-streamstore/s2-sdk-go/issues/444))
- Network policies ([#451](https://github.com/s2-streamstore/s2-sdk-go/issues/451))
- Expose private networking details on locations ([#452](https://github.com/s2-streamstore/s2-sdk-go/issues/452))
- Expose private DNS name for AWS PrivateLink on locations ([#455](https://github.com/s2-streamstore/s2-sdk-go/issues/455))

### Bug Fixes

- *(deps)* Require Go 1.26 and bump x/net, x/text, klauspost/compress ([#427](https://github.com/s2-streamstore/s2-sdk-go/issues/427))
- *(deps)* Bump klauspost/compress to v1.20.5 for CVE-2026-116591 ([#458](https://github.com/s2-streamstore/s2-sdk-go/issues/458))

### Miscellaneous Tasks

- Pin GitHub Actions to latest stable release SHAs ([#445](https://github.com/s2-streamstore/s2-sdk-go/issues/445))

## [v0.25.0] - 2026-10-16

### Features

- Support estimated billable usage metrics ([#420](https://github.com/s2-streamstore/s2-sdk-go/issues/420))

### Bug Fixes

- Test to reflect new metric max time range ([#421](https://github.com/s2-streamstore/s2-sdk-go/issues/421))
- Address Detail-reported streaming and retry bugs ([#423](https://github.com/s2-streamstore/s2-sdk-go/issues/423))
- *(read)* Advance NextReadPosition as records are delivered ([#425](https://github.com/s2-streamstore/s2-sdk-go/issues/425))

### Documentation

- Add env-endpoints example snippet ([#418](https://github.com/s2-streamstore/s2-sdk-go/issues/418))
- Correct metrics time range limit from 30 to 90 days in test matrix ([#422](https://github.com/s2-streamstore/s2-sdk-go/issues/422))
- Add AGENTS.md with test guidance ([#424](https://github.com/s2-streamstore/s2-sdk-go/issues/424))

## [v0.24.0] - 2026-09-27

### Features

- [**breaking**] Use string storage classes and expose location offerings ([#411](https://github.com/s2-streamstore/s2-sdk-go/issues/411))

### Miscellaneous Tasks

- Update s2-specs to 0bd8bba ([#412](https://github.com/s2-streamstore/s2-sdk-go/issues/412))
- *(release)* V0.24.0 ([#413](https://github.com/s2-streamstore/s2-sdk-go/issues/413))

## [v0.23.3] - 2026-09-24

### Bug Fixes

- Preserve uncertainty across append retries ([#401](https://github.com/s2-streamstore/s2-sdk-go/issues/401))

### Miscellaneous Tasks

- *(release)* V0.23.3 ([#402](https://github.com/s2-streamstore/s2-sdk-go/issues/402))

## [v0.23.2] - 2026-09-22

### Bug Fixes

- *(error)* Classify retryable/no-side-effect errors by canonical error code ([#397](https://github.com/s2-streamstore/s2-sdk-go/issues/397))
- *(stream)* Snapshot stream config for append and read retries ([#398](https://github.com/s2-streamstore/s2-sdk-go/issues/398))
- *(append)* Ignore stale timeout errors ([#399](https://github.com/s2-streamstore/s2-sdk-go/issues/399))

### Miscellaneous Tasks

- *(release)* V0.23.2 ([#400](https://github.com/s2-streamstore/s2-sdk-go/issues/400))

## [v0.23.1] - 2026-09-19

### Bug Fixes

- Preserve buffered append ACKs during session teardown ([#392](https://github.com/s2-streamstore/s2-sdk-go/issues/392))
- *(producer)* Preserve successful flush across parent cancellation ([#393](https://github.com/s2-streamstore/s2-sdk-go/issues/393))
- *(read)* Preserve stream config in read session attempts ([#394](https://github.com/s2-streamstore/s2-sdk-go/issues/394))
- *(client)* Bound streaming TLS handshakes by connection timeout ([#395](https://github.com/s2-streamstore/s2-sdk-go/issues/395))

### Miscellaneous Tasks

- *(release)* V0.23.1 ([#396](https://github.com/s2-streamstore/s2-sdk-go/issues/396))

## [v0.23.0] - 2026-09-14

### Features

- Reject NUL bytes in stream names and access token IDs ([#384](https://github.com/s2-streamstore/s2-sdk-go/issues/384))
- S2-stream-config header support ([#385](https://github.com/s2-streamstore/s2-sdk-go/issues/385))

### Testing

- Run the public SDK through a proxy to Lite (1/6) ([#377](https://github.com/s2-streamstore/s2-sdk-go/issues/377))

### Miscellaneous Tasks

- Update s2-specs to edaa1fb ([#386](https://github.com/s2-streamstore/s2-sdk-go/issues/386))
- *(release)* V0.23.0 ([#387](https://github.com/s2-streamstore/s2-sdk-go/issues/387))

## [v0.22.1] - 2026-09-06

### Performance

- Marshal appends directly into frames ([#359](https://github.com/s2-streamstore/s2-sdk-go/issues/359))
- Flatten append protobuf allocations ([#360](https://github.com/s2-streamstore/s2-sdk-go/issues/360))

### Miscellaneous Tasks

- *(release)* V0.22.1 ([#376](https://github.com/s2-streamstore/s2-sdk-go/issues/376))

## [v0.22.0] - 2026-09-02

### Features

- *(sdk)* Act on s2s reconnect advice in append and read sessions ([#352](https://github.com/s2-streamstore/s2-sdk-go/issues/352))

### Bug Fixes

- Bound producer payload before batching ([#355](https://github.com/s2-streamstore/s2-sdk-go/issues/355))

### Performance

- Make append pump deadline-driven ([#356](https://github.com/s2-streamstore/s2-sdk-go/issues/356))

### Miscellaneous Tasks

- *(release)* V0.22.0 ([#357](https://github.com/s2-streamstore/s2-sdk-go/issues/357))

## [v0.21.0] - 2026-08-17

### Features

- Add durable producer flush ([#349](https://github.com/s2-streamstore/s2-sdk-go/issues/349))

### Miscellaneous Tasks

- *(release)* V0.21.0 ([#350](https://github.com/s2-streamstore/s2-sdk-go/issues/350))

## [v0.20.0] - 2026-07-22

### Features

- Expose caught-up-to-tail signal on read sessions ([#346](https://github.com/s2-streamstore/s2-sdk-go/issues/346))

### Performance

- Improve unary HTTP connection reuse ([#342](https://github.com/s2-streamstore/s2-sdk-go/issues/342))

### Miscellaneous Tasks

- Update s2-specs to 973e0d9 ([#347](https://github.com/s2-streamstore/s2-sdk-go/issues/347))
- *(release)* V0.20.0 ([#348](https://github.com/s2-streamstore/s2-sdk-go/issues/348))

## [v0.19.1] - 2026-07-09

### Performance

- Reuse zstd encoder and decoder across frames ([#335](https://github.com/s2-streamstore/s2-sdk-go/issues/335))
- Avoid re-copying record bytes when converting read batches ([#336](https://github.com/s2-streamstore/s2-sdk-go/issues/336))
- Update read session state once per batch ([#337](https://github.com/s2-streamstore/s2-sdk-go/issues/337))
- Deliver read session records to consumers one batch at a time ([#338](https://github.com/s2-streamstore/s2-sdk-go/issues/338))
- Read frames directly into the parser buffer and consume via offset ([#339](https://github.com/s2-streamstore/s2-sdk-go/issues/339))
- Single-allocation CreateFrame and no double clone on the Producer path ([#340](https://github.com/s2-streamstore/s2-sdk-go/issues/340))

### Miscellaneous Tasks

- *(release)* V0.19.1 ([#341](https://github.com/s2-streamstore/s2-sdk-go/issues/341))

## [v0.19.0] - 2026-07-07

### Features

- Default account endpoint aws.s2.dev -> a.s2.dev ([#332](https://github.com/s2-streamstore/s2-sdk-go/issues/332))

### Miscellaneous Tasks

- *(release)* V0.19.0 ([#334](https://github.com/s2-streamstore/s2-sdk-go/issues/334))

## [v0.18.3] - 2026-07-06

### Bug Fixes

- *(bentobox)* Drop stale acks that predate a 416 tail reset ([#328](https://github.com/s2-streamstore/s2-sdk-go/issues/328)) ([#329](https://github.com/s2-streamstore/s2-sdk-go/issues/329))

### Miscellaneous Tasks

- *(release)* V0.18.3 ([#330](https://github.com/s2-streamstore/s2-sdk-go/issues/330))

## [v0.18.2] - 2026-06-19

### Bug Fixes

- *(batcher)* Advance MatchSeqNum only after successful batch send ([#319](https://github.com/s2-streamstore/s2-sdk-go/issues/319))
- *(docs)* Correct ReadSession.Next() usage in package docs ([#321](https://github.com/s2-streamstore/s2-sdk-go/issues/321))
- *(validation)* Return *S2Error from identifier validators ([#322](https://github.com/s2-streamstore/s2-sdk-go/issues/322))
- *(http)* Surface error-response body read failures as network errors ([#323](https://github.com/s2-streamstore/s2-sdk-go/issues/323))
- *(metrics)* Limit error response body reads to 64 KiB ([#313](https://github.com/s2-streamstore/s2-sdk-go/issues/313)) ([#324](https://github.com/s2-streamstore/s2-sdk-go/issues/324))
- *(bentobox)* Correct SeqNumCache miss contract ([#311](https://github.com/s2-streamstore/s2-sdk-go/issues/311)) ([#325](https://github.com/s2-streamstore/s2-sdk-go/issues/325))
- *(bentobox)* Keep in-memory tail position when durable cache write fails ([#312](https://github.com/s2-streamstore/s2-sdk-go/issues/312)) ([#326](https://github.com/s2-streamstore/s2-sdk-go/issues/326))

### Documentation

- Add locations to Client description in readme.go ([#309](https://github.com/s2-streamstore/s2-sdk-go/issues/309))

### Testing

- Allow listing with start_after before prefix ([#317](https://github.com/s2-streamstore/s2-sdk-go/issues/317))

### Miscellaneous Tasks

- Add specsync skill; fix list args docs ([#320](https://github.com/s2-streamstore/s2-sdk-go/issues/320))
- *(release)* V0.18.2 ([#327](https://github.com/s2-streamstore/s2-sdk-go/issues/327))

## [v0.18.1] - 2026-05-28

### Bug Fixes

- *(append)* Make retryAt check-and-clear atomic to preserve backoff delay ([#304](https://github.com/s2-streamstore/s2-sdk-go/issues/304))
- *(bentobox)* Make batch AckFunc idempotent to prevent duplicate processing ([#306](https://github.com/s2-streamstore/s2-sdk-go/issues/306))
- *(bentobox)* Persist ack progress after stream close to prevent duplicates ([#307](https://github.com/s2-streamstore/s2-sdk-go/issues/307))

### Documentation

- Update CreateOrReconfigure test instructions to reference Ensure API ([#300](https://github.com/s2-streamstore/s2-sdk-go/issues/300))
- Cover Ensure basin/stream and Locations API in test matrices ([#305](https://github.com/s2-streamstore/s2-sdk-go/issues/305))

### Miscellaneous Tasks

- *(release)* V0.18.1 ([#308](https://github.com/s2-streamstore/s2-sdk-go/issues/308))

## [v0.18.0] - 2026-05-23

### Refactor

- [**breaking**] Move `scope` to `location` ([#302](https://github.com/s2-streamstore/s2-sdk-go/issues/302))

### Miscellaneous Tasks

- Update s2-specs to 329de93 ([#301](https://github.com/s2-streamstore/s2-sdk-go/issues/301))
- *(release)* V0.18.0 ([#303](https://github.com/s2-streamstore/s2-sdk-go/issues/303))

## [v0.17.0] - 2026-05-19

### Features

- Add ensure basin and stream APIs ([#297](https://github.com/s2-streamstore/s2-sdk-go/issues/297))

### Miscellaneous Tasks

- *(release)* V0.17.0 ([#299](https://github.com/s2-streamstore/s2-sdk-go/issues/299))

## [v0.16.1] - 2026-05-08

### Bug Fixes

- *(bentobox)* Handle 416 in recv loop and clear cache on stream removal ([#290](https://github.com/s2-streamstore/s2-sdk-go/issues/290))
- *(append)* Dedupe handleSessionError so one failure consumes one attempt ([#291](https://github.com/s2-streamstore/s2-sdk-go/issues/291))

### Miscellaneous Tasks

- *(release)* V0.16.1 ([#292](https://github.com/s2-streamstore/s2-sdk-go/issues/292))

## [v0.16.0] - 2026-05-05

### Features

- Add aws:us-west-2 and aws:eu-north-1 basin scopes ([#286](https://github.com/s2-streamstore/s2-sdk-go/issues/286))

### Bug Fixes

- Omit Accept-Encoding when Compression is None ([#279](https://github.com/s2-streamstore/s2-sdk-go/issues/279))
- Validate access token ID length by bytes, not runes ([#280](https://github.com/s2-streamstore/s2-sdk-go/issues/280))
- *(bento)* Persist cache before deleting acked batches from tracking ([#283](https://github.com/s2-streamstore/s2-sdk-go/issues/283))
- Scope tail watchdog to network wait only ([#284](https://github.com/s2-streamstore/s2-sdk-go/issues/284))
- Resolve pending batches on ctx cancellation in flushLocked ([#285](https://github.com/s2-streamstore/s2-sdk-go/issues/285))
- Iter Limit is a per-page hint, not a total cap ([#287](https://github.com/s2-streamstore/s2-sdk-go/issues/287))

### Documentation

- Correct access token ID length from characters to bytes ([#282](https://github.com/s2-streamstore/s2-sdk-go/issues/282))

### Miscellaneous Tasks

- Encryption example for doc gen ([#276](https://github.com/s2-streamstore/s2-sdk-go/issues/276))
- Update s2-specs to a47ed3e ([#278](https://github.com/s2-streamstore/s2-sdk-go/issues/278))
- Update s2-specs to f43a620 ([#281](https://github.com/s2-streamstore/s2-sdk-go/issues/281))
- *(release)* V0.16.0 ([#288](https://github.com/s2-streamstore/s2-sdk-go/issues/288))

## [v0.15.0] - 2026-04-23

### Features

- Encryption support ([#274](https://github.com/s2-streamstore/s2-sdk-go/issues/274))

### Miscellaneous Tasks

- Update s2-specs to 751e3b4 ([#273](https://github.com/s2-streamstore/s2-sdk-go/issues/273))
- *(release)* V0.15.0 ([#275](https://github.com/s2-streamstore/s2-sdk-go/issues/275))

## [v0.14.0] - 2026-04-11

### Features

- *(types)* Align BasinInfo with StreamInfo ([#244](https://github.com/s2-streamstore/s2-sdk-go/issues/244))

### Bug Fixes

- Use errors.As in shouldRetryError for wrapped S2 errors ([#253](https://github.com/s2-streamstore/s2-sdk-go/issues/253))
- Propagate context to HTTP requests in metrics client ([#254](https://github.com/s2-streamstore/s2-sdk-go/issues/254))
- Use timeout-bounded HTTP client for unary Read and Append ([#255](https://github.com/s2-streamstore/s2-sdk-go/issues/255))
- Delegate CloseIdleConnections through userAgentRoundTripper ([#256](https://github.com/s2-streamstore/s2-sdk-go/issues/256))
- Surface decompression errors for proto error responses ([#257](https://github.com/s2-streamstore/s2-sdk-go/issues/257))
- Drain buffered ACKs when errorsCh closes before acksCh ([#258](https://github.com/s2-streamstore/s2-sdk-go/issues/258))
- Advance read session state for ignored command records ([#259](https://github.com/s2-streamstore/s2-sdk-go/issues/259))
- Make nack context-aware to prevent indefinite blocking ([#260](https://github.com/s2-streamstore/s2-sdk-go/issues/260))
- Handle 416 RangeNotSatisfiable by resetting cache to stream tail ([#261](https://github.com/s2-streamstore/s2-sdk-go/issues/261))

### Documentation

- Update examples for centralized SDK docs ([#262](https://github.com/s2-streamstore/s2-sdk-go/issues/262))

### Miscellaneous Tasks

- Update s2-specs to 7d9167d ([#242](https://github.com/s2-streamstore/s2-sdk-go/issues/242))
- Upgrade and SHA-pin GitHub Actions dependencies ([#263](https://github.com/s2-streamstore/s2-sdk-go/issues/263))
- *(release)* V0.14.0 ([#264](https://github.com/s2-streamstore/s2-sdk-go/issues/264))

## [v0.13.3] - 2026-03-11

### Bug Fixes

- New decision tree for append retry safety ([#229](https://github.com/s2-streamstore/s2-sdk-go/issues/229))
- Validate basin/stream names in metrics ([#196](https://github.com/s2-streamstore/s2-sdk-go/issues/196))
- Support IPv6 addresses in endpoint URLs ([#231](https://github.com/s2-streamstore/s2-sdk-go/issues/231))

### Miscellaneous Tasks

- Update `LICENSE` ([#230](https://github.com/s2-streamstore/s2-sdk-go/issues/230))
- Update s2-specs to 2ed6abf ([#206](https://github.com/s2-streamstore/s2-sdk-go/issues/206))
- *(release)* V0.13.3 ([#232](https://github.com/s2-streamstore/s2-sdk-go/issues/232))

## [v0.13.2] - 2026-03-10

### Bug Fixes

- Validate StreamName length by bytes (1-512) instead of runes ([#218](https://github.com/s2-streamstore/s2-sdk-go/issues/218))
- Preserve ClientOptions.Compression in NewFromEnvironment ([#219](https://github.com/s2-streamstore/s2-sdk-go/issues/219))
- Preserve custom endpoint paths and infer /v1 for host-only URLs ([#220](https://github.com/s2-streamstore/s2-sdk-go/issues/220))
- Stale batcher timer callback race ([#221](https://github.com/s2-streamstore/s2-sdk-go/issues/221))
- Map append session close races to ErrSessionClosed ([#222](https://github.com/s2-streamstore/s2-sdk-go/issues/222))
- Prevent append session submit-close race ([#223](https://github.com/s2-streamstore/s2-sdk-go/issues/223))
- *(bento)* Move AppendInput creation before mutex lock in WriteBatch ([#224](https://github.com/s2-streamstore/s2-sdk-go/issues/224))
- Wait for worker shutdown before removing from map ([#225](https://github.com/s2-streamstore/s2-sdk-go/issues/225))
- *(bento)* Propagate cache errors instead of silently reprocessing ([#226](https://github.com/s2-streamstore/s2-sdk-go/issues/226))
- *(bento)* Return on session error in streamSourceRecvLoop ([#227](https://github.com/s2-streamstore/s2-sdk-go/issues/227))

### Miscellaneous Tasks

- *(release)* V0.13.2 ([#228](https://github.com/s2-streamstore/s2-sdk-go/issues/228))

## [v0.13.1] - 2026-02-28

### Bug Fixes

- Enforce 1 MiB minimum for MaxInflightBytes ([#195](https://github.com/s2-streamstore/s2-sdk-go/issues/195))
- Honor context cancellation in retry backoff ([#207](https://github.com/s2-streamstore/s2-sdk-go/issues/207))
- Enforce producer backpressure at append acceptance ([#208](https://github.com/s2-streamstore/s2-sdk-go/issues/208))
- Avoid append session startup deadlock in transport handshake ([#209](https://github.com/s2-streamstore/s2-sdk-go/issues/209))
- Set default max inflight to 5 MiB ([#210](https://github.com/s2-streamstore/s2-sdk-go/issues/210))

### Miscellaneous Tasks

- *(release)* V0.13.1 ([#217](https://github.com/s2-streamstore/s2-sdk-go/issues/217))

## [v0.13.0] - 2026-02-07

### Features

- Ignore command records arg ([#188](https://github.com/s2-streamstore/s2-sdk-go/issues/188))

### Bug Fixes

- Idle AppendSession closing with NoSideEffects policy ([#186](https://github.com/s2-streamstore/s2-sdk-go/issues/186))
- Deplete read session wait budget on retry ([#187](https://github.com/s2-streamstore/s2-sdk-go/issues/187))
- Make append session ack timeout retryable instead of fatal ([#189](https://github.com/s2-streamstore/s2-sdk-go/issues/189))
- Graceful drain on append session close ([#190](https://github.com/s2-streamstore/s2-sdk-go/issues/190))
- Validate fencing token length ([#191](https://github.com/s2-streamstore/s2-sdk-go/issues/191))
- Include tail position in RangeNotSatisfiableError ([#192](https://github.com/s2-streamstore/s2-sdk-go/issues/192))
- Make read session tail watchdog effective during blocking IO ([#193](https://github.com/s2-streamstore/s2-sdk-go/issues/193))

### Miscellaneous Tasks

- More tests and endpoint parsing updates ([#185](https://github.com/s2-streamstore/s2-sdk-go/issues/185))
- *(release)* V0.13.0 ([#194](https://github.com/s2-streamstore/s2-sdk-go/issues/194))

## [v0.12.0] - 2026-02-04

### Features

- Add release skill for Claude Code ([#183](https://github.com/s2-streamstore/s2-sdk-go/issues/183))

### Bug Fixes

- Prevent context cancellation race in Producer.Close ([#177](https://github.com/s2-streamstore/s2-sdk-go/issues/177))
- Batcher Close() cancels context before final flush ([#178](https://github.com/s2-streamstore/s2-sdk-go/issues/178))
- RequestProto does not decompress compressed error bodies ([#179](https://github.com/s2-streamstore/s2-sdk-go/issues/179))
- Append retries on network errors ([#180](https://github.com/s2-streamstore/s2-sdk-go/issues/180))
- AppendSession retries to accept old-session acks and close stale sessions ([#181](https://github.com/s2-streamstore/s2-sdk-go/issues/181))

### Miscellaneous Tasks

- Test updates ([#182](https://github.com/s2-streamstore/s2-sdk-go/issues/182))
- *(release)* V0.12.0 ([#184](https://github.com/s2-streamstore/s2-sdk-go/issues/184))

## [v0.11.9] - 2026-01-31

### Bug Fixes

- Prevent duplicate batch sending in AppendSession ([#165](https://github.com/s2-streamstore/s2-sdk-go/issues/165))

### Miscellaneous Tasks

- *(release)* V0.11.9 ([#166](https://github.com/s2-streamstore/s2-sdk-go/issues/166))

## [v0.11.8] - 2026-01-27

### Bug Fixes

- Access token tests ([#161](https://github.com/s2-streamstore/s2-sdk-go/issues/161))
- Negative shift panic in retry logic ([#163](https://github.com/s2-streamstore/s2-sdk-go/issues/163))

### Testing

- Remove redundant basin name validation test cases ([#160](https://github.com/s2-streamstore/s2-sdk-go/issues/160))

### Miscellaneous Tasks

- Update s2-specs to 6f66731 ([#162](https://github.com/s2-streamstore/s2-sdk-go/issues/162))
- *(release)* V0.11.8 ([#164](https://github.com/s2-streamstore/s2-sdk-go/issues/164))

## [v0.11.7] - 2026-01-21

### Features

- Add SDK documentation examples + alter default timeouts, and pagination behavior ([#155](https://github.com/s2-streamstore/s2-sdk-go/issues/155))

### Bug Fixes

- Drain pending records when error channel closes in ReadSession.Next() ([#157](https://github.com/s2-streamstore/s2-sdk-go/issues/157))
- Data race on inflightEntry.attemptStart in AppendSession ([#158](https://github.com/s2-streamstore/s2-sdk-go/issues/158))

### Miscellaneous Tasks

- Metrics tests ([#154](https://github.com/s2-streamstore/s2-sdk-go/issues/154))
- Access token tests ([#156](https://github.com/s2-streamstore/s2-sdk-go/issues/156))
- *(release)* V0.11.7 ([#159](https://github.com/s2-streamstore/s2-sdk-go/issues/159))

## [v0.11.6] - 2026-01-16

### Features

- Re-enable compression for unary requests ([#138](https://github.com/s2-streamstore/s2-sdk-go/issues/138))

### Bug Fixes

- *(bentobox)* MultiStreamInput shutdown ([#135](https://github.com/s2-streamstore/s2-sdk-go/issues/135))

### Testing

- S2-lite integration ([#149](https://github.com/s2-streamstore/s2-sdk-go/issues/149))
- Bento integration ([#152](https://github.com/s2-streamstore/s2-sdk-go/issues/152))

### Miscellaneous Tasks

- Rm accidentally committed bin ([#136](https://github.com/s2-streamstore/s2-sdk-go/issues/136))
- Update specs ([#150](https://github.com/s2-streamstore/s2-sdk-go/issues/150))
- Rename workflow and enable signed commits ([#151](https://github.com/s2-streamstore/s2-sdk-go/issues/151))
- *(release)* V0.11.6 ([#153](https://github.com/s2-streamstore/s2-sdk-go/issues/153))

## [v0.11.5] - 2026-01-12

### Bug Fixes

- Default scheme for localhost to be http ([#132](https://github.com/s2-streamstore/s2-sdk-go/issues/132))
- Producer doesn't pipeline ([#133](https://github.com/s2-streamstore/s2-sdk-go/issues/133))

### Miscellaneous Tasks

- Update integration tests ([#131](https://github.com/s2-streamstore/s2-sdk-go/issues/131))
- Improve starwars example ([#130](https://github.com/s2-streamstore/s2-sdk-go/issues/130))
- *(release)* V0.11.5 ([#134](https://github.com/s2-streamstore/s2-sdk-go/issues/134))

## [v0.11.4] - 2026-01-09

### Features

- Llm generated tests + encoding bugfix [P1] ([#126](https://github.com/s2-streamstore/s2-sdk-go/issues/126))
- Llm generated tests [P2] ([#127](https://github.com/s2-streamstore/s2-sdk-go/issues/127))

### Miscellaneous Tasks

- *(release)* V0.11.4 ([#129](https://github.com/s2-streamstore/s2-sdk-go/issues/129))

## [v0.11.3] - 2026-01-07

### Bug Fixes

- Incorrect user-agent ([#124](https://github.com/s2-streamstore/s2-sdk-go/issues/124))

### Miscellaneous Tasks

- *(release)* V0.11.3 ([#125](https://github.com/s2-streamstore/s2-sdk-go/issues/125))

## [v0.11.2] - 2026-01-05

### Bug Fixes

- Read session wait elapsed time track for retries ([#119](https://github.com/s2-streamstore/s2-sdk-go/issues/119))
- *(bento)* Cache invalidation ([#120](https://github.com/s2-streamstore/s2-sdk-go/issues/120))
- I/o timeout not getting retried ([#121](https://github.com/s2-streamstore/s2-sdk-go/issues/121))

### Miscellaneous Tasks

- Update protos + docs ([#122](https://github.com/s2-streamstore/s2-sdk-go/issues/122))
- *(release)* V0.11.2 ([#123](https://github.com/s2-streamstore/s2-sdk-go/issues/123))

## [v0.11.1] - 2026-01-04

### Bug Fixes

- Race in StreamClient.getHTTPClient initialization ([#113](https://github.com/s2-streamstore/s2-sdk-go/issues/113))
- Producer close should cancel ctx ([#114](https://github.com/s2-streamstore/s2-sdk-go/issues/114))
- Append session error body ([#115](https://github.com/s2-streamstore/s2-sdk-go/issues/115))
- Batcher close logic ([#116](https://github.com/s2-streamstore/s2-sdk-go/issues/116))
- Connection management + user-agent ([#117](https://github.com/s2-streamstore/s2-sdk-go/issues/117))

### Miscellaneous Tasks

- *(release)* V0.11.1 ([#118](https://github.com/s2-streamstore/s2-sdk-go/issues/118))

## [v0.11.0] - 2025-12-31

### Miscellaneous Tasks

- *(release)* V0.11.0 ([#112](https://github.com/s2-streamstore/s2-sdk-go/issues/112))

## [v0.10.0] - 2025-07-23

### Features

- Clamp ([#99](https://github.com/s2-streamstore/s2-sdk-go/issues/99))

### Miscellaneous Tasks

- *(release)* V0.10.0 ([#100](https://github.com/s2-streamstore/s2-sdk-go/issues/100))

## [v0.9.0] - 2025-06-16

### Bug Fixes

- Revoking access token error ([#95](https://github.com/s2-streamstore/s2-sdk-go/issues/95))

### Miscellaneous Tasks

- *(release)* V0.9.0 ([#96](https://github.com/s2-streamstore/s2-sdk-go/issues/96))

## [v0.8.0] - 2025-05-30

### Features

- *(sdk)* Access token requests ([#88](https://github.com/s2-streamstore/s2-sdk-go/issues/88))

### Miscellaneous Tasks

- Update protos ([#86](https://github.com/s2-streamstore/s2-sdk-go/issues/86))
- *(release)* V0.8.0 ([#92](https://github.com/s2-streamstore/s2-sdk-go/issues/92))

## [v0.7.0] - 2025-03-26

### Features

- Implement request timeout ([#56](https://github.com/s2-streamstore/s2-sdk-go/issues/56))

### Miscellaneous Tasks

- *(sdk)* Proto update ([#60](https://github.com/s2-streamstore/s2-sdk-go/issues/60))
- *(release)* V0.7.0 ([#64](https://github.com/s2-streamstore/s2-sdk-go/issues/64))

## [v0.6.0] - 2025-02-25

### Features

- *(sdk)* Configurable compression parameter ([#52](https://github.com/s2-streamstore/s2-sdk-go/issues/52))
- *(bento)* Configurable retry backoff and input start seq num ([#54](https://github.com/s2-streamstore/s2-sdk-go/issues/54))

### Bug Fixes

- *(sdk)* Retry `CANCELLED` gRPC status code ([#53](https://github.com/s2-streamstore/s2-sdk-go/issues/53))

### Miscellaneous Tasks

- *(release)* V0.6.0 ([#55](https://github.com/s2-streamstore/s2-sdk-go/issues/55))

## [v0.5.2] - 2025-02-06

### Features

- Enable GZIP compression ([#49](https://github.com/s2-streamstore/s2-sdk-go/issues/49))

### Miscellaneous Tasks

- *(release)* V0.5.2 ([#51](https://github.com/s2-streamstore/s2-sdk-go/issues/51))

## [v0.5.1] - 2025-02-04

### Bug Fixes

- *(sdk)* Return empty leftovers when whole batch is valid ([#47](https://github.com/s2-streamstore/s2-sdk-go/issues/47))

### Miscellaneous Tasks

- *(release)* V0.5.1 ([#48](https://github.com/s2-streamstore/s2-sdk-go/issues/48))

## [v0.5.0] - 2025-02-03

### Miscellaneous Tasks

- Update minimum Go version to 1.22 ([#45](https://github.com/s2-streamstore/s2-sdk-go/issues/45))
- *(release)* V0.5.0 ([#46](https://github.com/s2-streamstore/s2-sdk-go/issues/46))

## [v0.4.1] - 2025-01-30

### Bug Fixes

- *(bento)* Only ack continuous batches ([#43](https://github.com/s2-streamstore/s2-sdk-go/issues/43))

### Miscellaneous Tasks

- *(release)* V0.4.1 ([#44](https://github.com/s2-streamstore/s2-sdk-go/issues/44))

## [v0.4.0] - 2025-01-29

### Features

- *(bento)* Simplify input plugin ([#41](https://github.com/s2-streamstore/s2-sdk-go/issues/41))

### Miscellaneous Tasks

- *(release)* V0.4.0 ([#42](https://github.com/s2-streamstore/s2-sdk-go/issues/42))

## [v0.3.0] - 2025-01-28

### Features

- Add `s2-bentobox` package ([#36](https://github.com/s2-streamstore/s2-sdk-go/issues/36))
- *(bento)* Support configurable update list interval ([#38](https://github.com/s2-streamstore/s2-sdk-go/issues/38))

### Bug Fixes

- *(bento)* Handle acks without restarting the read session ([#39](https://github.com/s2-streamstore/s2-sdk-go/issues/39))

### Miscellaneous Tasks

- *(release)* V0.3.0 ([#40](https://github.com/s2-streamstore/s2-sdk-go/issues/40))

## [v0.2.1] - 2025-01-21

### Features

- Use `optr` for optional pointer handling ([#29](https://github.com/s2-streamstore/s2-sdk-go/issues/29))

### Miscellaneous Tasks

- *(release)* V0.2.1 ([#35](https://github.com/s2-streamstore/s2-sdk-go/issues/35))

## [v0.2.0] - 2025-01-16

### Features

- Implement `Sender.CloseSend` to close the request stream ([#24](https://github.com/s2-streamstore/s2-sdk-go/issues/24))

### Miscellaneous Tasks

- Update proto ([#26](https://github.com/s2-streamstore/s2-sdk-go/issues/26))
- *(release)* V0.2.0 ([#27](https://github.com/s2-streamstore/s2-sdk-go/issues/27))

## [v0.1.2] - 2025-01-13

### Miscellaneous Tasks

- Update protos ([#22](https://github.com/s2-streamstore/s2-sdk-go/issues/22))
- *(release)* V0.1.2 ([#23](https://github.com/s2-streamstore/s2-sdk-go/issues/23))

## [v0.1.1] - 2025-01-13

### Documentation

- Update README with detailed steps ([#20](https://github.com/s2-streamstore/s2-sdk-go/issues/20))

### Miscellaneous Tasks

- Add script for valid semver tag parsing ([#19](https://github.com/s2-streamstore/s2-sdk-go/issues/19))

## [v0.1.0] - 2025-01-10

### Features

- Add retry support
- Add more connection params ([#5](https://github.com/s2-streamstore/s2-sdk-go/issues/5))
- Support read session resumption ([#7](https://github.com/s2-streamstore/s2-sdk-go/issues/7))
- Append record batching ([#8](https://github.com/s2-streamstore/s2-sdk-go/issues/8))

### Bug Fixes

- CHANGELOG header ([#18](https://github.com/s2-streamstore/s2-sdk-go/issues/18))

### Documentation

- Add documentation comments for exported functions/types ([#11](https://github.com/s2-streamstore/s2-sdk-go/issues/11))
- Package level documentation ([#12](https://github.com/s2-streamstore/s2-sdk-go/issues/12))
- Add examples ([#13](https://github.com/s2-streamstore/s2-sdk-go/issues/13))
- README ([#16](https://github.com/s2-streamstore/s2-sdk-go/issues/16))

### Miscellaneous Tasks

- Update starwars example with flags ([#4](https://github.com/s2-streamstore/s2-sdk-go/issues/4))
- Add github actions for CI ([#6](https://github.com/s2-streamstore/s2-sdk-go/issues/6))
- *(refactor)* Rearrange files ([#15](https://github.com/s2-streamstore/s2-sdk-go/issues/15))
- *(release)* Create release v0.1.0 ([#17](https://github.com/s2-streamstore/s2-sdk-go/issues/17))

<!-- generated by git-cliff -->
