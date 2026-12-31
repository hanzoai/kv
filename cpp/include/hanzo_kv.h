/*
 * Copyright (c) 2026, Hanzo AI, Inc. All rights reserved.
 * Licensed under the Apache License, Version 2.0.
 *
 * Hanzo KV C99 / C++23 FFI — panic-safe C-ABI for binary ZAP 302 (`ZAP_MSG_KV_BIN`)
 * over local 0600 Unix domain sockets (`unix:///run/hanzo/zapdb.sock`) or
 * fail-closed Pure-PQ mTLS 1.3 (`ML-KEM-1024` + `ML-DSA-65/87`, `zap+pq://127.0.0.1:9182`).
 *
 * Aligned with `zapdb-ffi` (`include/zapdb.h`). Plaintext TCP/HTTP schemes are
 * rejected fail-closed.
 */

#ifndef HANZO_KV_H
#define HANZO_KV_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/** ZAP v1 wire version. */
#define HANZO_KV_ZAP_VERSION 1u

/** ZAP message type for binary KV request/reply frames (`ZAP_MSG_KV_BIN = 302`). */
#define HANZO_KV_ZAP_MSG_BIN 302u

/** Fixed ZAP v1 header size in bytes. */
#define HANZO_KV_ZAP_HEADER_SIZE 16u

/** Fixed ZAP v1 KV root object size in bytes. */
#define HANZO_KV_ZAP_ROOT_SIZE 20u

/** Default Pure-PQ ZAP KV port on `hanzod`. */
#define HANZO_KV_ZAP_DEFAULT_PORT 9182u

/** Default local 0600 Unix domain socket path on `hanzod`. */
#define HANZO_KV_DEFAULT_UDS_PATH "/run/hanzo/zapdb.sock"

/** Default mounted Pure-PQ mTLS 1.3 bundle directory (`{ca.crt, tls.crt, tls.key}`). */
#define HANZO_KV_DEFAULT_TLS_DIR "/etc/hanzo/pq-zap-tls"

/** Default Pure-PQ ZAP TLS SNI server name. */
#define HANZO_KV_DEFAULT_SERVER_NAME "hanzo-pq-zap.internal"

/** Binary TLV value tags matching `ZAP_VAL_*` in `ZAP_MSG_KV_BIN = 302`. */
typedef enum HanzoKvValueKind {
    HANZO_KV_VAL_NULL = 0x00,
    HANZO_KV_VAL_STRING = 0x01,
    HANZO_KV_VAL_INT64 = 0x02,
    HANZO_KV_VAL_ERROR = 0x03,
    HANZO_KV_VAL_ARRAY = 0x04,
    HANZO_KV_VAL_BOOL = 0x05,
    HANZO_KV_VAL_DOUBLE = 0x06
} HanzoKvValueKind;

/** Opaque Hanzo KV client handle (thread-safe). */
typedef struct HanzoKvHandle HanzoKvHandle;

/** Output structure populated by `hanzo_kv_ratelimit`. */
typedef struct HanzoKvRateLimitResult {
    int32_t allowed; /**< 1 if allowed, 0 if throttled. */
    int64_t wait_us; /**< Suggested wait duration in microseconds. */
} HanzoKvRateLimitResult;

/**
 * Returns the thread-local NUL-terminated UTF-8 error message from the last
 * failed FFI call on the calling thread, or NULL if no error is recorded.
 * The returned pointer remains valid until the next Hanzo KV FFI call on the
 * same thread. Do NOT free the returned pointer.
 */
const char *hanzo_kv_last_error(void);

/**
 * Opens a Hanzo KV binary ZAP 302 client handle.
 *
 * Accepted endpoint URIs (fail-closed on all other schemes):
 * - Local 0600 Unix domain socket: `unix:///run/hanzo/zapdb.sock`
 * - Pure-PQ mTLS 1.3 (`ML-KEM-1024` + `ML-DSA-65/87`): `zap+pq://127.0.0.1:9182`
 *
 * Plaintext TCP, HTTP, and classical or hybrid TLS schemes are rejected.
 * Returns NULL on error (inspect `hanzo_kv_last_error()`).
 */
HanzoKvHandle *hanzo_kv_open(const char *uri);

