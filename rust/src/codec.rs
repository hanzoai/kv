// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Licensed under the Apache License, Version 2.0.

//! Pure binary ZAP v1 KV wire codec (`ZAP_MSG_KV_BIN = 302`).
//!
//! Byte-for-byte compatible with `zap_transport.go` in this repository and
//! `hanzoai/node/daemon/src/ha/{kv_zap.rs,embedded_kv.rs}` on `:9999`
//! and local `0600` UDS `/run/hanzo/zapdb.sock`.

use crate::Error;
use std::io::{Read, Write};

/// Four-byte ZAP v1 binary magic prefix (`"ZAP\0"`).
pub const ZAP_KV_MAGIC: [u8; 4] = *b"ZAP\0";

/// ZAP v1 binary wire version.
pub const ZAP_KV_VERSION: u16 = 1;

/// Fixed ZAP v1 frame header size in bytes (`16`).
pub const ZAP_KV_HEADER_SIZE: usize = 16;

/// Fixed ZAP v1 KV root object size in bytes (`20`).
pub const ZAP_KV_ROOT_SIZE: usize = 20;

/// ZAP message type for binary KV request/reply frames (`ZAP_MSG_KV_BIN = 302`).
pub const ZAP_MSG_KV_BIN: u16 = 302;

/// Maximum bounded binary ZAP KV frame size (`16 MiB`).
pub const ZAP_KV_MAX_FRAME: usize = 16 * 1024 * 1024;

/// Maximum argument count in a single binary argv payload.
pub const ZAP_KV_MAX_ARGS: usize = 4096;

/// Maximum command opcode byte length.
pub const ZAP_KV_MAX_CMD_LEN: usize = 64;

/// Default Pure-PQ ZAP KV port (`<host>.zt:9999`).
pub const ZAP_KV_DEFAULT_PORT: u16 = 9999;

const ZAP_REQ_DB: usize = 0;
const ZAP_REQ_OP: usize = 4;
const ZAP_REQ_ARGS: usize = 12;

const ZAP_RESP_STATUS: usize = 0;
const ZAP_RESP_BODY: usize = 4;

const MAX_TLV_DEPTH: usize = 32;

/// Binary TLV tag for null (`nil`).
pub const ZAP_VAL_NULL: u8 = 0x00;

/// Binary TLV tag for raw byte string.
pub const ZAP_VAL_STRING: u8 = 0x01;

/// Binary TLV tag for signed 64-bit little-endian integer.
pub const ZAP_VAL_INT64: u8 = 0x02;

/// Binary TLV tag for UTF-8 error message.
pub const ZAP_VAL_ERROR: u8 = 0x03;

/// Binary TLV tag for recursive TLV array.
pub const ZAP_VAL_ARRAY: u8 = 0x04;

/// Binary TLV tag for boolean (`0` or `1`).
pub const ZAP_VAL_BOOL: u8 = 0x05;

/// Binary TLV tag for IEEE-754 little-endian `f64`.
pub const ZAP_VAL_DOUBLE: u8 = 0x06;

/// Binary TLV reply value carried inside `ZAP_MSG_KV_BIN` (`302`) responses.
#[derive(Debug, Clone, PartialEq)]
pub enum ZapKvValue {
    Null,
    String(Vec<u8>),
    Int64(i64),
    Error(String),
    Array(Vec<ZapKvValue>),
    Bool(bool),
    Double(f64),
}

impl ZapKvValue {
    /// Encodes this value into little-endian binary TLV bytes.
    pub fn encode_tlv(&self) -> Result<Vec<u8>, Error> {
        let len = self.encoded_tlv_len(0)?;
        let mut out = Vec::with_capacity(len);
        self.append_tlv(&mut out, 0)?;
        Ok(out)
    }

