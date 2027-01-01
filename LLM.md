# LLM.md — Hanzo KV Unified SDK (Go · Rust · C/C++)

Canonical repository: `git@git.zt:hanzoai/kv.git` (promoted from `hanzoai/kv-go`; legacy C Valkey server archived at `hanzoai/kv-v1`).

## Layout (aligned with `zapdb`)

| Path | Language / Artifact | Role |
| :--- | :--- | :--- |
| `.` (`go.mod`) | Go (`github.com/hanzokv/go/v9`, package `kv`) | Root Go client + native Pure-PQ binary ZAP `302` transport (`zap_transport.go`). **Keep `go.mod` module path intact** for all live Go consumers (`hanzo.ai/kv` vanity alias is separate). |
| `extra/kv{otel,cmd,prometheus,census}` | Go companion modules | Instrumentation & command extensions with independent module tags. |
| `rust/` | Rust crate `hanzo-kv` (`Cargo.toml`, `src/{lib.rs,codec.rs,transport.rs}`) | Native Pure-PQ mTLS 1.3 (`MLKEM1024` + `ML-DSA-65/87`, `Resumption::in_memory_sessions(64)`) + `0600` UDS binary ZAP `302` client (`get`, `set`, `set_ex`, `del`, `incr`, `cas_del`, `cas_extend`, `rate_limit`, `publish`, `ping`). |
| `cpp/` | C99 / C++23 (`include/hanzo_kv.h`, `CMakeLists.txt`) | Header-only C99 FFI declaration + C++ RAII wrapper (`hanzo::kv`) aligned with `zapdb-ffi` (`include/zapdb.h`) and `ZAP_MSG_KV_BIN = 302`. |

## Wire & Security Invariants (NON-NEGOTIABLE)

- **Protocol:** Binary ZAP v1 `ZAP_MSG_KV_BIN = 302` (`16`-byte header `"ZAP\0"`, `20`-byte root, LE binary argv, binary TLV `0x00..=0x06`) targeting `<host>.zt:9999` or local `0600` UDS `/run/hanzo/zapdb.sock`.
- **Transport:** Strict Pure-PQ mTLS 1.3 ONLY (`ML-KEM-1024` + FIPS 204 `ML-DSA-65/87`) or local `0600` UDS. Zero plaintext TCP/HTTP, zero classical curves, zero hybrid `X25519MLKEM768`, zero `skip_verify=true`.
- **Go vocabulary:** `kv` (`kv.NewClient`, `kv.Options`, `kv.Nil`, `kv.UniversalClient`), URL schemes `zap+pq://`, `zap+purepq://`, `zap://`, `kv://`, `kvs://`, `unix://`.
- **Rust & C/C++ endpoints:** Strictly `unix://` and `zap+pq://` (`zap+purepq://`, `zap://`); fail-closed on all other schemes.

## Ecosystem Map

| Repo | Role |
| :--- | :--- |
| `hanzoai/kv` | This unified Go / Rust / C++ Pure-PQ ZAP `302` SDK |
| `hanzoai/kv-v1` | Archived legacy C Valkey server fork |
| `hanzokv/js` | TypeScript client (`@hanzo/kv`) |
| `hanzokv/mock` | Test mock typed against this Go client |
| `hanzokv/lock` | Distributed locks adapter |
| `hanzoai/node` (`hanzod`) | Production KV server (`:9999` ZAP `302` + `/run/hanzo/zapdb.sock` on ZapDB) |

## Builds & Versioning

- **CI Only:** Run builds and test suites in Factory CI (`hanzo build --cloud` / `hanzo test --cloud`), never on live cluster hosts (`dgx`, `evo`, `van`). Only formatting (`gofmt`, `rustfmt --check`) and `GOTOOLCHAIN=local go mod tidy` run locally.
- **Versioning:** Always patch-bump (`v9.23.1` -> `v9.23.2`). The Go root stays on `/v9` forever; `v9.21.1` is the floor for `github.com/hanzokv/go/v9` and `v9.22.0` for the `kv` package rename.
