The harness drives the public Go SDK through an HTTP/2 proxy to real S2 Lite.
Each test owns its basin and stream. Lite uses a temporary disk directory; the
managed process is killed on cleanup, with files retained on failure.

It is its own Go module, so its test dependencies stay out of the SDK's. Run
it from this directory. Set `S2_LITE_BIN` to a standalone Lite server or use
the S2 CLI, and `S2_PORCUPINE` to the history checker (below):

```sh
export S2_LITE_BIN=s2
export S2_LITE_ARGS='["lite"]'
go test -race .
```

Replay tests append batches through the proxy, which gives each operation its
own listener, and check retries, ACKs, payloads and the tail against a model
of the stream. The proxy rejects a request before forwarding it, or reads
Lite's commit ACK and then fails the request as if the ACK was lost. Streaming
reads are reset, failed or truncated after a set number of records. Negative
controls corrupt ACKs and records to show the checks reject them. Fuzz bytes
generate the workload and the fault plan:

```sh
go test . -run '^$' -fuzz '^FuzzReplay$' -fuzztime=30s -parallel=1
```

A failure keeps `trace.json` and `wire.json` in the logged artifact directory.
To replay one:

```sh
S2_FAULT_TRACE=/path/to/trace.json go test . -run '^TestReplay$' -count=1
```

Concurrent tests race unary appends, append sessions, Producers, reads and
tail checks on one stream, with `MatchSeqNum`, fencing tokens, and faults. They
record each operation's start and outcome, and check the history with the
linearizability checker from
[s2-verification](https://github.com/s2-streamstore/s2-verification): one
order of the operations must explain every result, including the hash of every
record a read returned. An append counts as definitely failed only if the
SDK's error has no side effects, so a wrongly classified failure shows up as
records the history can't explain. Each acknowledged range must also hold its
records, and every planned fault must fire.

Build the checker at the s2-verification revision that the `fault-tests` job
in `.github/workflows/ci.yml` checks out:

```sh
git clone https://github.com/s2-streamstore/s2-verification /tmp/s2-verification
git -C /tmp/s2-verification checkout <revision>
(cd /tmp/s2-verification/golang/s2-porcupine && go build -o /tmp/s2-porcupine .)
export S2_PORCUPINE=/tmp/s2-porcupine
go test . -run '^$' -fuzz '^FuzzConcurrent$' -fuzztime=30s -parallel=1
```

A concurrent failure keeps `trace.json`, `history.jsonl` and the checker's
visualization. Replay the trace, or recheck the history:

```sh
S2_CONCURRENT_TRACE=/path/to/trace.json go test . -run '^TestConcurrent$' -count=1
$S2_PORCUPINE -file=/path/to/history.jsonl
```

A trace repeats the inputs and faults; Lite's timing and goroutine scheduling
can vary.

`TestLiteDurability` kills Lite after it commits an append but before the SDK
sees the ACK, then restarts it on the same storage. It checks the history and
the acknowledged records, restarts Lite again, and checks the records and the
fencing token survived. To replay a crash trace:

```sh
S2_CONCURRENT_TRACE=/path/to/trace.json go test . -run '^TestLiteDurability$' -count=1
```

`TestConcurrentEndpoint` runs a concurrent trace against an existing endpoint,
such as S2, given `S2_FAULT_ENDPOINT` and `S2_FAULT_ACCESS_TOKEN`. It creates
and deletes its own basin.

Tests requiring a binary skip when it is unset. CI supplies the required
binaries and runs the race detector. `S2_FAULT_OUTPUT` chooses the
artifact parent directory; successful runs clean up their files.