    fn encoded_tlv_len(&self, depth: usize) -> Result<usize, Error> {
        if depth > MAX_TLV_DEPTH {
            return Err(Error::Protocol("kv zap: TLV nesting depth exceeded".into()));
        }
        match self {
            Self::Null => Ok(1),
            Self::String(bytes) => {
                let _ = u32::try_from(bytes.len())
                    .map_err(|_| Error::Protocol("kv zap: TLV string too large".into()))?;
                bytes
                    .len()
                    .checked_add(5)
                    .ok_or_else(|| Error::Protocol("kv zap: TLV string too large".into()))
            }
            Self::Int64(_) | Self::Double(_) => Ok(9),
            Self::Error(msg) => {
                let _ = u32::try_from(msg.len())
                    .map_err(|_| Error::Protocol("kv zap: TLV error too large".into()))?;
                msg.len()
                    .checked_add(5)
                    .ok_or_else(|| Error::Protocol("kv zap: TLV error too large".into()))
            }
            Self::Array(items) => {
                let _ = u32::try_from(items.len())
                    .map_err(|_| Error::Protocol("kv zap: TLV array too large".into()))?;
                let mut total = 5usize;
                for item in items {
                    let elem_len = item.encoded_tlv_len(depth + 1)?;
                    total = total
                        .checked_add(elem_len)
                        .ok_or_else(|| Error::Protocol("kv zap: TLV array too large".into()))?;
                }
                Ok(total)
            }
            Self::Bool(_) => Ok(2),
        }
    }

    fn append_tlv(&self, out: &mut Vec<u8>, depth: usize) -> Result<(), Error> {
        if depth > MAX_TLV_DEPTH {
            return Err(Error::Protocol("kv zap: TLV nesting depth exceeded".into()));
        }
        match self {
            Self::Null => out.push(ZAP_VAL_NULL),
            Self::String(bytes) => {
                let len = u32::try_from(bytes.len())
                    .map_err(|_| Error::Protocol("kv zap: TLV string too large".into()))?;
                out.push(ZAP_VAL_STRING);
                out.extend_from_slice(&len.to_le_bytes());
                out.extend_from_slice(bytes);
            }
            Self::Int64(v) => {
                out.push(ZAP_VAL_INT64);
                out.extend_from_slice(&v.to_le_bytes());
            }
            Self::Error(msg) => {
                let bytes = msg.as_bytes();
                let len = u32::try_from(bytes.len())
                    .map_err(|_| Error::Protocol("kv zap: TLV error too large".into()))?;
                out.push(ZAP_VAL_ERROR);
                out.extend_from_slice(&len.to_le_bytes());
                out.extend_from_slice(bytes);
            }
            Self::Array(items) => {
                let count = u32::try_from(items.len())
                    .map_err(|_| Error::Protocol("kv zap: TLV array too large".into()))?;
                out.push(ZAP_VAL_ARRAY);
                out.extend_from_slice(&count.to_le_bytes());
                for item in items {
                    item.append_tlv(out, depth + 1)?;
                }
            }
            Self::Bool(b) => {
                out.push(ZAP_VAL_BOOL);
                out.push(u8::from(*b));
            }
            Self::Double(d) => {
                out.push(ZAP_VAL_DOUBLE);
                out.extend_from_slice(&d.to_le_bytes());
            }
        }
        Ok(())
    }

    /// Decodes a binary TLV payload emitted by `hanzod`.
    pub fn decode_tlv(bytes: &[u8]) -> Result<Self, Error> {
        if bytes.is_empty() {
            return Ok(Self::Null);
        }
        let (val, rest) = Self::decode_depth(bytes, 0)?;
        if !rest.is_empty() {
            return Err(Error::Protocol(format!(
                "kv zap: trailing {} bytes in TLV reply",
                rest.len()
            )));
        }
        Ok(val)
    }

