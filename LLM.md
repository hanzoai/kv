# LLM.md — Hanzo KV Unified SDK (Go · Rust · C/C++)

Canonical repository: `git@git.zt:hanzoai/kv.git` (promoted from `hanzoai/kv-go`; legacy C Valkey server archived at `hanzoai/kv-v1`).

## Layout (aligned with `zapdb`)

| Path | Language / Artifact | Role |
| :--- | :--- | :--- |
| `.` (`go.mod`) | Go (`hanzo.ai/kv/v10`, package `kv`) | Root Go client + native Pure-PQ binary ZAP `302` transport (`zap_transport.go`). Canonical v10 module path (`hanzo.ai/kv/v10`); legacy v9 clients remain at `hanzoai/kv-go` (`v9.23.x`). |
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
- **Versioning:** `v10.0.0`+ is the canonical ZapDB + Pure-PQ ZAP (`:9999`) generation (`hanzo.ai/kv/v10`, Rust `hanzo-kv 10.x`). The final Valkey-based C server was `v9.2.2` (`hanzoai/kv-v1`), and legacy v9 Go SDK releases remain at `hanzoai/kv-go` (`v9.23.x`). Always patch-bump within v10 (`v10.0.0` -> `v10.0.1`).

## Canonical Standards (HIP-1528)
- **Naming**: plain CS/systems nouns only (`db`, `lease`, `id`, `idempotency`, `redact`, `geo`, `meter`, `drain`, `rpc`, `cluster`, `testutil`); ban poetic/thesaurus-Latin names (`locus`, `tenure`, `mint`, `once`, `scrub`, `locate`, `supply`, `plane`, `coord`, `kit`, `seam`, `wire`, `forge`).
- **Data**: 1 DB per service (`<service>.db` SQLite OSS <-> `<service>` Postgres DB on shared `hanzo-sql`) + `org_id` + fail-closed RLS; zero `s_<52>` schemas except lazy-only `base`; heavy append-only data in `hanzo-datastore` + `s3`.
- **Transport**: unified Pure-PQ mTLS 1.3 ZAP `:9999` (`zap://<host>.zt`) + local UDS; zero HTTP consensus or legacy ports; optional external JSON-RPC only (`127.0.0.1:3690` `hanzod`, `:9630` `luxd`, `:2000` `zood`).
- **Coordination**: multi-agent state and runs go through `hanzo-mcp` (`memory`, `tracker`, `agent`/`inbox`, `think`, `research` ledger).
- **Git & CI**: pushes, PRs, issues, reviews, and CI live strictly on Hanzo Factory (`git@git.zt` / `https://factory.hanzo.ai`) — zero GitHub pushes, zero host builds.
- **Project memory**: `LLM.md` is the only tracked agent doc; keep `CLAUDE.md`, `AGENTS.md`, `GEMINI.md`, and `QWEN.md` as local gitignored symlinks to `LLM.md`.
