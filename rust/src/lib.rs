// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Licensed under the Apache License, Version 2.0.

//! Hanzo KV Rust client speaking native binary ZAP `302` (`ZAP_MSG_KV_BIN = 302`)
//! strictly over local `0600` UDS (`/run/hanzo/zapdb.sock`) or fail-closed
//! Pure-PQ mTLS 1.3 (`ML-KEM-1024` + FIPS 204 `ML-DSA-65/87`) on `<host>.zt:9999`.

#![deny(clippy::all, clippy::unwrap_used)]

pub mod codec;
pub mod transport;

pub use codec::{
    decode_binary_argv, decode_kv_request, decode_kv_response, encode_binary_argv,
    encode_kv_request, encode_kv_request_into, encode_kv_response, encode_kv_response_into,
    read_kv_frame, read_kv_frame_into, write_kv_frame, ZapKvValue, ZAP_KV_DEFAULT_PORT,
    ZAP_KV_HEADER_SIZE, ZAP_KV_MAGIC, ZAP_KV_MAX_ARGS, ZAP_KV_MAX_CMD_LEN, ZAP_KV_MAX_FRAME,
    ZAP_KV_ROOT_SIZE, ZAP_KV_VERSION, ZAP_MSG_KV_BIN, ZAP_VAL_ARRAY, ZAP_VAL_BOOL, ZAP_VAL_DOUBLE,
    ZAP_VAL_ERROR, ZAP_VAL_INT64, ZAP_VAL_NULL, ZAP_VAL_STRING,
};
pub use transport::{
    build_pure_pq_client_config, pure_pq_zap_crypto_provider, Endpoint, PurePqTlsConfig, Transport,
    DEFAULT_UDS_PATH, DEFAULT_ZAP_SERVER_NAME, DEFAULT_ZAP_TLS_DIR,
};

use std::fmt;
use std::io;
use std::sync::Mutex;

/// Error returned by Hanzo KV ZAP `302` operations.
#[derive(Debug)]
pub enum Error {
    /// Fail-closed violation of Pure-PQ mTLS 1.3 (`ML-KEM-1024` + `ML-DSA-65/87`) policy.
    PurePqRequired(String),
    /// Malformed endpoint URI or parameter.
    InvalidUrl(String),
    /// Wire framing or TLV decoding failure.
    Protocol(String),
    /// Error returned by `hanzod` inside a ZAP `302` reply.
    Server(String),
    /// Underlying socket or I/O error.
    Io(io::Error),
    /// Internal connection mutex was poisoned.
    Poisoned,
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::PurePqRequired(m) | Self::InvalidUrl(m) | Self::Protocol(m) | Self::Server(m) => {
                f.write_str(m)
            }
            Self::Io(e) => write!(f, "kv zap io: {e}"),
            Self::Poisoned => f.write_str("kv zap: connection lock poisoned"),
        }
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Io(e) => Some(e),
            _ => None,
        }
    }
}

impl From<io::Error> for Error {
    fn from(err: io::Error) -> Self {
        Self::Io(err)
    }
}

/// Result returned by [`Client::rate_limit`] (`RATELIMIT` command on `hanzod`).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct RateLimitResult {
    /// `true` when the request is admitted; `false` when rejected by the limiter.
    pub allowed: bool,
    /// Suggested wait duration in microseconds before retrying.
    pub wait_us: i64,
}

/// Thread-safe Hanzo KV binary ZAP `302` client.
pub struct Client {
    endpoint: Endpoint,
    transport: Mutex<Transport>,
}

impl Client {
    /// Opens a client connected to `uri` (`unix:///run/hanzo/zapdb.sock` or
    /// `zap+pq://kv.zt:9999`). Rejects plaintext schemes fail-closed.
    pub fn open(uri: &str) -> Result<Self, Error> {
        let endpoint = Endpoint::parse(uri)?;
        let transport = Transport::connect(&endpoint, None)?;
        Ok(Self {
            endpoint,
            transport: Mutex::new(transport),
        })
    }

    /// Opens a `zap+pq://` client with explicit Pure-PQ mTLS 1.3 credentials.
    pub fn open_with_tls(uri: &str, tls: &PurePqTlsConfig) -> Result<Self, Error> {
        let endpoint = Endpoint::parse(uri)?;
        let transport = Transport::connect(&endpoint, Some(tls))?;
        Ok(Self {
            endpoint,
            transport: Mutex::new(transport),
        })
    }

    /// Returns the parsed endpoint this client targets.
    #[must_use]
    pub fn endpoint(&self) -> &Endpoint {
        &self.endpoint
    }

    /// Returns the logical database index selected by this client.
    #[must_use]
    pub fn db(&self) -> u32 {
        self.endpoint.db()
    }