    fn decode_depth(bytes: &[u8], depth: usize) -> Result<(Self, &[u8]), Error> {
        if depth > MAX_TLV_DEPTH {
            return Err(Error::Protocol("kv zap: TLV nesting depth exceeded".into()));
        }
        let (&tag, rest) = bytes
            .split_first()
            .ok_or_else(|| Error::Protocol("kv zap: truncated TLV tag".into()))?;
        match tag {
            ZAP_VAL_NULL => Ok((Self::Null, rest)),
            ZAP_VAL_STRING | ZAP_VAL_ERROR => {
                let len = read_u32_le(rest, 0, "truncated TLV string length")? as usize;
                let rest = rest
                    .get(4..)
                    .ok_or_else(|| Error::Protocol("kv zap: truncated TLV string length".into()))?;
                if len > rest.len() {
                    return Err(Error::Protocol(format!(
                        "kv zap: truncated TLV string payload ({len} > {})",
                        rest.len()
                    )));
                }
                let (payload, tail) = rest.split_at(len);
                if tag == ZAP_VAL_STRING {
                    Ok((Self::String(payload.to_vec()), tail))
                } else {
                    Ok((
                        Self::Error(String::from_utf8_lossy(payload).into_owned()),
                        tail,
                    ))
                }
            }
            ZAP_VAL_INT64 => {
                let v = read_i64_le(rest, 0, "truncated TLV int64")?;
                let tail = rest
                    .get(8..)
                    .ok_or_else(|| Error::Protocol("kv zap: truncated TLV int64".into()))?;
                Ok((Self::Int64(v), tail))
            }
            ZAP_VAL_BOOL => {
                let (&b, tail) = rest
                    .split_first()
                    .ok_or_else(|| Error::Protocol("kv zap: truncated TLV bool".into()))?;
                Ok((Self::Bool(b != 0), tail))
            }
            ZAP_VAL_DOUBLE => {
                let d = read_f64_le(rest, 0, "truncated TLV double")?;
                let tail = rest
                    .get(8..)
                    .ok_or_else(|| Error::Protocol("kv zap: truncated TLV double".into()))?;
                Ok((Self::Double(d), tail))
            }
            ZAP_VAL_ARRAY => {
                let count = read_u32_le(rest, 0, "truncated TLV array length")? as usize;
                let mut cur = rest
                    .get(4..)
                    .ok_or_else(|| Error::Protocol("kv zap: truncated TLV array length".into()))?;
                if count > cur.len() {
                    return Err(Error::Protocol(format!(
                        "kv zap: invalid TLV array count {count}"
                    )));
                }
                let mut items = Vec::with_capacity(count);
                for _ in 0..count {
                    let (item, next) = Self::decode_depth(cur, depth + 1)?;
                    items.push(item);
                    cur = next;
                }
                Ok((Self::Array(items), cur))
            }
            other => Err(Error::Protocol(format!(
                "kv zap: unknown TLV tag 0x{other:02x}"
            ))),
        }
    }
}

/// Encodes binary argv payload: `u32 argc LE + argc * (u32 len LE + raw bytes)`.
pub fn encode_binary_argv(args: &[&[u8]]) -> Result<Vec<u8>, Error> {
    if args.is_empty() {
        return Ok(Vec::new());
    }
    if args.len() > ZAP_KV_MAX_ARGS {
        return Err(Error::Protocol(format!(
            "kv zap: too many args ({} > {ZAP_KV_MAX_ARGS})",
            args.len()
        )));
    }
    let mut size: usize = 4;
    for a in args {
        if a.len() > ZAP_KV_MAX_FRAME {
            return Err(Error::Protocol("kv zap: arg too large".into()));
        }
        size = size
            .checked_add(4)
            .and_then(|s| s.checked_add(a.len()))
            .ok_or_else(|| Error::Protocol("kv zap: args overflow".into()))?;
        if size > ZAP_KV_MAX_FRAME {
            return Err(Error::Protocol("kv zap: args exceed max frame size".into()));
        }
    }
    let mut out = Vec::with_capacity(size);
    let argc = u32::try_from(args.len())
        .map_err(|_| Error::Protocol("kv zap: arg count overflow".into()))?;
    out.extend_from_slice(&argc.to_le_bytes());
    for a in args {
        let len =
            u32::try_from(a.len()).map_err(|_| Error::Protocol("kv zap: arg too large".into()))?;
        out.extend_from_slice(&len.to_le_bytes());
        out.extend_from_slice(a);
    }
    Ok(out)
}

/// Decodes a binary argv payload into owned byte vectors.
pub fn decode_binary_argv(buf: &[u8]) -> Result<Vec<Vec<u8>>, Error> {
    if buf.is_empty() {
        return Ok(Vec::new());
    }
    if buf.len() < 4 {
        return Err(Error::Protocol("kv zap: truncated binary argv".into()));
    }
    let argc = read_u32_le(buf, 0, "truncated binary argv")? as usize;
    if argc > ZAP_KV_MAX_ARGS {
        return Err(Error::Protocol(format!(
            "kv zap: too many args ({argc} > {ZAP_KV_MAX_ARGS})"
        )));
    }
    let mut off = 4usize;
    let mut out = Vec::with_capacity(argc);
    for _ in 0..argc {
        let alen = read_u32_le(buf, off, "truncated arg length")? as usize;
        off += 4;
        let end = off
            .checked_add(alen)
            .ok_or_else(|| Error::Protocol("kv zap: arg length overflow".into()))?;
        let slice = buf
            .get(off..end)
            .ok_or_else(|| Error::Protocol("kv zap: truncated arg bytes".into()))?;
        out.push(slice.to_vec());
        off = end;
    }
    if off != buf.len() {
        return Err(Error::Protocol(format!(
            "kv zap: trailing {} bytes in binary argv",
            buf.len() - off
        )));
    }
    Ok(out)
}

