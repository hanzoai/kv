/*
 * zap_module.c — ZAP binary protocol module for hanzo/kv.
 *
 * Adds native ZAP support to hanzo/kv. Listens on port 9653 for ZAP
 * binary connections and translates to KV commands.
 *
 * Load with: MODULE LOAD /path/to/zap.so [PORT 9653 | --port 9653 | --port=9653] [BIND 127.0.0.1 | --bind 127.0.0.1 | --bind=127.0.0.1]
 * Or configure via KV_ZAP_PORT (default: 9653) and KV_ZAP_BIND (default: 0.0.0.0).
 */
#define _POSIX_C_SOURCE 200809L

#include "valkeymodule.h"
#include "zap_protocol.h"

#include <pthread.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <arpa/inet.h>
#include <unistd.h>
#include <errno.h>
#include <string.h>
#include <strings.h>
#include <stdlib.h>
#include <stdio.h>

#define ZAP_BUF_SIZE          65536
#define ZAP_RX_BUF_SIZE       (ZAP_BUF_SIZE + 4096)
#define ZAP_RESP_BUF_SIZE     (4 + ZAP_HEADER_SIZE + 20 + ZAP_BUF_SIZE + 8)
#define ZAP_THREAD_STACK_SIZE (512 * 1024)
#define ZAP_IO_TIMEOUT_SEC    30

#ifdef MSG_NOSIGNAL
#define ZAP_SEND_FLAGS MSG_NOSIGNAL
#else
#define ZAP_SEND_FLAGS 0
#endif

typedef struct {
    uint8_t rx_buf[ZAP_RX_BUF_SIZE];
    size_t  rx_pos;
    size_t  rx_end;
    char    unesc_buf[ZAP_BUF_SIZE];
    char    result_buf[ZAP_BUF_SIZE];
    uint8_t resp_buf[ZAP_RESP_BUF_SIZE];
} ZapScratch;

static int zap_port = 9653;
static char zap_bind[64] = "127.0.0.1";
static volatile int zap_running = 0;
static int zap_thread_started = 0;
static pthread_t zap_thread;
static int zap_server_fd = -1;

static int parse_port(const char *s, int *out_port) {
    if (!s || *s == '\0') return 0;
    char *end = NULL;
    errno = 0;
    long val = strtol(s, &end, 10);
    if (errno != 0 || end == s || *end != '\0' || val < 1 || val > 65535)
        return 0;
    *out_port = (int)val;
    return 1;
}

/* Send buffer completely, retrying on EINTR. */

static int write_all(int fd, const uint8_t *buf, size_t n) {
    size_t sent = 0;
    while (sent < n) {
        ssize_t w = send(fd, buf + sent, n - sent, ZAP_SEND_FLAGS);
        if (w > 0) {
            sent += (size_t)w;
        } else if (w < 0 && errno == EINTR) {
            continue;
        } else {
            return -1;
        }
    }
    return 0;
}

/* Ensure at least `need` unread bytes are buffered in scratch->rx_buf.
 * Returns 1 if available, 0 on clean EOF with 0 buffered bytes, -1 on error/truncated EOF. */
static int rx_ensure(int fd, ZapScratch *s, size_t need, bool allow_clean_eof) {
    if (s->rx_end - s->rx_pos >= need)
        return 1;

    size_t avail = s->rx_end - s->rx_pos;
    if (s->rx_pos > 0) {
        if (avail == 0) {
            s->rx_pos = 0;
            s->rx_end = 0;
        } else if (ZAP_RX_BUF_SIZE - s->rx_pos < need) {
            memmove(s->rx_buf, s->rx_buf + s->rx_pos, avail);
            s->rx_pos = 0;
            s->rx_end = avail;
        }
    }

    while (s->rx_end - s->rx_pos < need) {
        ssize_t r = recv(fd, s->rx_buf + s->rx_end, ZAP_RX_BUF_SIZE - s->rx_end, 0);
        if (r > 0) {
            s->rx_end += (size_t)r;
        } else if (r == 0) {
            return (s->rx_end == s->rx_pos && allow_clean_eof) ? 0 : -1;
        } else {
            if (errno == EINTR) continue;
            return -1;
        }
    }
    return 1;
}