    /// Executes an arbitrary binary ZAP `302` KV command against `hanzod`.
    pub fn exec(&self, op: &str, args: &[&[u8]]) -> Result<ZapKvValue, Error> {
        let mut guard = self.transport.lock().map_err(|_| Error::Poisoned)?;
        let (status, val) = guard.round_trip_cmd(self.endpoint.db(), op, args)?;
        drop(guard);

        if let ZapKvValue::Error(msg) = val {
            return Err(Error::Server(msg));
        }
        if status != 0 && status != 200 {
            let msg = match val {
                ZapKvValue::String(bytes) if !bytes.is_empty() => {
                    String::from_utf8_lossy(&bytes).into_owned()
                }
                _ => format!("ERR zap kv status {status}"),
            };
            return Err(Error::Server(msg));
        }
        Ok(val)
    }

    /// Sends `PING` and returns the server reply (typically `"PONG"`).
    pub fn ping(&self) -> Result<String, Error> {
        match self.exec("PING", &[])? {
            ZapKvValue::String(bytes) => Ok(String::from_utf8_lossy(&bytes).into_owned()),
            other => Err(Error::Protocol(format!(
                "kv zap: unexpected PING reply {other:?}"
            ))),
        }
    }

    /// Fetches `key`, returning `Ok(None)` when absent.
    pub fn get(&self, key: &[u8]) -> Result<Option<Vec<u8>>, Error> {
        match self.exec("GET", &[key])? {
            ZapKvValue::Null => Ok(None),
            ZapKvValue::String(bytes) => Ok(Some(bytes)),
            other => Err(Error::Protocol(format!(
                "kv zap: unexpected GET reply {other:?}"
            ))),
        }
    }

    /// Sets `key` to `value` without an expiration.
    pub fn set(&self, key: &[u8], value: &[u8]) -> Result<(), Error> {
        let _ = self.exec("SET", &[key, value])?;
        Ok(())
    }

    /// Sets `key` to `value` with a TTL of `ttl_secs` seconds (`SET key val EX ttl_secs`).
    pub fn set_ex(&self, key: &[u8], value: &[u8], ttl_secs: u64) -> Result<(), Error> {
        let mut ttl_buf = [0u8; 24];
        let ttl = fmt_u64(ttl_secs, &mut ttl_buf);
        let _ = self.exec("SET", &[key, value, b"EX".as_slice(), ttl])?;
        Ok(())
    }

    /// Deletes one or more `keys`, returning the number of keys removed.
    pub fn del(&self, keys: &[&[u8]]) -> Result<i64, Error> {
        if keys.is_empty() {
            return Ok(0);
        }
        expect_i64("DEL", self.exec("DEL", keys)?)
    }

    /// Atomically increments the integer stored at `key`, returning the new value.
    pub fn incr(&self, key: &[u8]) -> Result<i64, Error> {
        expect_i64("INCR", self.exec("INCR", &[key])?)
    }

    /// Atomically deletes `key` only if its current value equals `expected` (`CASDEL`).
    pub fn cas_del(&self, key: &[u8], expected: &[u8]) -> Result<bool, Error> {
        expect_bool_or_int("CASDEL", self.exec("CASDEL", &[key, expected])?)
    }

    /// Atomically extends `key`'s TTL to `ttl_ms` milliseconds only if its
    /// current value equals `expected` (`CASEXTEND`).
    pub fn cas_extend(&self, key: &[u8], expected: &[u8], ttl_ms: i64) -> Result<bool, Error> {
        let mut ttl_buf = [0u8; 24];
        let ttl = fmt_i64(ttl_ms, &mut ttl_buf);
        expect_bool_or_int("CASEXTEND", self.exec("CASEXTEND", &[key, expected, ttl])?)
    }

    /// Evaluates the native token-bucket `RATELIMIT` command on `hanzod`.
    #[allow(clippy::too_many_arguments)]
    pub fn rate_limit(
        &self,
        key: &[u8],
        rate_per_us: f64,
        burst: i64,
        ttl_secs: i64,
        now_us: i64,
        max_delay_us: i64,
    ) -> Result<RateLimitResult, Error> {
        let mut rate_buf = [0u8; 32];
        let rate_bytes = fmt_f64(rate_per_us, &mut rate_buf);
        let mut burst_buf = [0u8; 24];
        let mut ttl_buf = [0u8; 24];
        let mut now_buf = [0u8; 24];
        let mut delay_buf = [0u8; 24];
        let val = self.exec(
            "RATELIMIT",
            &[
                key,
                rate_bytes.as_ref(),
                fmt_i64(burst, &mut burst_buf),
                fmt_i64(ttl_secs, &mut ttl_buf),
                fmt_i64(now_us, &mut now_buf),
                fmt_i64(max_delay_us, &mut delay_buf),
            ],
        )?;
        parse_ratelimit_reply(val)
    }

    /// Publishes `message` to `channel`, returning the receiver count (`PUBLISH`).
    pub fn publish(&self, channel: &[u8], message: &[u8]) -> Result<i64, Error> {
        expect_i64("PUBLISH", self.exec("PUBLISH", &[channel, message])?)
    }
}

fn fmt_f64(v: f64, buf: &mut [u8; 32]) -> std::borrow::Cow<'_, [u8]> {
    use std::io::Write;
    let mut cur = &mut buf[..];
    let start_len = cur.len();
    if write!(cur, "{v}").is_ok() {
        let written = start_len - cur.len();
        std::borrow::Cow::Borrowed(&buf[..written])
    } else {
        std::borrow::Cow::Owned(v.to_string().into_bytes())
    }
}