/// Encodes a pure binary ZAP v1 KV request frame (`ZAP_MSG_KV_BIN = 302`)
/// directly into `buf` without intermediate argv allocations.
pub fn encode_kv_request_into(
    buf: &mut Vec<u8>,
    db: u32,
    op: &str,
    args: &[&[u8]],
) -> Result<(), Error> {
    let op_bytes = op.as_bytes();
    if op_bytes.is_empty() || op_bytes.len() > ZAP_KV_MAX_CMD_LEN {
        return Err(Error::Protocol(format!(
            "kv zap: invalid command opcode length {}",
            op_bytes.len()
        )));
    }
    if op_bytes
        .iter()
        .any(|&ch| !(0x21..=0x7E).contains(&ch) || ch == b'/' || ch == b'{')
    {
        return Err(Error::Protocol(
            "kv zap: invalid command opcode characters".into(),
        ));
    }

    let args_blob_len = if args.is_empty() {
        0usize
    } else {
        if args.len() > ZAP_KV_MAX_ARGS {
            return Err(Error::Protocol(format!(
                "kv zap: too many args ({} > {ZAP_KV_MAX_ARGS})",
                args.len()
            )));
        }
        let mut size: usize = 4;
        for a in args {
            if a.len() > ZAP_KV_MAX_FRAME {
                return Err(Error::Protocol("kv zap: arg too large".into()));
            }
            size = size
                .checked_add(4)
                .and_then(|s| s.checked_add(a.len()))
                .ok_or_else(|| Error::Protocol("kv zap: args overflow".into()))?;
            if size > ZAP_KV_MAX_FRAME {
                return Err(Error::Protocol("kv zap: args exceed max frame size".into()));
            }
        }
        size
    };

    let root_off = ZAP_KV_HEADER_SIZE;
    let op_off = root_off + ZAP_KV_ROOT_SIZE;
    let args_off = op_off + op_bytes.len();
    let raw = args_off
        .checked_add(args_blob_len)
        .ok_or_else(|| Error::Protocol("kv zap: frame size overflow".into()))?;
    let total = (raw + 7) & !7;
    if total > ZAP_KV_MAX_FRAME {
        return Err(Error::Protocol(format!(
            "kv zap: request frame too large ({total} > {ZAP_KV_MAX_FRAME})"
        )));
    }

    let op_pos = root_off + ZAP_REQ_OP;
    let op_rel = i32::try_from(op_off - op_pos)
        .map_err(|_| Error::Protocol("kv zap: op offset overflow".into()))?;
    let args_rel = if args_blob_len > 0 {
        let args_pos = root_off + ZAP_REQ_ARGS;
        i32::try_from(args_off - args_pos)
            .map_err(|_| Error::Protocol("kv zap: args offset overflow".into()))?
    } else {
        0
    };
    let argc = if args_blob_len > 0 {
        u32::try_from(args.len())
            .map_err(|_| Error::Protocol("kv zap: arg count overflow".into()))?
    } else {
        0
    };

    buf.clear();
    buf.reserve(total);
    buf.extend_from_slice(&ZAP_KV_MAGIC);
    buf.extend_from_slice(&ZAP_KV_VERSION.to_le_bytes());
    buf.extend_from_slice(&ZAP_MSG_KV_BIN.to_le_bytes());
    buf.extend_from_slice(&(root_off as u32).to_le_bytes());
    buf.extend_from_slice(&(total as u32).to_le_bytes());

    buf.extend_from_slice(&db.to_le_bytes());
    buf.extend_from_slice(&op_rel.to_le_bytes());
    buf.extend_from_slice(&(op_bytes.len() as u32).to_le_bytes());
    if args_blob_len > 0 {
        buf.extend_from_slice(&args_rel.to_le_bytes());
        buf.extend_from_slice(&(args_blob_len as u32).to_le_bytes());
    } else {
        buf.extend_from_slice(&[0u8; 8]);
    }

    buf.extend_from_slice(op_bytes);
    if args_blob_len > 0 {
        buf.extend_from_slice(&argc.to_le_bytes());
        for a in args {
            let len = u32::try_from(a.len())
                .map_err(|_| Error::Protocol("kv zap: arg too large".into()))?;
            buf.extend_from_slice(&len.to_le_bytes());
            buf.extend_from_slice(a);
        }
    }
    let pad = total - raw;
    if pad > 0 {
        buf.extend_from_slice(&[0u8; 7][..pad]);
    }

    Ok(())
}