/** Closes and frees a `HanzoKvHandle`. Passing NULL is a safe no-op. */
void hanzo_kv_close(HanzoKvHandle *kv);

/**
 * Frees a byte buffer previously allocated by `hanzo_kv_get`.
 * Passing NULL or `len == 0` is a safe no-op.
 */
void hanzo_kv_free_bytes(uint8_t *ptr, size_t len);

/**
 * Sends `PING` over ZAP 302.
 * Returns 0 on success (`PONG`), -1 on error.
 */
int32_t hanzo_kv_ping(HanzoKvHandle *kv);

/**
 * Retrieves `key` via ZAP 302 `GET`.
 *
 * Returns:
 * - `1` if found (`*out_val` and `*out_val_len` are set; free non-NULL `*out_val`
 *   using `hanzo_kv_free_bytes(*out_val, *out_val_len)`).
 * - `0` if not found (`*out_val = NULL`, `*out_val_len = 0`).
 * - `-1` on error (inspect `hanzo_kv_last_error()`).
 */
int32_t hanzo_kv_get(
    HanzoKvHandle *kv,
    const uint8_t *key,
    size_t key_len,
    uint8_t **out_val,
    size_t *out_val_len
);

/**
 * Inserts or overwrites `key` -> `val` via ZAP 302 `SET`.
 * Pass `ttl_secs == 0` for no expiration, or `ttl_secs > 0` for `SET ... EX ttl_secs`.
 * Returns 0 on success, -1 on error.
 */
int32_t hanzo_kv_set(
    HanzoKvHandle *kv,
    const uint8_t *key,
    size_t key_len,
    const uint8_t *val,
    size_t val_len,
    uint64_t ttl_secs
);

/**
 * Deletes `key` via ZAP 302 `DEL`.
 * Returns `1` if deleted, `0` if absent, or `-1` on error.
 */
int32_t hanzo_kv_del(
    HanzoKvHandle *kv,
    const uint8_t *key,
    size_t key_len
);

/**
 * Atomically increments the integer stored at `key` via ZAP 302 `INCR`.
 * Writes the new value into `*out_val` when non-NULL.
 * Returns 0 on success, -1 on error.
 */
int32_t hanzo_kv_incr(
    HanzoKvHandle *kv,
    const uint8_t *key,
    size_t key_len,
    int64_t *out_val
);

/**
 * Atomically deletes `key` only if its current value equals `expected`
 * via ZAP 302 `CASDEL`.
 * Returns `1` if deleted, `0` on mismatch/absent, or `-1` on error.
 */
int32_t hanzo_kv_cas_del(
    HanzoKvHandle *kv,
    const uint8_t *key,
    size_t key_len,
    const uint8_t *expected,
    size_t expected_len
);

/**
 * Atomically extends `key`'s TTL to `ttl_ms` milliseconds only if its current
 * value equals `expected` via ZAP 302 `CASEXTEND`.
 * Returns `1` if extended, `0` on mismatch/absent, or `-1` on error.
 */
int32_t hanzo_kv_cas_extend(
    HanzoKvHandle *kv,
    const uint8_t *key,
    size_t key_len,
    const uint8_t *expected,
    size_t expected_len,
    int64_t ttl_ms
);

/**
 * Evaluates the native token-bucket `RATELIMIT` command over ZAP 302.
 * Populates `*out_res` on success.
 * Returns 0 on success, -1 on error.
 */
int32_t hanzo_kv_ratelimit(
    HanzoKvHandle *kv,
    const uint8_t *key,
    size_t key_len,
    double rate_per_us,
    int64_t burst,
    int64_t ttl_secs,
    int64_t now_us,
    int64_t max_delay_us,
    HanzoKvRateLimitResult *out_res
);

/**
 * Publishes `msg` to `channel` via ZAP 302 `PUBLISH`.
 * Writes the delivered subscriber count to `*out_receivers` when non-NULL.
 * Returns 0 on success, -1 on error.
 */
int32_t hanzo_kv_publish(
    HanzoKvHandle *kv,
    const uint8_t *channel,
    size_t channel_len,
    const uint8_t *msg,
    size_t msg_len,
    int64_t *out_receivers
);

#ifdef __cplusplus
} /* extern "C" */

#include <cstddef>
#include <cstdint>
#include <optional>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace hanzo::kv {

