module github.com/s2-streamstore/s2-sdk-go/internal/faulttest

go 1.26.0

require (
	github.com/s2-streamstore/s2-sdk-go v0.0.0
	github.com/zeebo/xxh3 v1.2.1
	google.golang.org/protobuf v1.36.12
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/klauspost/compress v1.21.0 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace github.com/s2-streamstore/s2-sdk-go => ../..
