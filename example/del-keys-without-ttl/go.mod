module hanzo.ai/kv/example/del-keys-without-ttl

go 1.27.5

replace hanzo.ai/kv/v10 => ../..

require (
	hanzo.ai/kv/v10 v10.0.0
	go.uber.org/zap v1.24.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dgryski/go-rendezvous v0.0.0-20200823014737-9f7001d12a5f // indirect
	go.uber.org/atomic v1.11.0 // indirect
	go.uber.org/multierr v1.9.0 // indirect
)