/*
 * Read one complete ZAP frame using the connection's buffered reader
 * (supporting both canonical 4-byte BE length-prefixed frames [u32be len][ZAP\0 ...]
 * and legacy unframed [ZAP\0 ...] frames) with zero per-frame copies.
 * Returns 1 on success, 0 on clean EOF before frame start, -1 on malformed/error.
 */
static int read_zap_frame_buffered(int fd, ZapScratch *s,
                                   const uint8_t **out_ptr, size_t *out_len,
                                   bool *out_framed) {
    int rc = rx_ensure(fd, s, 4, true);
    if (rc <= 0) return rc;

    const uint8_t *lead = s->rx_buf + s->rx_pos;
    if (memcmp(lead, ZAP_MAGIC, ZAP_MAGIC_LEN) == 0) {
        /* Legacy unframed ZAP frame: header size field defines total bytes. */
        if (rx_ensure(fd, s, ZAP_HEADER_SIZE, false) != 1)
            return -1;
        uint32_t total = zap_read_u32(s->rx_buf + s->rx_pos + 12);
        if (total < ZAP_HEADER_SIZE || total > ZAP_BUF_SIZE)
            return -1;
        if (rx_ensure(fd, s, total, false) != 1)
            return -1;
        *out_framed = false;
        *out_ptr = s->rx_buf + s->rx_pos;
        *out_len = total;
        s->rx_pos += total;
        return 1;
    }

    /* Canonical 4-byte big-endian length-prefixed ZAP frame. */
    uint32_t frame_len = zap_read_u32be(lead);
    if (frame_len < ZAP_HEADER_SIZE || frame_len > ZAP_BUF_SIZE)
        return -1;
    s->rx_pos += 4;
    if (rx_ensure(fd, s, frame_len, false) != 1)
        return -1;
    *out_framed = true;
    *out_ptr = s->rx_buf + s->rx_pos;
    *out_len = frame_len;
    s->rx_pos += frame_len;
    return 1;
}

/* Send ZAP response in a single syscall using scratch->resp_buf (zero malloc/calloc/free). */
static int send_zap_response(int client_fd, uint32_t status, const char *body,
                             size_t body_len, bool framed, ZapScratch *scratch) {
    size_t prefix = framed ? 4 : 0;
    uint32_t resp_size = zap_write_response(scratch->resp_buf + prefix,
                                            ZAP_RESP_BUF_SIZE - prefix,
                                            status, (const uint8_t *)body,
                                            (uint32_t)body_len);
    if (resp_size == 0) return -1;

    if (framed)
        zap_write_u32be(scratch->resp_buf, resp_size);

    return write_all(client_fd, scratch->resp_buf, prefix + resp_size);
}

/* Format prefix + JSON-escaped string + suffix into dst without truncation overflow.
 * Fast-paths contiguous safe ASCII runs with bulk memcpy. */
static size_t json_format_wrapped(char *dst, size_t dst_cap, const char *prefix,
                                  const char *src, size_t src_len, const char *suffix) {
    size_t plen = strlen(prefix);
    size_t slen = strlen(suffix);
    if (dst_cap <= plen + slen + 1) {
        if (dst_cap > 0) dst[0] = '\0';
        return 0;
    }
    size_t pos = 0;
    memcpy(dst, prefix, plen);
    pos += plen;
    size_t limit = dst_cap - slen - 1;

    size_t i = 0;
    while (i < src_len && pos < limit) {
        size_t run_start = i;
        while (i < src_len) {
            unsigned char c = (unsigned char)src[i];
            if (c < 0x20 || c == '"' || c == '\\') break;
            i++;
        }
        size_t run_len = i - run_start;
        if (run_len > 0) {
            size_t avail = limit - pos;
            if (run_len > avail) {
                memcpy(dst + pos, src + run_start, avail);
                pos += avail;
                break;
            }
            memcpy(dst + pos, src + run_start, run_len);
            pos += run_len;
        }
        if (i >= src_len) break;

        unsigned char c = (unsigned char)src[i++];
        if (c == '"' || c == '\\') {
            if (pos + 2 > limit) break;
            dst[pos++] = '\\';
            dst[pos++] = (char)c;
        } else if (c == '\n') {
            if (pos + 2 > limit) break;
            dst[pos++] = '\\';
            dst[pos++] = 'n';
        } else if (c == '\r') {
            if (pos + 2 > limit) break;
            dst[pos++] = '\\';
            dst[pos++] = 'r';
        } else if (c == '\t') {
            if (pos + 2 > limit) break;
            dst[pos++] = '\\';
            dst[pos++] = 't';
        } else if (c == '\b') {
            if (pos + 2 > limit) break;
            dst[pos++] = '\\';
            dst[pos++] = 'b';
        } else if (c == '\f') {
            if (pos + 2 > limit) break;
            dst[pos++] = '\\';
            dst[pos++] = 'f';
        } else {
            if (pos + 6 > limit) break;
            pos += (size_t)snprintf(dst + pos, limit - pos + 1, "\\u%04x", (unsigned int)c);
        }
    }

    memcpy(dst + pos, suffix, slen);
    pos += slen;
    dst[pos] = '\0';
    return pos;
}