/// Encodes a pure binary ZAP v1 KV request frame (`ZAP_MSG_KV_BIN = 302`).
pub fn encode_kv_request(db: u32, op: &str, args: &[&[u8]]) -> Result<Vec<u8>, Error> {
    let mut buf = Vec::new();
    encode_kv_request_into(&mut buf, db, op, args)?;
    Ok(buf)
}

/// Decodes a pure binary ZAP v1 KV request frame (`ZAP_MSG_KV_BIN = 302`).
pub fn decode_kv_request(frame: &[u8]) -> Result<(u32, String, Vec<Vec<u8>>), Error> {
    let (msg_type, root_off, total) = parse_frame_header(frame)?;
    if total > frame.len() {
        return Err(Error::Protocol(format!(
            "kv zap: truncated frame ({} < {total})",
            frame.len()
        )));
    }
    if msg_type != ZAP_MSG_KV_BIN {
        return Err(Error::Protocol(format!(
            "kv zap: unsupported request msg_type {msg_type} (want {ZAP_MSG_KV_BIN})"
        )));
    }
    let db = read_u32_le(frame, root_off + ZAP_REQ_DB, "truncated request db")?;
    let op_bytes = read_slice(frame, total, root_off, ZAP_REQ_OP)?
        .ok_or_else(|| Error::Protocol("kv zap: missing command opcode".into()))?;
    let op = std::str::from_utf8(op_bytes)
        .map_err(|_| Error::Protocol("kv zap: non-utf8 command opcode".into()))?
        .to_owned();
    let args = match read_slice(frame, total, root_off, ZAP_REQ_ARGS)? {
        Some(blob) => decode_binary_argv(blob)?,
        None => Vec::new(),
    };
    Ok((db, op, args))
}

/// Encodes a pure binary ZAP v1 KV response frame (`ZAP_MSG_KV_BIN = 302`)
/// directly into `buf` without an intermediate TLV buffer allocation.
pub fn encode_kv_response_into(
    buf: &mut Vec<u8>,
    status: u32,
    value: &ZapKvValue,
) -> Result<(), Error> {
    let root_off = ZAP_KV_HEADER_SIZE;
    let body_off = root_off + ZAP_KV_ROOT_SIZE;
    let body_len = value.encoded_tlv_len(0)?;
    let raw = body_off
        .checked_add(body_len)
        .ok_or_else(|| Error::Protocol("kv zap: response frame size overflow".into()))?;
    let total = (raw + 7) & !7;
    if total > ZAP_KV_MAX_FRAME {
        return Err(Error::Protocol(format!(
            "kv zap: response frame too large ({total} > {ZAP_KV_MAX_FRAME})"
        )));
    }

    buf.clear();
    buf.reserve(total);
    buf.extend_from_slice(&ZAP_KV_MAGIC);
    buf.extend_from_slice(&ZAP_KV_VERSION.to_le_bytes());
    buf.extend_from_slice(&ZAP_MSG_KV_BIN.to_le_bytes());
    buf.extend_from_slice(&(root_off as u32).to_le_bytes());
    buf.extend_from_slice(&(total as u32).to_le_bytes());

    buf.extend_from_slice(&status.to_le_bytes());
    if body_len > 0 {
        let rel = (ZAP_KV_ROOT_SIZE - ZAP_RESP_BODY) as i32;
        buf.extend_from_slice(&rel.to_le_bytes());
        buf.extend_from_slice(&(body_len as u32).to_le_bytes());
    } else {
        buf.extend_from_slice(&[0u8; 8]);
    }
    buf.extend_from_slice(&[0u8; ZAP_KV_ROOT_SIZE - ZAP_RESP_BODY - 8]);

    value.append_tlv(buf, 0)?;
    let pad = total - raw;
    if pad > 0 {
        buf.extend_from_slice(&[0u8; 7][..pad]);
    }
    Ok(())
}

