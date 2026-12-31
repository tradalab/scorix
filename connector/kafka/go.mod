module github.com/tradalab/scorix/connector/kafka

go 1.27.0

toolchain go1.27.5

require (
	github.com/tradalab/scorix v0.50.0
	github.com/twmb/franz-go v1.21.6
	github.com/twmb/franz-go/pkg/kmsg v1.13.1
	google.golang.org/protobuf v1.36.11
)

require (
	github.com/klauspost/compress v1.20.2 // indirect
	github.com/pierrec/lz4/v4 v4.1.26 // indirect
)

replace github.com/tradalab/scorix => ../..
