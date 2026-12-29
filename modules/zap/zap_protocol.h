/*
 * zap_protocol.h — Pure binary ZAP v1 KV protocol helpers for hanzo/kv.
 *
 * Wire format (little-endian, zero HTTP, zero JSON):
 *
 * Frame Header (16 bytes):
 *   [0..3]   magic       = "ZAP\0"
 *   [4..5]   version     = 1 (uint16)
 *   [6..7]   msg_type    = 302 (ZAP_MSG_KV_BIN)
 *   [8..11]  root_offset = 16 (uint32)
 *   [12..15] total_size  = 8-byte aligned frame length (uint32, <= 16 MiB)
 *
 * Request Root Struct (20 bytes at root_offset):
 *   [0..3]   uint32 db      (database index, default 0)
 *   [4..11]  op slice       (int32 rel_off, uint32 len) -> command name bytes
 *   [12..19] args slice     (int32 rel_off, uint32 len) -> binary argv:
 *                             uint32 argc
 *                             argc * (uint32 arg_len + byte[arg_len])
 *
 * Response Root Struct (20 bytes at root_offset):
 *   [0..3]   uint32 status  (200 OK, 400 error, 500 server error)
 *   [4..11]  body slice     (int32 rel_off, uint32 len) -> binary TLV value:
 *                             0x00 NULL
 *                             0x01 STRING  (uint32 len + byte[len])
 *                             0x02 INT64   (int64 LE)
 *                             0x03 ERROR   (uint32 len + byte[len])
 *                             0x04 ARRAY   (uint32 count + count recursive TLV)
 *                             0x05 BOOL    (uint8 0|1)
 *                             0x06 DOUBLE  (float64 IEEE 754 LE)
 *   [12..19] reserved       (0)
 */
#ifndef ZAP_PROTOCOL_H
#define ZAP_PROTOCOL_H

#include <stdint.h>
#include <string.h>
#include <stdlib.h>
#include <stdbool.h>

#define ZAP_MAGIC           "ZAP\0"
#define ZAP_MAGIC_LEN       4
#define ZAP_VERSION         1
#define ZAP_HEADER_SIZE     16
#define ZAP_ROOT_SIZE       20
#define ZAP_MAX_FRAME       (16u * 1024u * 1024u)
#define ZAP_MAX_ARGS        4096u

#define ZAP_MSG_KV_BIN      302

#define ZAP_REQ_DB          0
#define ZAP_REQ_OP          4
#define ZAP_REQ_ARGS        12

#define ZAP_RESP_STATUS     0
#define ZAP_RESP_BODY       4

#define ZAP_VAL_NULL        0x00
#define ZAP_VAL_STRING      0x01
#define ZAP_VAL_INT64       0x02
#define ZAP_VAL_ERROR       0x03
#define ZAP_VAL_ARRAY       0x04
#define ZAP_VAL_BOOL        0x05
#define ZAP_VAL_DOUBLE      0x06

static inline uint16_t zap_read_u16(const uint8_t *buf) {
    return (uint16_t)buf[0] | ((uint16_t)buf[1] << 8);
}

static inline uint32_t zap_read_u32(const uint8_t *buf) {
    return (uint32_t)buf[0] | ((uint32_t)buf[1] << 8) |
           ((uint32_t)buf[2] << 16) | ((uint32_t)buf[3] << 24);
}

static inline uint32_t zap_read_u32be(const uint8_t *buf) {
    return ((uint32_t)buf[0] << 24) | ((uint32_t)buf[1] << 16) |
           ((uint32_t)buf[2] << 8) | (uint32_t)buf[3];
}

static inline uint64_t zap_read_u64(const uint8_t *buf) {
    return (uint64_t)zap_read_u32(buf) | ((uint64_t)zap_read_u32(buf + 4) << 32);
}

static inline void zap_write_u16(uint8_t *buf, uint16_t val) {
    buf[0] = (uint8_t)(val & 0xFF);
    buf[1] = (uint8_t)((val >> 8) & 0xFF);
}

static inline void zap_write_u32(uint8_t *buf, uint32_t val) {
    buf[0] = (uint8_t)(val & 0xFF);
    buf[1] = (uint8_t)((val >> 8) & 0xFF);
    buf[2] = (uint8_t)((val >> 16) & 0xFF);
    buf[3] = (uint8_t)((val >> 24) & 0xFF);
}

static inline void zap_write_u32be(uint8_t *buf, uint32_t val) {
    buf[0] = (uint8_t)((val >> 24) & 0xFF);
    buf[1] = (uint8_t)((val >> 16) & 0xFF);
    buf[2] = (uint8_t)((val >> 8) & 0xFF);
    buf[3] = (uint8_t)(val & 0xFF);
}

static inline void zap_write_u64(uint8_t *buf, uint64_t val) {
    zap_write_u32(buf, (uint32_t)(val & 0xFFFFFFFFu));
    zap_write_u32(buf + 4, (uint32_t)(val >> 32));
}

