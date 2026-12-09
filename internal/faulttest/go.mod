module github.com/s2-streamstore/s2-sdk-go/internal/faulttest

go 1.26.0

require (
	github.com/s2-streamstore/s2-sdk-go v0.0.0
	github.com/zeebo/xxh3 v1.1.0
	google.golang.org/protobuf v1.34.0
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/klauspost/cpuid/v2 v2.2.10 // indirect
	golang.org/x/net v0.61.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/text v0.43.0 // indirect
)

replace github.com/s2-streamstore/s2-sdk-go => ../..