/// Encodes a pure binary ZAP v1 KV response frame (`ZAP_MSG_KV_BIN = 302`).
pub fn encode_kv_response(status: u32, value: &ZapKvValue) -> Result<Vec<u8>, Error> {
    let mut buf = Vec::new();
    encode_kv_response_into(&mut buf, status, value)?;
    Ok(buf)
}

/// Decodes a pure binary ZAP v1 KV response frame (`ZAP_MSG_KV_BIN = 302`).
pub fn decode_kv_response(frame: &[u8]) -> Result<(u32, ZapKvValue), Error> {
    let (msg_type, root_off, total) = parse_frame_header(frame)?;
    if total > frame.len() {
        return Err(Error::Protocol(format!(
            "kv zap: truncated frame ({} < {total})",
            frame.len()
        )));
    }
    if msg_type != ZAP_MSG_KV_BIN {
        return Err(Error::Protocol(format!(
            "kv zap: unsupported response msg_type {msg_type} (want {ZAP_MSG_KV_BIN})"
        )));
    }
    let status = read_u32_le(
        frame,
        root_off + ZAP_RESP_STATUS,
        "truncated response status",
    )?;
    let value = match read_slice(frame, total, root_off, ZAP_RESP_BODY)? {
        Some(body) => ZapKvValue::decode_tlv(body)?,
        None => ZapKvValue::Null,
    };
    Ok((status, value))
}

/// Reads a single bounded binary ZAP v1 KV frame (`ZAP_MSG_KV_BIN = 302`) into `buf`.
pub fn read_kv_frame_into<R: Read>(r: &mut R, buf: &mut Vec<u8>) -> Result<(), Error> {
    let mut hdr = [0u8; ZAP_KV_HEADER_SIZE];
    r.read_exact(&mut hdr)?;
    let (msg_type, _, total) = parse_frame_header(&hdr)?;
    if msg_type != ZAP_MSG_KV_BIN {
        return Err(Error::Protocol(format!(
            "kv zap: unsupported msg_type {msg_type} (want {ZAP_MSG_KV_BIN})"
        )));
    }
    buf.resize(total, 0);
    buf[..ZAP_KV_HEADER_SIZE].copy_from_slice(&hdr);
    if total > ZAP_KV_HEADER_SIZE {
        r.read_exact(&mut buf[ZAP_KV_HEADER_SIZE..])?;
    }
    Ok(())
}

/// Reads a single bounded binary ZAP v1 KV frame (`ZAP_MSG_KV_BIN = 302`) from `r`.
pub fn read_kv_frame<R: Read>(r: &mut R) -> Result<Vec<u8>, Error> {
    let mut frame = Vec::new();
    read_kv_frame_into(r, &mut frame)?;
    Ok(frame)
}

/// Writes one self-framed ZAP v1 KV frame to `w` and flushes.
pub fn write_kv_frame<W: Write>(w: &mut W, frame: &[u8]) -> Result<(), Error> {
    if frame.len() < ZAP_KV_HEADER_SIZE + ZAP_KV_ROOT_SIZE || frame.len() > ZAP_KV_MAX_FRAME {
        return Err(Error::Protocol(format!(
            "kv zap: invalid outbound frame length {}",
            frame.len()
        )));
    }
    w.write_all(frame)?;
    w.flush()?;
    Ok(())
}

fn parse_frame_header(hdr: &[u8]) -> Result<(u16, usize, usize), Error> {
    if hdr.len() < ZAP_KV_HEADER_SIZE {
        return Err(Error::Protocol("kv zap: truncated header".into()));
    }
    if hdr.get(0..4) != Some(ZAP_KV_MAGIC.as_slice()) {
        return Err(Error::Protocol("kv zap: invalid magic".into()));
    }
    let version = read_u16_le(hdr, 4, "truncated version")?;
    if version != ZAP_KV_VERSION {
        return Err(Error::Protocol(format!(
            "kv zap: unsupported version {version}"
        )));
    }
    let msg_type = read_u16_le(hdr, 6, "truncated msg_type")?;
    let root_off = read_u32_le(hdr, 8, "truncated root_off")? as usize;
    let total = read_u32_le(hdr, 12, "truncated total")? as usize;
    if !(ZAP_KV_HEADER_SIZE + ZAP_KV_ROOT_SIZE..=ZAP_KV_MAX_FRAME).contains(&total) {
        return Err(Error::Protocol(format!(
            "kv zap: invalid frame size {total}"
        )));
    }
    if root_off < ZAP_KV_HEADER_SIZE || root_off > total - ZAP_KV_ROOT_SIZE {
        return Err(Error::Protocol(format!(
            "kv zap: malformed root offset (root={root_off}, size={total})"
        )));
    }
    Ok((msg_type, root_off, total))
}

