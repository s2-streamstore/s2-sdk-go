<div align="center">
  <p>
    <!-- Light mode logo -->
    <a href="https://s2.dev#gh-light-mode-only">
      <img src="./assets/s2-black.png" height="60">
    </a>
    <!-- Dark mode logo -->
    <a href="https://s2.dev#gh-dark-mode-only">
      <img src="./assets/s2-white.png" height="60">
    </a>
  </p>

  <h1>Go SDK for S2</h1>

  <p>
    <!-- pkg.go.dev -->
    <a href="https://pkg.go.dev/github.com/s2-streamstore/s2-sdk-go/s2"><img src="https://pkg.go.dev/badge/github.com/s2-streamstore/s2-sdk-go/s2.svg" /></a>
    <!-- Discord (chat) -->
    <a href="https://discord.gg/vTCs7kMkAf"><img src="https://img.shields.io/discord/1209937852528599092?logo=discord" /></a>
    <!-- Github Actions (CI) -->
    <a href="https://github.com/s2-streamstore/s2-sdk-go/actions?query=branch%3Amain++"><img src="https://github.com/s2-streamstore/s2-sdk-go/actions/workflows/ci.yml/badge.svg" /></a>
    <!-- LICENSE -->
    <a href="./LICENSE"><img src="https://img.shields.io/github/license/s2-streamstore/s2-sdk-go" /></a>
  </p>
</div>

The Go SDK provides ergonomic wrappers and utilities to interact with the
[S2 API](https://s2.dev/docs).

## Getting started

1. Create a new Go project:
   ```bash
   mkdir s2-example
   cd s2-example
   go mod init example.com/s2-example
   ```

2. Add the SDK dependency:
   ```bash
   go get github.com/s2-streamstore/s2-sdk-go/s2@latest
   ```

3. Generate an authentication token by logging onto the web console at
   [s2.dev](https://s2.dev/dashboard).

4. Set the token as an environment variable:
   ```bash
   export S2_ACCESS_TOKEN="<your auth token>"
   ```

5. Create a simple program:
   ```go
   package main

   import (
       "context"
       "fmt"
       "log"
       "os"

       "github.com/s2-streamstore/s2-sdk-go/s2"
   )

   func main() {
       client, err := s2.New(os.Getenv("S2_ACCESS_TOKEN"), nil)
       if err != nil {
           log.Fatal(err)
       }

       for basin, err := range client.Basins.ListAll(context.Background(), nil) {
           if err != nil {
               log.Fatal(err)
           }
           fmt.Printf("Basin: %s\n", basin.Name)
       }
   }
   ```

   Run with `go run main.go`.

## Examples

The [`examples/`](./examples) directory contains various examples:

| Example | Description |
|---------|-------------|
| [`create_basin`](./examples/create_basin) | Create a basin with a default retention policy |
| [`reconfigure_basin`](./examples/reconfigure_basin) | Change a basin's configuration |
| [`delete_basin`](./examples/delete_basin) | Delete a basin |
| [`list_all_basins`](./examples/list_all_basins) | List basins across pages |
| [`create_stream`](./examples/create_stream) | Create a stream with client-required timestamps |
| [`reconfigure_stream`](./examples/reconfigure_stream) | Change a stream's retention policy |
| [`delete_stream`](./examples/delete_stream) | Delete a stream |
| [`list_streams`](./examples/list_streams) | List one page of streams by prefix |
| [`unary`](./examples/unary) | Append and read with single requests |
| [`get_latest_record`](./examples/get_latest_record) | Read the last record in a stream |
| [`explicit_trim`](./examples/explicit_trim) | Trim a stream with a command record |
| [`append_session`](./examples/append_session) | High-throughput appends with backpressure |
| [`producer`](./examples/producer) | Submit single records and let the SDK batch them |
| [`consumer`](./examples/consumer) | Follow a stream with a read session |
| [`caught_up`](./examples/caught_up) | Read until caught up with the tail, then keep following |
| [`issue_access_token`](./examples/issue_access_token) | Issue a scoped access token |
| [`log_streamer`](./examples/log_streamer) | Stream log lines through S2 |
| [`starwars`](./examples/starwars) | Stream Star Wars ASCII animation through S2 |

Most examples read the basin and stream from the environment:
```bash
export S2_ACCESS_TOKEN="<your auth token>"
export S2_BASIN="<basin name>"
export S2_STREAM="<stream name>"
go run ./examples/producer
```

### Starwars

For a fun demo, try streaming the Star Wars ASCII animation through S2:

```bash
# edit the code to set an appropriate basin and stream
export S2_ACCESS_TOKEN="<your auth token>"
go run ./examples/starwars -basin "<basin name>" -stream "<stream name>"
```

## SDK Docs and Reference

Head over to [pkg.go.dev](https://pkg.go.dev/github.com/s2-streamstore/s2-sdk-go/s2)
for detailed documentation and package reference.

## Feedback

We use [Github Issues](https://github.com/s2-streamstore/s2-sdk-go/issues) to
track feature requests and issues with the SDK. If you wish to provide feedback,
report a bug or request a feature, feel free to open a Github issue.

### Contributing

Developers are welcome to submit Pull Requests on the repository. If there is
no tracking issue for the bug or feature request corresponding to the PR, we
encourage you to open one for discussion before submitting the PR.

## Reach out to us

Join our [Discord](https://discord.gg/vTCs7kMkAf) server. We would love to hear
from you.

You can also email us at [hi@s2.dev](mailto:hi@s2.dev).

## License

This project is licensed under the [MIT License](./LICENSE).