fn fmt_u64(mut n: u64, buf: &mut [u8; 24]) -> &[u8] {
    let mut i = buf.len();
    loop {
        i -= 1;
        buf[i] = b'0' + (n % 10) as u8;
        n /= 10;
        if n == 0 {
            break;
        }
    }
    &buf[i..]
}

fn fmt_i64(n: i64, buf: &mut [u8; 24]) -> &[u8] {
    let mut mag = n.unsigned_abs();
    let mut i = buf.len();
    loop {
        i -= 1;
        buf[i] = b'0' + (mag % 10) as u8;
        mag /= 10;
        if mag == 0 {
            break;
        }
    }
    if n < 0 {
        i -= 1;
        buf[i] = b'-';
    }
    &buf[i..]
}

fn expect_i64(cmd: &str, val: ZapKvValue) -> Result<i64, Error> {
    match val {
        ZapKvValue::Int64(n) => Ok(n),
        other => Err(Error::Protocol(format!(
            "kv zap: unexpected {cmd} reply {other:?}"
        ))),
    }
}

fn expect_bool_or_int(cmd: &str, val: ZapKvValue) -> Result<bool, Error> {
    match val {
        ZapKvValue::Int64(n) => Ok(n != 0),
        ZapKvValue::Bool(b) => Ok(b),
        other => Err(Error::Protocol(format!(
            "kv zap: unexpected {cmd} reply {other:?}"
        ))),
    }
}

fn parse_ratelimit_reply(val: ZapKvValue) -> Result<RateLimitResult, Error> {
    let ZapKvValue::Array(items) = val else {
        return Err(Error::Protocol(format!(
            "kv zap: unexpected RATELIMIT reply {val:?}"
        )));
    };
    let [first, second] = items.as_slice() else {
        return Err(Error::Protocol(format!(
            "kv zap: RATELIMIT reply expected 2 elements, got {}",
            items.len()
        )));
    };
    let allowed = match first {
        ZapKvValue::Bool(b) => *b,
        ZapKvValue::Int64(n) => *n != 0,
        ZapKvValue::String(bytes) => match bytes.as_slice() {
            b"true" | b"1" => true,
            b"false" | b"0" => false,
            _ => {
                return Err(Error::Protocol(format!(
                    "kv zap: invalid RATELIMIT allowed flag {:?}",
                    String::from_utf8_lossy(bytes)
                )));
            }
        },
        other => {
            return Err(Error::Protocol(format!(
                "kv zap: invalid RATELIMIT allowed value {other:?}"
            )));
        }
    };
    let wait_us = match second {
        ZapKvValue::Int64(n) => *n,
        ZapKvValue::String(bytes) => {
            let s = std::str::from_utf8(bytes)
                .map_err(|_| Error::Protocol("kv zap: non-utf8 RATELIMIT wait_us".into()))?;
            s.trim()
                .parse::<i64>()
                .map_err(|_| Error::Protocol(format!("kv zap: invalid RATELIMIT wait_us {s:?}")))?
        }
        other => {
            return Err(Error::Protocol(format!(
                "kv zap: invalid RATELIMIT wait_us value {other:?}"
            )));
        }
    };
    Ok(RateLimitResult { allowed, wait_us })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_ratelimit_wire_reply() {
        let allowed = parse_ratelimit_reply(ZapKvValue::Array(vec![
            ZapKvValue::String(b"true".to_vec()),
            ZapKvValue::String(b"0".to_vec()),
        ]))
        .expect("parse allowed");
        assert_eq!(
            allowed,
            RateLimitResult {
                allowed: true,
                wait_us: 0,
            }
        );

        let throttled = parse_ratelimit_reply(ZapKvValue::Array(vec![
            ZapKvValue::String(b"false".to_vec()),
            ZapKvValue::String(b"250000".to_vec()),
        ]))
        .expect("parse throttled");
        assert_eq!(
            throttled,
            RateLimitResult {
                allowed: false,
                wait_us: 250_000,
            }
        );
    }

    #[test]
    fn stack_int_formatters_match_to_string() {
        let mut buf = [0u8; 24];
        for n in [0u64, 1, 9, 10, 42, 1_000_000, u64::MAX] {
            assert_eq!(fmt_u64(n, &mut buf), n.to_string().as_bytes());
        }
        for n in [i64::MIN, -1_000_000, -10, -1, 0, 1, 10, 1_000_000, i64::MAX] {
            assert_eq!(fmt_i64(n, &mut buf), n.to_string().as_bytes());
        }
    }

    #[test]
    fn client_open_rejects_plaintext_schemes() {
        assert!(matches!(
            Client::open("tcp://127.0.0.1:9999"),
            Err(Error::PurePqRequired(_))
        ));
        assert!(matches!(
            Client::open("http://127.0.0.1:9999"),
            Err(Error::PurePqRequired(_))
        ));
        assert!(matches!(
            Client::open("redis://127.0.0.1:6379"),
            Err(Error::PurePqRequired(_))
        ));
    }
}