fn read_slice<'a>(
    frame: &'a [u8],
    total: usize,
    obj_off: usize,
    field_off: usize,
) -> Result<Option<&'a [u8]>, Error> {
    let pos = obj_off
        .checked_add(field_off)
        .ok_or_else(|| Error::Protocol("kv zap: slice header offset overflow".into()))?;
    if pos + 8 > total {
        return Err(Error::Protocol("kv zap: slice header out of bounds".into()));
    }
    let rel = read_i32_le(frame, pos, "truncated slice rel")?;
    let len = read_u32_le(frame, pos + 4, "truncated slice len")? as usize;
    if rel == 0 || len == 0 {
        return Ok(None);
    }
    let abs = (pos as i64) + (rel as i64);
    if abs < 0 || (abs as usize) > total || len > total - (abs as usize) {
        return Err(Error::Protocol(format!(
            "kv zap: slice out of bounds (abs={abs}, len={len}, total={total})"
        )));
    }
    let abs = abs as usize;
    frame
        .get(abs..abs + len)
        .map(Some)
        .ok_or_else(|| Error::Protocol("kv zap: slice out of bounds".into()))
}

fn read_u16_le(buf: &[u8], off: usize, msg: &str) -> Result<u16, Error> {
    let bytes: [u8; 2] = buf
        .get(off..off + 2)
        .and_then(|s| s.try_into().ok())
        .ok_or_else(|| Error::Protocol(format!("kv zap: {msg}")))?;
    Ok(u16::from_le_bytes(bytes))
}

fn read_u32_le(buf: &[u8], off: usize, msg: &str) -> Result<u32, Error> {
    let bytes: [u8; 4] = buf
        .get(off..off + 4)
        .and_then(|s| s.try_into().ok())
        .ok_or_else(|| Error::Protocol(format!("kv zap: {msg}")))?;
    Ok(u32::from_le_bytes(bytes))
}

fn read_i32_le(buf: &[u8], off: usize, msg: &str) -> Result<i32, Error> {
    let bytes: [u8; 4] = buf
        .get(off..off + 4)
        .and_then(|s| s.try_into().ok())
        .ok_or_else(|| Error::Protocol(format!("kv zap: {msg}")))?;
    Ok(i32::from_le_bytes(bytes))
}

fn read_i64_le(buf: &[u8], off: usize, msg: &str) -> Result<i64, Error> {
    let bytes: [u8; 8] = buf
        .get(off..off + 8)
        .and_then(|s| s.try_into().ok())
        .ok_or_else(|| Error::Protocol(format!("kv zap: {msg}")))?;
    Ok(i64::from_le_bytes(bytes))
}