/**
 * Lightweight RAII C++ wrapper over `HanzoKvHandle` (`unix://` or `zap+pq://`
 * Pure-PQ mTLS 1.3 ZAP 302 transport).
 */
class Client final {
public:
    Client() noexcept = default;
    explicit Client(HanzoKvHandle *raw) noexcept : handle_(raw) {}

    Client(const Client &) = delete;
    Client &operator=(const Client &) = delete;

    Client(Client &&other) noexcept : handle_(std::exchange(other.handle_, nullptr)) {}
    Client &operator=(Client &&other) noexcept {
        if (this != &other) {
            close();
            handle_ = std::exchange(other.handle_, nullptr);
        }
        return *this;
    }

    ~Client() noexcept { close(); }

    [[nodiscard]] static Client open(const char *uri) noexcept {
        return Client(::hanzo_kv_open(uri));
    }

    [[nodiscard]] bool is_open() const noexcept { return handle_ != nullptr; }
    [[nodiscard]] HanzoKvHandle *raw() const noexcept { return handle_; }

    void close() noexcept {
        if (handle_ != nullptr) {
            ::hanzo_kv_close(handle_);
            handle_ = nullptr;
        }
    }

    [[nodiscard]] std::optional<std::vector<std::uint8_t>> get(std::string_view key) const {
        std::uint8_t *buf = nullptr;
        std::size_t len = 0;
        const std::int32_t rc = ::hanzo_kv_get(
            handle_,
            reinterpret_cast<const std::uint8_t *>(key.data()),
            key.size(),
            &buf,
            &len
        );
        if (rc != 1) {
            return std::nullopt;
        }
        std::vector<std::uint8_t> out(buf, buf + len);
        ::hanzo_kv_free_bytes(buf, len);
        return out;
    }

    [[nodiscard]] bool set(
        std::string_view key,
        std::string_view val,
        std::uint64_t ttl_secs = 0
    ) const noexcept {
        return ::hanzo_kv_set(
                   handle_,
                   reinterpret_cast<const std::uint8_t *>(key.data()),
                   key.size(),
                   reinterpret_cast<const std::uint8_t *>(val.data()),
                   val.size(),
                   ttl_secs
               ) == 0;
    }

    [[nodiscard]] std::int32_t del(std::string_view key) const noexcept {
        return ::hanzo_kv_del(
            handle_,
            reinterpret_cast<const std::uint8_t *>(key.data()),
            key.size()
        );
    }

    [[nodiscard]] std::int32_t cas_del(
        std::string_view key,
        std::string_view expected
    ) const noexcept {
        return ::hanzo_kv_cas_del(
            handle_,
            reinterpret_cast<const std::uint8_t *>(key.data()),
            key.size(),
            reinterpret_cast<const std::uint8_t *>(expected.data()),
            expected.size()
        );
    }

    [[nodiscard]] std::int32_t cas_extend(
        std::string_view key,
        std::string_view expected,
        std::int64_t ttl_ms
    ) const noexcept {
        return ::hanzo_kv_cas_extend(
            handle_,
            reinterpret_cast<const std::uint8_t *>(key.data()),
            key.size(),
            reinterpret_cast<const std::uint8_t *>(expected.data()),
            expected.size(),
            ttl_ms
        );
    }

    [[nodiscard]] bool ratelimit(
        std::string_view key,
        double rate_per_us,
        std::int64_t burst,
        std::int64_t ttl_secs,
        std::int64_t now_us,
        std::int64_t max_delay_us,
        HanzoKvRateLimitResult &out_res
    ) const noexcept {
        return ::hanzo_kv_ratelimit(
                   handle_,
                   reinterpret_cast<const std::uint8_t *>(key.data()),
                   key.size(),
                   rate_per_us,
                   burst,
                   ttl_secs,
                   now_us,
                   max_delay_us,
                   &out_res
               ) == 0;
    }

    [[nodiscard]] static std::string last_error() {
        const char *msg = ::hanzo_kv_last_error();
        return msg != nullptr ? std::string(msg) : std::string();
    }

private:
    HanzoKvHandle *handle_ = nullptr;
};

} // namespace hanzo::kv

#endif /* __cplusplus */

#endif /* HANZO_KV_H */