static size_t json_unescape_into(const char *start, const char *end,
                                 char *dst, size_t dst_cap) {
    size_t raw_len = (size_t)(end - start);
    size_t j = 0;
    for (size_t i = 0; i < raw_len && j < dst_cap; i++) {
        if (start[i] == '\\' && i + 1 < raw_len) {
            char next = start[++i];
            switch (next) {
                case '"':  dst[j++] = '"';  break;
                case '\\': dst[j++] = '\\'; break;
                case '/':  dst[j++] = '/';  break;
                case 'b':  dst[j++] = '\b'; break;
                case 'f':  dst[j++] = '\f'; break;
                case 'n':  dst[j++] = '\n'; break;
                case 'r':  dst[j++] = '\r'; break;
                case 't':  dst[j++] = '\t'; break;
                default:   dst[j++] = next; break;
            }
        } else {
            dst[j++] = start[i];
        }
    }
    return j;
}

/* Locate `"key":` inside [json, json+json_len) without NUL-termination or heap allocation.
 * Returns pointer immediately after the ':' (with trailing whitespace skipped), or NULL. */
static const char *json_find_key_value(const char *json, size_t json_len,
                                       const char *quoted_key, size_t qk_len) {
    const char *p = json;
    const char *end = json + json_len;
    while (p + qk_len < end) {
        const char *hit = memchr(p, '"', (size_t)(end - p));
        if (!hit || hit + qk_len > end) return NULL;
        if (memcmp(hit, quoted_key, qk_len) == 0) {
            const char *q = hit + qk_len;
            while (q < end && (*q == ' ' || *q == '\t' || *q == '\n' || *q == '\r'))
                q++;
            if (q < end && *q == ':') {
                q++;
                while (q < end && (*q == ' ' || *q == '\t' || *q == '\n' || *q == '\r'))
                    q++;
                return q;
            }
        }
        p = hit + 1;
    }
    return NULL;
}

/*
 * Zero-alloc JSON string field extractor.
 * When the string contains no backslash escapes, sets *out_ptr directly into json (zero copy).
 * Otherwise unescapes into [unesc_buf + *unesc_used, unesc_buf + unesc_cap).
 * Returns true if key was found with a valid string value.
 */
static bool json_extract_slice(const char *json, size_t json_len,
                               const char *quoted_key, size_t qk_len,
                               char *unesc_buf, size_t unesc_cap, size_t *unesc_used,
                               const char **out_ptr, size_t *out_len) {
    const char *end = json + json_len;
    const char *p = json_find_key_value(json, json_len, quoted_key, qk_len);
    if (!p || p >= end || *p != '"')
        return false;
    p++; /* skip opening quote */

    const char *start = p;
    bool has_escape = false;
    while (p < end) {
        if (*p == '\\') {
            has_escape = true;
            if (p + 1 < end) p += 2;
            else return false;
            continue;
        }
        if (*p == '"') break;
        p++;
    }
    if (p >= end || *p != '"')
        return false;

    if (!has_escape) {
        *out_ptr = start;
        *out_len = (size_t)(p - start);
        return true;
    }

    size_t used = *unesc_used;
    if (used >= unesc_cap) return false;
    size_t n = json_unescape_into(start, p, unesc_buf + used, unesc_cap - used);
    *out_ptr = unesc_buf + used;
    *out_len = n;
    *unesc_used = used + n;
    return true;
}