typedef struct {
    uint16_t version;
    uint16_t msg_type;
    uint32_t root_offset;
    uint32_t size;
} ZapHeader;

static inline bool zap_parse_header_only(const uint8_t *data, size_t len, ZapHeader *hdr) {
    if (!data || !hdr || len < ZAP_HEADER_SIZE) return false;
    if (memcmp(data, ZAP_MAGIC, ZAP_MAGIC_LEN) != 0) return false;
    hdr->version = zap_read_u16(data + 4);
    if (hdr->version != ZAP_VERSION) return false;
    hdr->msg_type = zap_read_u16(data + 6);
    hdr->root_offset = zap_read_u32(data + 8);
    hdr->size = zap_read_u32(data + 12);
    if (hdr->size < ZAP_HEADER_SIZE + ZAP_ROOT_SIZE || hdr->size > ZAP_MAX_FRAME) return false;
    if (hdr->root_offset < ZAP_HEADER_SIZE || hdr->root_offset > hdr->size - ZAP_ROOT_SIZE) return false;
    return true;
}

static inline bool zap_parse_header(const uint8_t *data, size_t len, ZapHeader *hdr) {
    if (!zap_parse_header_only(data, len, hdr)) return false;
    return hdr->size <= len;
}

static inline const uint8_t *zap_read_bytes(const uint8_t *data, size_t data_len,
                                            uint32_t obj_off, uint32_t field_off,
                                            uint32_t *out_len) {
    *out_len = 0;
    uint64_t pos = (uint64_t)obj_off + (uint64_t)field_off;
    if (pos + 8 > data_len) return NULL;
    int32_t rel = (int32_t)zap_read_u32(data + pos);
    uint32_t slen = zap_read_u32(data + pos + 4);
    if (rel == 0 || slen == 0) return NULL;
    int64_t abs = (int64_t)pos + (int64_t)rel;
    if (abs < 0 || (uint64_t)abs > data_len || (uint64_t)slen > data_len - (uint64_t)abs) {
        return NULL;
    }
    *out_len = slen;
    return data + abs;
}

static inline const char *zap_read_text(const uint8_t *data, size_t data_len,
                                        uint32_t obj_off, uint32_t field_off,
                                        uint32_t *out_len) {
    return (const char *)zap_read_bytes(data, data_len, obj_off, field_off, out_len);
}

static inline uint32_t zap_write_response(uint8_t *buf, size_t cap,
                                          uint32_t status, const uint8_t *body,
                                          uint32_t body_len) {
    uint64_t raw = (uint64_t)ZAP_HEADER_SIZE + (uint64_t)ZAP_ROOT_SIZE + (uint64_t)body_len;
    uint64_t total64 = (raw + 7u) & ~7ull;
    if (total64 > ZAP_MAX_FRAME || total64 > cap) return 0;
    uint32_t total = (uint32_t)total64;

    memcpy(buf, ZAP_MAGIC, ZAP_MAGIC_LEN);
    zap_write_u16(buf + 4, ZAP_VERSION);
    zap_write_u16(buf + 6, ZAP_MSG_KV_BIN);
    zap_write_u32(buf + 8, ZAP_HEADER_SIZE);
    zap_write_u32(buf + 12, total);

    uint32_t root = ZAP_HEADER_SIZE;
    zap_write_u32(buf + root + ZAP_RESP_STATUS, status);
    memset(buf + root + 4, 0, 16);
    if (body && body_len > 0) {
        int32_t rel = (int32_t)(ZAP_ROOT_SIZE - ZAP_RESP_BODY);
        zap_write_u32(buf + root + ZAP_RESP_BODY, (uint32_t)rel);
        zap_write_u32(buf + root + ZAP_RESP_BODY + 4, body_len);
        uint8_t *dest = buf + root + ZAP_ROOT_SIZE;
        if (dest != body) memcpy(dest, body, body_len);
    }
    uint32_t data_end = root + ZAP_ROOT_SIZE + body_len;
    if (total > data_end) memset(buf + data_end, 0, total - data_end);
    return total;
}

static inline uint8_t *zap_build_response(uint32_t status, const uint8_t *body,
                                          uint32_t body_len, uint32_t *out_size) {
    *out_size = 0;
    uint64_t raw = (uint64_t)ZAP_HEADER_SIZE + (uint64_t)ZAP_ROOT_SIZE + (uint64_t)body_len;
    uint64_t total64 = (raw + 7u) & ~7ull;
    if (total64 > ZAP_MAX_FRAME) return NULL;
    uint32_t total = (uint32_t)total64;
    uint8_t *buf = (uint8_t *)malloc(total);
    if (!buf) return NULL;
    *out_size = zap_write_response(buf, total, status, body, body_len);
    return buf;
}

#endif /* ZAP_PROTOCOL_H */
