# Hanzo KV — Unified Pure-PQ ZAP `302` SDK (Go · Rust · C/C++)

Unified multi-language client SDK for **Hanzo KV** speaking native binary **ZAP `302`** (`ZAP_MSG_KV_BIN = 302`) over local `0600` Unix domain sockets (`/run/hanzo/zapdb.sock`) or fail-closed **Pure-PQ mTLS 1.3** (`ML-KEM-1024` + FIPS 204 `ML-DSA-65/87`) on `<host>.zt:9999`.

> **Legacy server archive:** The legacy C Valkey server fork is archived at `hanzoai/kv-v1`. Production KV is served directly by `hanzod` over ZapDB (`:9999` Pure-PQ ZAP `302` and `/run/hanzo/zapdb.sock`).

## Repository Layout

Matches `zapdb`'s multi-language SDK layout while preserving the root Go module 100% intact for existing Go consumers:

```text
hanzoai/kv/
├── go.mod                 # Go module: hanzo.ai/kv (package kv, v1.0.0)
├── zap_transport.go       # Native Go Pure-PQ mTLS 1.3 binary ZAP 302 transport
├── mock/                  # In-process test mock (`hanzo.ai/kv/mock`)
├── lock/                  # Distributed mutex (`hanzo.ai/kv/lock`, `hanzo.ai/kv/lock/kv/kvgo`)
├── cmd/                   # Command formatting helpers (`hanzo.ai/kv/cmd`)
├── metrics/               # Zero-dep stdlib pool metrics collector (`hanzo.ai/kv/metrics`)
├── o11y/                  # Observability sub-module (`hanzo.ai/kv/o11y`)
├── rust/                  # Native Rust client crate (`hanzo-kv`)
│   ├── Cargo.toml
│   └── src/
│       ├── lib.rs         # Client API: get, set, set_ex, del, incr, cas_del, cas_extend, rate_limit, publish, ping
│       ├── codec.rs       # Byte-for-byte ZAP_MSG_KV_BIN (302) frame + binary TLV codec
│       └── transport.rs   # Fail-closed Pure-PQ mTLS 1.3 (MLKEM1024 + ML-DSA-65/87) & UDS transport
└── cpp/                   # C99 / C++23 FFI header & CMake interface target
    ├── CMakeLists.txt     # Exports `hanzo::kv` INTERFACE target
    └── include/
        └── hanzo_kv.h     # C99 ABI + optional C++ RAII wrapper aligned with `zapdb-ffi` (`include/zapdb.h`)
```

## Security & Wire Protocol (`ZAP_MSG_KV_BIN = 302`)

- **Strict Pure-PQ mTLS 1.3:** Pinned exclusively to `ML-KEM-1024` (`NamedGroup::MLKEM1024`) key exchange, TLS 1.3 cipher suites, and FIPS 204 `ML-DSA-65`/`ML-DSA-87` mutual certificates with TLS 1.3 session resumption (`64`-entry LRU cache).
- **Zero Classical / Hybrid Fallback:** Plaintext `tcp://` / `http://`, classical curves, hybrid groups, and `skip_verify=true` are rejected fail-closed.
- **Local UDS Fast Path:** `unix:///run/hanzo/zapdb.sock` (`0600` socket served by `hanzod`).
- **Binary Wire Framing:** `16`-byte header (`"ZAP\0"`, version `1`, `msg_type = 302`, `root_off = 16`, 8-byte aligned `total_size`) + `20`-byte root object + little-endian binary argv / binary TLV (`0x00..=0x06`). Zero JSON and zero RESP bytes on the wire.

### Default Environment Variables

| Variable | Default | Purpose |
| :--- | :--- | :--- |
| `ZAP_TLS_DIR` | `/etc/hanzo/pq-zap-tls` | Directory containing `{ca.crt, tls.crt, tls.key}` (`ML-DSA-65/87`) |
| `ZAP_TLS_SERVER_NAME` | `hanzo-pq-zap.internal` | Expected server TLS SNI |