/*
 * Zero-alloc JSON string array extractor (up to max_args entries).
 * Populates out_ptrs[i] / out_lens[i] directly into json or unesc_buf.
 */
static int json_extract_string_array_slices(const char *json, size_t json_len,
                                            const char *quoted_key, size_t qk_len,
                                            char *unesc_buf, size_t unesc_cap, size_t *unesc_used,
                                            const char **out_ptrs, size_t *out_lens, int max_args) {
    const char *end = json + json_len;
    const char *p = json_find_key_value(json, json_len, quoted_key, qk_len);
    if (!p || p >= end || *p != '[')
        return 0;
    p++; /* skip [ */

    int count = 0;
    while (p < end && count < max_args) {
        while (p < end && (*p == ' ' || *p == '\t' || *p == '\n' || *p == '\r' || *p == ','))
            p++;
        if (p >= end || *p == ']' || *p != '"')
            break;
        p++; /* skip opening quote */

        const char *start = p;
        bool has_escape = false;
        while (p < end) {
            if (*p == '\\') {
                has_escape = true;
                if (p + 1 < end) p += 2;
                else return count;
                continue;
            }
            if (*p == '"') break;
            p++;
        }
        if (p >= end || *p != '"')
            break;

        const char *str_end = p;
        p++; /* skip closing quote */

        if (!has_escape) {
            out_ptrs[count] = start;
            out_lens[count] = (size_t)(str_end - start);
            count++;
        } else {
            size_t used = *unesc_used;
            if (used >= unesc_cap) break;
            size_t n = json_unescape_into(start, str_end, unesc_buf + used, unesc_cap - used);
            out_ptrs[count] = unesc_buf + used;
            out_lens[count] = n;
            *unesc_used = used + n;
            count++;
        }
    }
    return count;
}

/* Format a ValkeyModuleCallReply into scratch->result_buf (must be called under Valkey GIL). */
static const char *format_cmd_reply(ValkeyModuleCallReply *reply, char *result_buf,
                                    size_t *out_len, uint32_t *out_status) {
    if (!reply) {
        static const char kFailed[] = "{\"error\":\"command failed\"}";
        *out_status = 500;
        *out_len = sizeof(kFailed) - 1;
        return kFailed;
    }
    int rtype = ValkeyModule_CallReplyType(reply);
    if (rtype == VALKEYMODULE_REPLY_STRING) {
        size_t rlen;
        const char *rval = ValkeyModule_CallReplyStringPtr(reply, &rlen);
        *out_len = json_format_wrapped(result_buf, ZAP_BUF_SIZE, "{\"result\":\"", rval, rlen, "\"}");
        return result_buf;
    } else if (rtype == VALKEYMODULE_REPLY_INTEGER) {
        long long ival = ValkeyModule_CallReplyInteger(reply);
        int n = snprintf(result_buf, ZAP_BUF_SIZE, "{\"result\":%lld}", ival);
        *out_len = n > 0 ? (size_t)n : 0;
        return result_buf;
    } else if (rtype == VALKEYMODULE_REPLY_ERROR) {
        size_t rlen;
        const char *rval = ValkeyModule_CallReplyStringPtr(reply, &rlen);
        *out_len = json_format_wrapped(result_buf, ZAP_BUF_SIZE, "{\"error\":\"", rval, rlen, "\"}");
        *out_status = 400;
        return result_buf;
    } else {
        static const char kOk[] = "{\"result\":\"ok\"}";
        *out_len = sizeof(kOk) - 1;
        return kOk;
    }
}

/*
 * Handle a single ZAP message — route to KV commands.
 * Parses ZAP header + JSON outside the Valkey GIL, then locks the reused
 * per-connection ThreadSafeContext strictly around ValkeyModule_Call.
 * Returns 0 on successful reply write, -1 on I/O failure.
 */
