module github.com/hanzokv/go/example/scan-struct

go 1.27.5

replace github.com/hanzokv/go/v9 => ../..

require (
	github.com/davecgh/go-spew v1.1.1
	github.com/hanzokv/go/v9 v9.18.0-beta.2
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dgryski/go-rendezvous v0.0.0-20200823014737-9f7001d12a5f // indirect
	go.uber.org/atomic v1.11.0 // indirect
)