## Go (`hanzo.ai/kv`)

The canonical Go module path is `hanzo.ai/kv` (`package kv`, `v1.0.0`+) with built-in `hanzo.ai/kv/mock`, `hanzo.ai/kv/lock`, `hanzo.ai/kv/cmd`, `hanzo.ai/kv/metrics`, and companion `hanzo.ai/kv/o11y` sub-module.

```go
package main

import (
    "context"
    "fmt"

    "hanzo.ai/kv"
)

func main() {
    ctx := context.Background()

    // Pure-PQ mTLS 1.3 binary ZAP 302 against <host>.zt:9999
    opts, err := kv.ParseURL("zap+pq://kv.zt/0?tls_dir=/etc/hanzo/pq-zap-tls")
    if err != nil {
        panic(err)
    }
    rdb := kv.NewClient(opts)
    defer rdb.Close()

    if err := rdb.Set(ctx, "greeting", "hello", 0).Err(); err != nil {
        panic(err)
    }
    val, err := rdb.Get(ctx, "greeting").Result()
    if err != nil {
        panic(err)
    }
    fmt.Println(val)
}
```

## Rust (`rust/`, crate `hanzo-kv`)

Pure-Rust synchronous ZAP `302` client built on `rustls` (`aws_lc_rs::kx_group::MLKEM1024`) + `rustls-webpki` (`ML_DSA_65`, `ML_DSA_87`) with `Resumption::in_memory_sessions(64)`.

```rust
use hanzo_kv::Client;

fn main() -> Result<(), hanzo_kv::Error> {
    // Local 0600 UDS or remote Pure-PQ mTLS 1.3 (`zap+pq://kv.zt`)
    let client = Client::open("unix:///run/hanzo/zapdb.sock")?;
    assert_eq!(client.ping()?, "PONG");

    client.set_ex(b"lock:job-1", b"owner-a", 30)?;
    assert_eq!(client.get(b"lock:job-1")?, Some(b"owner-a".to_vec()));
    assert!(client.cas_extend(b"lock:job-1", b"owner-a", 60_000)?);
    assert!(client.cas_del(b"lock:job-1", b"owner-a")?);

    let count = client.incr(b"hits")?;
    let rl = client.rate_limit(b"rl:user:1", 0.001, 10, 60, 1_700_000_000_000_000, 0)?;
    let _receivers = client.publish(b"events:deploy", b"v9.23.2")?;
    println!("hits={count} allowed={} wait_us={}", rl.allowed, rl.wait_us);
    Ok(())
}
```

## C / C++ (`cpp/`, `hanzo::kv`)

`cpp/include/hanzo_kv.h` declares the panic-safe C99 ABI (`hanzo_kv_open`, `hanzo_kv_get`, `hanzo_kv_set`, `hanzo_kv_del`, `hanzo_kv_incr`, `hanzo_kv_cas_del`, `hanzo_kv_cas_extend`, `hanzo_kv_ratelimit`, `hanzo_kv_publish`, `hanzo_kv_ping`, `hanzo_kv_close`) plus a lightweight RAII `hanzo::kv::Client` C++ wrapper, aligned with `zapdb-ffi` (`include/zapdb.h`).

```cmake
add_subdirectory(cpp)
target_link_libraries(my_app PRIVATE hanzo::kv)
```

```c
#include "hanzo_kv.h"

HanzoKvHandle *kv = hanzo_kv_open("unix:///run/hanzo/zapdb.sock");
if (kv != NULL) {
    const uint8_t key[] = "k";
    const uint8_t val[] = "v";
    hanzo_kv_set(kv, key, 1, val, 1, 60);
    hanzo_kv_close(kv);
}
```

## License

- Go root: BSD-2-Clause (`LICENSE`) with Apache-2.0 Pure-PQ ZAP transport (`zap_transport.go`).
- Rust (`rust/`) and C/C++ (`cpp/`) bindings: Apache-2.0 (`Copyright 2026 Hanzo AI, Inc.`).