static int handle_message(int client_fd, const uint8_t *data, size_t len,
                          bool framed, ZapScratch *scratch, ValkeyModuleCtx *ctx) {
    ZapHeader hdr;
    if (!zap_parse_header(data, len, &hdr)) {
        static const char err[] = "{\"error\":\"invalid ZAP message\"}";
        return send_zap_response(client_fd, 400, err, sizeof(err) - 1, framed, scratch);
    }

    uint32_t path_len, body_len;
    const char *path = zap_read_text(data, len, hdr.root_offset, ZAP_FIELD_PATH, &path_len);
    const uint8_t *body_u8 = zap_read_bytes(data, len, hdr.root_offset, ZAP_FIELD_BODY, &body_len);
    const char *body = body_u8 ? (const char *)body_u8 : "";
    if (body_len >= ZAP_BUF_SIZE) body_len = 0;

    const char *result = NULL;
    size_t result_len = 0;
    uint32_t status = 200;
    size_t unesc_used = 0;
    char *result_buf = scratch->result_buf;

    if (path && path_len == 4 && memcmp(path, "/get", 4) == 0) {
        /* GET — body is JSON: {"key":"mykey"} */
        const char *key_ptr = NULL;
        size_t key_len = 0;
        if (!json_extract_slice(body, body_len, "\"key\"", 5,
                                scratch->unesc_buf, ZAP_BUF_SIZE, &unesc_used,
                                &key_ptr, &key_len)) {
            /* Fallback: treat raw body as key for backwards compat */
            key_ptr = body;
            key_len = body_len;
        }

        if (key_ptr && key_len > 0) {
            ValkeyModule_ThreadSafeContextLock(ctx);
            ValkeyModuleString *key = ValkeyModule_CreateString(ctx, key_ptr, key_len);
            ValkeyModuleCallReply *reply = ValkeyModule_Call(ctx, "GET", "s", key);
            ValkeyModule_FreeString(ctx, key);

            if (reply && ValkeyModule_CallReplyType(reply) == VALKEYMODULE_REPLY_STRING) {
                size_t rlen;
                const char *rval = ValkeyModule_CallReplyStringPtr(reply, &rlen);
                result_len = json_format_wrapped(result_buf, ZAP_BUF_SIZE, "{\"value\":\"", rval, rlen, "\"}");
                result = result_buf;
            } else {
                static const char kNotFound[] = "{\"error\":\"not found\"}";
                result = kNotFound;
                result_len = sizeof(kNotFound) - 1;
                status = 404;
            }
            if (reply) ValkeyModule_FreeCallReply(reply);
            ValkeyModule_ThreadSafeContextUnlock(ctx);
        } else {
            static const char kKeyReq[] = "{\"error\":\"key required\"}";
            result = kKeyReq;
            result_len = sizeof(kKeyReq) - 1;
            status = 400;
        }

    } else if (path && path_len == 4 && memcmp(path, "/set", 4) == 0) {
        /* SET — body is JSON: {"key":"mykey", "value":"myval"} */
        const char *key_ptr = NULL, *val_ptr = NULL;
        size_t key_len = 0, val_len = 0;
        bool has_key = json_extract_slice(body, body_len, "\"key\"", 5,
                                          scratch->unesc_buf, ZAP_BUF_SIZE, &unesc_used,
                                          &key_ptr, &key_len);
        bool has_val = has_key && json_extract_slice(body, body_len, "\"value\"", 7,
                                                     scratch->unesc_buf, ZAP_BUF_SIZE, &unesc_used,
                                                     &val_ptr, &val_len);

        if (has_key && has_val) {
            ValkeyModule_ThreadSafeContextLock(ctx);
            ValkeyModuleString *key = ValkeyModule_CreateString(ctx, key_ptr, key_len);
            ValkeyModuleString *val = ValkeyModule_CreateString(ctx, val_ptr, val_len);
            ValkeyModuleCallReply *reply = ValkeyModule_Call(ctx, "SET", "ss", key, val);
            ValkeyModule_FreeString(ctx, key);
            ValkeyModule_FreeString(ctx, val);
            if (reply) ValkeyModule_FreeCallReply(reply);
            ValkeyModule_ThreadSafeContextUnlock(ctx);

            static const char kOk[] = "{\"status\":\"ok\"}";
            result = kOk;
            result_len = sizeof(kOk) - 1;
        } else {
            static const char kBadSet[] = "{\"error\":\"key and value required in JSON body\"}";
            result = kBadSet;
            result_len = sizeof(kBadSet) - 1;
            status = 400;
        }

    } else if (path && path_len == 4 && memcmp(path, "/del", 4) == 0) {
        /* DEL — body is JSON: {"key":"mykey"} */
        const char *key_ptr = NULL;
        size_t key_len = 0;
        if (!json_extract_slice(body, body_len, "\"key\"", 5,
                                scratch->unesc_buf, ZAP_BUF_SIZE, &unesc_used,
                                &key_ptr, &key_len)) {
            key_ptr = body;
            key_len = body_len;
        }

        if (key_ptr && key_len > 0) {
            ValkeyModule_ThreadSafeContextLock(ctx);
            ValkeyModuleString *key = ValkeyModule_CreateString(ctx, key_ptr, key_len);
            ValkeyModuleCallReply *reply = ValkeyModule_Call(ctx, "DEL", "s", key);
            ValkeyModule_FreeString(ctx, key);

            long long deleted = 0;
            if (reply && ValkeyModule_CallReplyType(reply) == VALKEYMODULE_REPLY_INTEGER)
                deleted = ValkeyModule_CallReplyInteger(reply);
            if (reply) ValkeyModule_FreeCallReply(reply);
            ValkeyModule_ThreadSafeContextUnlock(ctx);

            int n = snprintf(result_buf, ZAP_BUF_SIZE,
                             "{\"status\":\"ok\",\"deleted\":%lld}", deleted);
            result = result_buf;
            result_len = n > 0 ? (size_t)n : 0;
        } else {
            static const char kKeyReq[] = "{\"error\":\"key required\"}";
            result = kKeyReq;
            result_len = sizeof(kKeyReq) - 1;
            status = 400;
        }

    } else if (path && path_len == 4 && memcmp(path, "/cmd", 4) == 0) {
        /* Generic command — body is JSON: {"cmd":"COMMAND","args":["arg1","arg2"]} */
        const char *cmd_ptr = NULL;
        size_t cmd_len = 0;
        bool has_cmd = json_extract_slice(body, body_len, "\"cmd\"", 5,
                                          scratch->unesc_buf, ZAP_BUF_SIZE, &unesc_used,
                                          &cmd_ptr, &cmd_len);

        if (has_cmd && cmd_len > 0 && cmd_len < 128) {
            char cmd_buf[128];
            memcpy(cmd_buf, cmd_ptr, cmd_len);
            cmd_buf[cmd_len] = '\0';

            const char *arg_ptrs[8];
            size_t arg_lens[8];
            int argc = json_extract_string_array_slices(body, body_len, "\"args\"", 6,
                                                        scratch->unesc_buf, ZAP_BUF_SIZE, &unesc_used,
                                                        arg_ptrs, arg_lens, 8);

            ValkeyModule_ThreadSafeContextLock(ctx);
            ValkeyModuleCallReply *reply = NULL;
            if (argc == 0) {
                reply = ValkeyModule_Call(ctx, cmd_buf, "");
            } else {
                ValkeyModuleString *rm_args[8];
                char fmt[9];
                for (int i = 0; i < argc; i++) {
                    rm_args[i] = ValkeyModule_CreateString(ctx, arg_ptrs[i], arg_lens[i]);
                    fmt[i] = 's';
                }
                fmt[argc] = '\0';

                reply = ValkeyModule_Call(ctx, cmd_buf, fmt,
                    argc >= 1 ? rm_args[0] : NULL,
                    argc >= 2 ? rm_args[1] : NULL,
                    argc >= 3 ? rm_args[2] : NULL,
                    argc >= 4 ? rm_args[3] : NULL,
                    argc >= 5 ? rm_args[4] : NULL,
                    argc >= 6 ? rm_args[5] : NULL,
                    argc >= 7 ? rm_args[6] : NULL,
                    argc >= 8 ? rm_args[7] : NULL);

                for (int i = 0; i < argc; i++)
                    ValkeyModule_FreeString(ctx, rm_args[i]);
            }
            result = format_cmd_reply(reply, result_buf, &result_len, &status);
            if (reply) ValkeyModule_FreeCallReply(reply);
            ValkeyModule_ThreadSafeContextUnlock(ctx);
        } else {
            static const char kCmdReq[] = "{\"error\":\"cmd required in JSON body\"}";
            result = kCmdReq;
            result_len = sizeof(kCmdReq) - 1;
            status = 400;
        }

    } else {
        static const char kUnknown[] = "{\"error\":\"unknown path\"}";
        result = kUnknown;
        result_len = sizeof(kUnknown) - 1;
        status = 400;
    }

    return send_zap_response(client_fd, status, result, result_len, framed, scratch);
}

