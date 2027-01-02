# Observability instrumentation for Hanzo KV

## Installation

```bash
go get hanzo.ai/kv/o11y
```

## Usage

Tracing and metrics are enabled by adding hooks:

```go
import (
    "hanzo.ai/kv"
    "hanzo.ai/kv/o11y"
)

rdb := kv.NewClient(&kv.Options{...})

// Enable tracing instrumentation.
if err := o11y.InstrumentTracing(rdb); err != nil {
	panic(err)
}

// Enable metrics instrumentation.
if err := o11y.InstrumentMetrics(rdb); err != nil {
	panic(err)
}
```

See [example](../example/o11y) for details.
