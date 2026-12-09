The harness drives the public Go SDK through an HTTP/2 proxy to real S2 Lite.
Each test owns its basin and stream. Lite uses a temporary disk directory; the
managed process is killed on cleanup, with files retained on failure.

Set `S2_LITE_BIN` to a standalone Lite server or use the S2 CLI:

```sh
export S2_LITE_BIN=s2
export S2_LITE_ARGS='["lite"]'
go test -race ./internal/faulttest
```

Replay tests append batches through the proxy, which gives each operation its
own listener, and check retries, ACKs, payloads and the tail against a model
of the stream. The proxy rejects a request before forwarding it, or reads
Lite's commit ACK and then fails the request as if the ACK was lost. Streaming
reads are reset, failed or truncated after a set number of records. Negative
controls corrupt ACKs and records to show the checks reject them. Fuzz bytes
generate the workload and the fault plan:

```sh
go test ./internal/faulttest -run '^$' -fuzz '^FuzzReplay$' -fuzztime=30s -parallel=1
```

A failure keeps `trace.json` and `wire.json` in the logged artifact directory.
To replay one:

```sh
S2_FAULT_TRACE=/path/to/trace.json go test ./internal/faulttest -run '^TestReplay$' -count=1
```

Tests requiring a binary skip when it is unset. CI supplies the required
binaries and runs the race detector. `S2_FAULT_OUTPUT` chooses the
artifact parent directory; successful runs clean up their files.