/*
 * Listener thread — accepts ZAP connections and serves persistent keepalive frames.
 * Heap-allocates ZapScratch so thread stack usage stays under 1 KiB (safe on
 * Alpine/musl's 128 KiB default pthread stack even under -O2 inlining).
 */
static void *zap_listener_thread(void *arg) {
    (void)arg;
    ZapScratch *scratch = malloc(sizeof(*scratch));
    if (!scratch) return NULL;

    while (zap_running) {
        int client_fd = accept(zap_server_fd, NULL, NULL);
        if (client_fd < 0) {
            if (errno == EINTR) continue;
            break;
        }

        int one = 1;
        setsockopt(client_fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof(one));

        struct timeval tv;
        tv.tv_sec = ZAP_IO_TIMEOUT_SEC;
        tv.tv_usec = 0;
        setsockopt(client_fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
        setsockopt(client_fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));

        scratch->rx_pos = 0;
        scratch->rx_end = 0;

        ValkeyModuleCtx *ctx = ValkeyModule_GetThreadSafeContext(NULL);
        if (!ctx) {
            close(client_fd);
            continue;
        }

        while (zap_running) {
            const uint8_t *frame = NULL;
            size_t frame_len = 0;
            bool framed = false;
            int rc = read_zap_frame_buffered(client_fd, scratch, &frame, &frame_len, &framed);
            if (rc <= 0)
                break;
            if (handle_message(client_fd, frame, frame_len, framed, scratch, ctx) != 0)
                break;
        }

        ValkeyModule_FreeThreadSafeContext(ctx);
        close(client_fd);
    }

    free(scratch);
    return NULL;
}