fn read_f64_le(buf: &[u8], off: usize, msg: &str) -> Result<f64, Error> {
    let bytes: [u8; 8] = buf
        .get(off..off + 8)
        .and_then(|s| s.try_into().ok())
        .ok_or_else(|| Error::Protocol(format!("kv zap: {msg}")))?;
    Ok(f64::from_le_bytes(bytes))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    #[test]
    fn request_roundtrip_matches_zap_302_layout() {
        let frame = encode_kv_request(
            3,
            "SET",
            &[
                b"session:abc".as_slice(),
                b"\x00\xffbinary".as_slice(),
                b"EX".as_slice(),
                b"60".as_slice(),
            ],
        )
        .expect("encode request");

        assert_eq!(&frame[0..4], b"ZAP\0");
        assert_eq!(u16::from_le_bytes([frame[4], frame[5]]), ZAP_KV_VERSION);
        assert_eq!(u16::from_le_bytes([frame[6], frame[7]]), ZAP_MSG_KV_BIN);
        assert_eq!(
            u32::from_le_bytes([frame[8], frame[9], frame[10], frame[11]]) as usize,
            ZAP_KV_HEADER_SIZE
        );
        assert_eq!(frame.len() % 8, 0);

        let (db, op, args) = decode_kv_request(&frame).expect("decode request");
        assert_eq!(db, 3);
        assert_eq!(op, "SET");
        assert_eq!(
            args,
            vec![
                b"session:abc".to_vec(),
                b"\x00\xffbinary".to_vec(),
                b"EX".to_vec(),
                b"60".to_vec(),
            ]
        );
    }

    #[test]
    fn request_without_args_roundtrip() {
        let frame = encode_kv_request(0, "PING", &[]).expect("encode ping");
        let (db, op, args) = decode_kv_request(&frame).expect("decode ping");
        assert_eq!(db, 0);
        assert_eq!(op, "PING");
        assert!(args.is_empty());
    }

    #[test]
    fn response_tlv_all_variants_roundtrip() {
        let val = ZapKvValue::Array(vec![
            ZapKvValue::Null,
            ZapKvValue::String(b"hello\x00world".to_vec()),
            ZapKvValue::Int64(-42_000_000_000),
            ZapKvValue::Error("ERR sample".into()),
            ZapKvValue::Bool(true),
            ZapKvValue::Bool(false),
            ZapKvValue::Double(std::f64::consts::PI),
            ZapKvValue::Array(vec![ZapKvValue::String(b"nested".to_vec())]),
        ]);

        let frame = encode_kv_response(200, &val).expect("encode response");
        assert_eq!(frame.len() % 8, 0);

        let mut wire = Vec::new();
        write_kv_frame(&mut wire, &frame).expect("write frame");

        let mut cursor = Cursor::new(wire);
        let read_back = read_kv_frame(&mut cursor).expect("read frame");
        let (status, decoded) = decode_kv_response(&read_back).expect("decode response");
        assert_eq!(status, 200);
        assert_eq!(decoded, val);
    }

    #[test]
    fn rejects_invalid_opcode_and_corrupted_header() {
        assert!(encode_kv_request(0, "", &[]).is_err());
        assert!(encode_kv_request(0, "BAD/OP", &[]).is_err());
        assert!(encode_kv_request(0, "BAD{OP", &[]).is_err());
        assert!(encode_kv_request(0, "BAD OP", &[]).is_err());

        let mut bad = encode_kv_request(0, "PING", &[]).expect("encode ping");
        bad[0] = b'X';
        assert!(decode_kv_request(&bad).is_err());

        let mut wrong_type = encode_kv_request(0, "PING", &[]).expect("encode ping");
        wrong_type[6..8].copy_from_slice(&304u16.to_le_bytes());
        assert!(decode_kv_request(&wrong_type).is_err());
    }

    #[test]
    fn buffer_reuse_into_helpers_preserve_exact_wire_bytes() {
        let mut req_buf = vec![0xAA; 128];
        encode_kv_request_into(&mut req_buf, 1, "SET", &[b"k1", b"longer-value-payload"])
            .expect("encode large into");
        assert_eq!(
            req_buf,
            encode_kv_request(1, "SET", &[b"k1", b"longer-value-payload"]).expect("encode large")
        );
        encode_kv_request_into(&mut req_buf, 0, "PING", &[]).expect("encode small into");
        assert_eq!(
            req_buf,
            encode_kv_request(0, "PING", &[]).expect("encode small")
        );

        let mut resp_buf = vec![0xBB; 128];
        let v1 = ZapKvValue::String(b"hello-world-payload".to_vec());
        encode_kv_response_into(&mut resp_buf, 200, &v1).expect("encode resp1 into");
        assert_eq!(
            resp_buf,
            encode_kv_response(200, &v1).expect("encode resp1")
        );

        let v2 = ZapKvValue::Int64(7);
        encode_kv_response_into(&mut resp_buf, 200, &v2).expect("encode resp2 into");
        assert_eq!(
            resp_buf,
            encode_kv_response(200, &v2).expect("encode resp2")
        );

        let mut cursor = Cursor::new(resp_buf.clone());
        let mut read_buf = vec![0xCC; 256];
        read_kv_frame_into(&mut cursor, &mut read_buf).expect("read into");
        assert_eq!(read_buf, resp_buf);
    }
}
