<p align="center"><img src=".github/hero.svg" alt="kv" width="880"></p>

<p align="center">
  <strong>Hanzo KV</strong>
</p>

<p align="center">
  High-performance key-value store for the Hanzo ecosystem.<br/>
  In-memory data store used as database, cache, streaming engine, and message broker.
</p>

<p align="center">
  <a href="https://github.com/hanzoai/kv/actions"><img src="https://github.com/hanzoai/kv/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/hanzoai/kv/releases"><img src="https://img.shields.io/github/v/release/hanzoai/kv" alt="Release"></a>
  <a href="https://github.com/hanzoai/kv/blob/main/LICENSE"><img src="https://img.shields.io/github/license/hanzoai/kv" alt="License"></a>
</p>

---

## Features

[![Open in Hanzo](https://hanzo.app/badges/open-in-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/kv&ref=main&action=open) [![Edit with Hanzo](https://hanzo.app/badges/edit-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/kv&ref=main&action=edit) [![Deploy with Hanzo](https://hanzo.app/badges/deploy-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/kv&ref=main&action=deploy)

- **In-memory key-value store** -- sub-millisecond reads and writes
- **RESP protocol** -- speaks RESP2 and RESP3, so existing clients connect unchanged
- **Persistence** -- RDB snapshots and AOF (append-only file) for durability
- **Replication** -- primary-replica with automatic failover via Sentinel
- **Lua scripting** -- server-side scripting for atomic operations
- **Pub/Sub** -- publish and subscribe messaging
- **Streams** -- append-only log data structure for event sourcing
- **Cluster mode** -- horizontal scaling with automatic sharding
- **Modules** -- extensible plugin system for custom data structures
- **ZAP native** — typed binary KV frames over post-quantum mutual TLS on port 9653
- **Multi-arch** -- linux/amd64 and linux/arm64

## Quick Start

### Docker

```bash
docker run -d --name hanzo-kv -p 6379:6379 -p 9653:9653 ghcr.io/hanzoai/kv:9.1.0
```

### Connect

```bash
docker exec -it hanzo-kv kv

127.0.0.1:6379> SET hello world
OK
127.0.0.1:6379> GET hello
"world"
```

Any RESP client also works out of the box.

### Build from Source

The `deps` submodule pins the C libraries in `hanzoai/kv-c`. It uses the
same host and organization as the KV checkout. From a Hanzo Factory clone
of `git@git.hanzo.zt:hanzoai/kv.git`, run this before building with Make,
CMake, or Docker. Repeat after updating KV to a commit that changes the pin.

```bash
git submodule update --init --recursive
```

On Debian or Ubuntu, install `build-essential` for the compiler and Make,
`tcl` for the test runner, and `procps` for the tests that use `ps`:

```bash
sudo apt-get install build-essential tcl procps
```

On macOS, install the Xcode Command Line Tools (`xcode-select --install`).
For tests, make sure a versioned Tcl executable supported by `runtest`
(`tclsh8.5`, `tclsh8.6`, or `tclsh9.0`) is on your PATH.

```bash
make
make test
make install
```

To run just the suites covering core Redis protocol commands, use:

```bash
./runtest --single unit/type/string --single unit/type/hash \
  --single unit/type/list --single unit/expire --single unit/pubsub
```

For a quick throughput baseline against a disposable local server, run
`src/kv-benchmark -h 127.0.0.1 -p 6379 -n 100000 -c 50 -t set,get`.
Record the build, hardware, and client settings alongside the result.

## CLI Tools

| Command | Description |
|---------|-------------|
| `kv` | Interactive CLI (default) |
| `kv-server` | Start KV server |
| `kv-cli` | Command-line client |
| `kv-sentinel` | High-availability sentinel |
| `kv-benchmark` | Performance benchmarking |
| `kv-check-aof` | AOF file integrity check |
| `kv-check-rdb` | RDB file integrity check |

## Configuration

Pass a config file at startup:

```bash
kv-server /etc/kv/kv.conf
```

Or set options via command line:

```bash
kv-server --port 6379 --maxmemory 256mb --appendonly yes
```

## ZAP Binary Protocol

Hanzo KV serves binary ZAP v1 messages of type `ZAP_MSG_KV_BIN` (302) on
port **9653** over mutually authenticated TLS 1.3 with ML-KEM-1024 and
ML-DSA identities. Each frame carries a database index, a command and
length-prefixed binary arguments. A reply contains a status and one typed
value. The wire layout is in [zap_protocol.h](modules/zap/zap_protocol.h).

The engine supplies GET and MGET results directly to typed callbacks. Other
commands use the engine's reply dispatcher. Both paths fill the outgoing
frame once. Each worker starts with 4 KiB of receive space and 512 bytes of
inline reply space. The process shares a 32 MiB budget for dynamically
allocated request and response frames. The maximum individual frame is
16 MiB. These figures exclude TLS, thread stacks and the engine's dataset.

Deploy the engine and `/usr/lib/kv/modules/zap.so` together from a single
verified `oci.hanzo.ai/hanzoai/kv` image digest. The module checks engine
support for write fences and direct string replies before listening.
Remove any older module override when rolling to that image. Roll back the
pair together. A lost reply can leave a write's outcome unknown. Check the
application state before retrying a non-idempotent operation.

### Build and verify

Build from a recursive checkout with the pinned `deps` submodule,
OpenSSL 3.5 or later and Go 1.27. The integration test starts a private
server with temporary test certificates.

```bash
make BUILD_TLS=yes
make -C modules/zap all test
(
  cd cmd/kvha || exit 1
  go test -race -run '^TestNativeZAPModulePurePQmTLS$' .
  GODEBUG=tlsauth=pq go test -run '^$' -bench '^BenchmarkNativeZAP$' -count=5 .
)
```

To start a local server with an existing service identity, set
`HANZO_PQ_TLS_DIR` to a directory containing the trust bundle and the
service certificate and key. Bind the service to loopback for a local test.

```bash
./src/kv-server --port 0 --unixsocket /tmp/kv-local.sock \
  --loadmodule ./modules/zap/zap.so BIND 127.0.0.1 PORT 9653
```

### Module API

Develop custom modules using the KV Module API:

```c
#include "kvmodule.h"

int KVModule_OnLoad(KVModuleCtx *ctx, KVModuleString **argv, int argc) {
    if (KVModule_Init(ctx, "mymod", 1, KVMODULE_APIVER_1) == KVMODULE_ERR)
        return KVMODULE_ERR;
    // register commands...
    return KVMODULE_OK;
}
```

## Client SDKs

| Language | Package | Install |
|----------|---------|---------|
| Python | [hanzo-kv](https://pypi.org/project/hanzo-kv) | `pip install hanzo-kv` |
| Go | [hanzokv/go](https://github.com/hanzokv/go) | `go get github.com/hanzokv/go/v9` |
| Node.js | [hanzokv/js](https://github.com/hanzokv/js) | `npm install @hanzo/kv` |

RESP clients require the separately configured compatibility listener.

## Documentation

Full documentation is available at [docs.hanzo.ai](https://docs.hanzo.ai).

## License

BSD-3-Clause

Copyright (c) 2024-2026 Hanzo AI Inc. All rights reserved.

## Hanzo HA & Quasar Consensus architecture

Hanzo KV (`hanzoai/kv`) retains native replication, persistence and qualified Sentinel failover until integration with Hanzo HA (`hanzoai/ha`, backed by native Quasar consensus from `github.com/luxfi/consensus/protocol/quasar`, with `hanzoai/kine` as the Kubernetes compatibility adapter) demonstrates equivalent safety. Rendezvous hashing in `hanzoai/ha` proposes placement preferences only; Quasar/Kine coordination provides fenced writer ownership. Hanzo Ingress (`hanzoai/ingress`, retiring and absorbing `hanzo-ha-proxy`) owns L4/L7 traffic routing. Do not run two independent writer authorities for a group. Enforce fencing at the mutation boundary; qualify RPO, partitions and recovery. Async replication alone does not establish zero loss. See [HIP-0125](https://github.com/hanzoai/hips/blob/main/HIPs/hip-0125-consensus-plugin-placement-platform.md). This is the target integration contract, not a claim of shipped implementation.