/*
 * Module load — start ZAP listener.
 */
int ValkeyModule_OnLoad(ValkeyModuleCtx *ctx, ValkeyModuleString **argv, int argc) {
    if (ValkeyModule_Init(ctx, "zap", 1, VALKEYMODULE_APIVER_1) == VALKEYMODULE_ERR)
        return VALKEYMODULE_ERR;

    zap_port = 9653;
    snprintf(zap_bind, sizeof(zap_bind), "127.0.0.1");

    /* Check KV_ZAP_BIND environment variable (e.g. 127.0.0.1 behind PQ ZAP gateway).
     * Fail closed if explicitly configured to an invalid IPv4 address. */
    const char *env_bind = getenv("KV_ZAP_BIND");
    if (env_bind && env_bind[0] != '\0') {
        struct in_addr parsed_addr;
        if (strlen(env_bind) >= sizeof(zap_bind) ||
            inet_pton(AF_INET, env_bind, &parsed_addr) != 1) {
            ValkeyModule_Log(ctx, "warning", "zap: invalid KV_ZAP_BIND='%s' (fail-closed)", env_bind);
            return VALKEYMODULE_ERR;
        }
        snprintf(zap_bind, sizeof(zap_bind), "%s", env_bind);
    }

    /* Check KV_ZAP_PORT environment variable fallback */
    const char *env_port = getenv("KV_ZAP_PORT");
    if (env_port) {
        int parsed = 0;
        if (parse_port(env_port, &parsed))
            zap_port = parsed;
        else
            ValkeyModule_Log(ctx, "warning", "zap: ignoring invalid KV_ZAP_PORT='%s'", env_port);
    }

    /* Parse optional arguments: PORT/--port/--port= and BIND/--bind/--bind= */
    for (int i = 0; i < argc; i++) {
        const char *arg = ValkeyModule_StringPtrLen(argv[i], NULL);
        if ((strcasecmp(arg, "PORT") == 0 || strcmp(arg, "--port") == 0) && i + 1 < argc) {
            const char *val = ValkeyModule_StringPtrLen(argv[++i], NULL);
            int parsed = 0;
            if (parse_port(val, &parsed))
                zap_port = parsed;
            else
                ValkeyModule_Log(ctx, "warning", "zap: ignoring invalid port argument '%s'", val);
        } else if (strncmp(arg, "--port=", 7) == 0) {
            int parsed = 0;
            if (parse_port(arg + 7, &parsed))
                zap_port = parsed;
            else
                ValkeyModule_Log(ctx, "warning", "zap: ignoring invalid port argument '%s'", arg);
        } else if ((strcasecmp(arg, "BIND") == 0 || strcmp(arg, "--bind") == 0) && i + 1 < argc) {
            const char *val = ValkeyModule_StringPtrLen(argv[++i], NULL);
            struct in_addr parsed_addr;
            if (strlen(val) >= sizeof(zap_bind) ||
                inet_pton(AF_INET, val, &parsed_addr) != 1) {
                ValkeyModule_Log(ctx, "warning", "zap: invalid bind argument '%s' (fail-closed)", val);
                return VALKEYMODULE_ERR;
            }
            snprintf(zap_bind, sizeof(zap_bind), "%s", val);
        } else if (strncmp(arg, "--bind=", 7) == 0) {
            const char *val = arg + 7;
            struct in_addr parsed_addr;
            if (strlen(val) >= sizeof(zap_bind) ||
                inet_pton(AF_INET, val, &parsed_addr) != 1) {
                ValkeyModule_Log(ctx, "warning", "zap: invalid bind argument '%s' (fail-closed)", arg);
                return VALKEYMODULE_ERR;
            }
            snprintf(zap_bind, sizeof(zap_bind), "%s", val);
        }
    }

    zap_server_fd = socket(AF_INET, SOCK_STREAM, 0);
    if (zap_server_fd < 0) {
        ValkeyModule_Log(ctx, "warning", "zap: failed to create listener socket: %s", strerror(errno));
        return VALKEYMODULE_ERR;
    }

    int opt = 1;
    setsockopt(zap_server_fd, SOL_SOCKET, SO_REUSEADDR, &opt, sizeof(opt));

    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;
    if (inet_pton(AF_INET, zap_bind, &addr.sin_addr) != 1) {
        ValkeyModule_Log(ctx, "warning", "zap: invalid bind address '%s'", zap_bind);
        close(zap_server_fd);
        zap_server_fd = -1;
        return VALKEYMODULE_ERR;
    }
    addr.sin_port = htons(zap_port);

    if (bind(zap_server_fd, (struct sockaddr *)&addr, sizeof(addr)) < 0) {
        ValkeyModule_Log(ctx, "warning", "zap: failed to bind %s:%d: %s",
                         zap_bind, zap_port, strerror(errno));
        close(zap_server_fd);
        zap_server_fd = -1;
        return VALKEYMODULE_ERR;
    }

    if (listen(zap_server_fd, 32) < 0) {
        ValkeyModule_Log(ctx, "warning", "zap: failed to listen on %s:%d: %s",
                         zap_bind, zap_port, strerror(errno));
        close(zap_server_fd);
        zap_server_fd = -1;
        return VALKEYMODULE_ERR;
    }

    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setstacksize(&attr, ZAP_THREAD_STACK_SIZE);

    zap_running = 1;
    int rc = pthread_create(&zap_thread, &attr, zap_listener_thread, NULL);
    pthread_attr_destroy(&attr);
    if (rc != 0) {
        zap_running = 0;
        close(zap_server_fd);
        zap_server_fd = -1;
        ValkeyModule_Log(ctx, "warning", "zap: failed to start listener thread: %s", strerror(rc));
        return VALKEYMODULE_ERR;
    }
    zap_thread_started = 1;

    ValkeyModule_Log(ctx, "notice", "zap: listening on %s:%d", zap_bind, zap_port);
    return VALKEYMODULE_OK;
}

/*
 * Module unload — stop ZAP listener.
 */
int ValkeyModule_OnUnload(ValkeyModuleCtx *ctx) {
    zap_running = 0;
    if (zap_server_fd >= 0) {
        shutdown(zap_server_fd, SHUT_RDWR);
        close(zap_server_fd);
        zap_server_fd = -1;
    }
    if (zap_thread_started) {
        pthread_join(zap_thread, NULL);
        zap_thread_started = 0;
    }
    ValkeyModule_Log(ctx, "notice", "zap: listener stopped");
    return VALKEYMODULE_OK;
}
