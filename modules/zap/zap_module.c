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
#include <arpa/inet.h>
#include <unistd.h>
#include <errno.h>
#include <string.h>
#include <strings.h>
#include <stdlib.h>
#include <stdio.h>

#define ZAP_BUF_SIZE          65536
#define ZAP_THREAD_STACK_SIZE (512 * 1024)
#define ZAP_IO_TIMEOUT_SEC    30

#ifdef MSG_NOSIGNAL
#define ZAP_SEND_FLAGS MSG_NOSIGNAL
#else
#define ZAP_SEND_FLAGS 0
#endif

typedef struct {
    uint8_t recv_buf[ZAP_BUF_SIZE];
    char    body_buf[ZAP_BUF_SIZE];
    char    result_buf[ZAP_BUF_SIZE];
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

/* Read exactly n bytes. Returns 1 on full read, 0 on clean EOF at offset 0, -1 on error/truncated EOF. */
static int read_exact(int fd, uint8_t *buf, size_t n, bool allow_clean_eof) {
    size_t got = 0;
    while (got < n) {
        ssize_t r = recv(fd, buf + got, n - got, 0);
        if (r > 0) {
            got += (size_t)r;
        } else if (r == 0) {
            return (got == 0 && allow_clean_eof) ? 0 : -1;
        } else {
            if (errno == EINTR) continue;
            return -1;
        }
    }
    return 1;
}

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

/*
 * Read one complete ZAP frame (supporting both canonical 4-byte BE length-prefixed
 * frames [u32be len][ZAP\0 ...] and legacy unframed [ZAP\0 ...] frames).
 * Returns 1 on success, 0 on clean EOF before frame start, -1 on malformed/error.
 */
static int read_zap_frame(int fd, uint8_t *buf, size_t max_len,
                          size_t *out_len, bool *out_framed) {
    uint8_t lead[4];
    int rc = read_exact(fd, lead, sizeof(lead), true);
    if (rc <= 0) return rc;

    if (memcmp(lead, ZAP_MAGIC, ZAP_MAGIC_LEN) == 0) {
        /* Legacy unframed ZAP frame: header size field defines total bytes. */
        *out_framed = false;
        memcpy(buf, lead, sizeof(lead));
        if (read_exact(fd, buf + 4, ZAP_HEADER_SIZE - 4, false) != 1)
            return -1;
        uint32_t total = zap_read_u32(buf + 12);
        if (total < ZAP_HEADER_SIZE || total > max_len)
            return -1;
        if (total > ZAP_HEADER_SIZE) {
            if (read_exact(fd, buf + ZAP_HEADER_SIZE, total - ZAP_HEADER_SIZE, false) != 1)
                return -1;
        }
        *out_len = total;
        return 1;
    }

    /* Canonical 4-byte big-endian length-prefixed ZAP frame. */
    uint32_t frame_len = zap_read_u32be(lead);
    if (frame_len < ZAP_HEADER_SIZE || frame_len > max_len)
        return -1;
    if (read_exact(fd, buf, frame_len, false) != 1)
        return -1;
    *out_framed = true;
    *out_len = frame_len;
    return 1;
}

static int send_zap_response(int client_fd, uint32_t status, const char *body,
                             size_t body_len, bool framed) {
    uint32_t resp_size = 0;
    uint8_t *resp = zap_build_response(status, (const uint8_t *)body,
                                       (uint32_t)body_len, &resp_size);
    if (!resp) return -1;

    int rc = 0;
    if (framed) {
        uint8_t len_prefix[4];
        zap_write_u32be(len_prefix, resp_size);
        rc = write_all(client_fd, len_prefix, sizeof(len_prefix));
    }
    if (rc == 0)
        rc = write_all(client_fd, resp, resp_size);
    free(resp);
    return rc;
}

/* Format prefix + JSON-escaped string + suffix into dst without truncation overflow. */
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

    for (size_t i = 0; i < src_len; i++) {
        unsigned char c = (unsigned char)src[i];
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
        } else if (c < 0x20) {
            if (pos + 6 > limit) break;
            pos += (size_t)snprintf(dst + pos, limit - pos + 1, "\\u%04x", (unsigned int)c);
        } else {
            if (pos + 1 > limit) break;
            dst[pos++] = (char)c;
        }
    }

    memcpy(dst + pos, suffix, slen);
    pos += slen;
    dst[pos] = '\0';
    return pos;
}

/* Unescape JSON string literal between [start, end) into newly allocated buffer. */
static char *json_unescape_dup(const char *start, const char *end) {
    size_t raw_len = (size_t)(end - start);
    char *out = malloc(raw_len + 1);
    if (!out) return NULL;
    size_t j = 0;
    for (size_t i = 0; i < raw_len; i++) {
        if (start[i] == '\\' && i + 1 < raw_len) {
            char next = start[++i];
            switch (next) {
                case '"':  out[j++] = '"';  break;
                case '\\': out[j++] = '\\'; break;
                case '/':  out[j++] = '/';  break;
                case 'b':  out[j++] = '\b'; break;
                case 'f':  out[j++] = '\f'; break;
                case 'n':  out[j++] = '\n'; break;
                case 'r':  out[j++] = '\r'; break;
                case 't':  out[j++] = '\t'; break;
                default:   out[j++] = next; break;
            }
        } else {
            out[j++] = start[i];
        }
    }
    out[j] = '\0';
    return out;
}

/*
 * Extract a string value for a given key from a JSON object.
 * Handles simple JSON like {"key":"value","other":"thing"} including escaped quotes.
 * Returns a malloc'd string or NULL if not found. Caller must free().
 */
static char *json_extract_string(const char *json, const char *key) {
    char search[256];
    const char *p, *start, *end;

    snprintf(search, sizeof(search), "\"%s\"", key);
    p = strstr(json, search);
    if (!p) return NULL;

    p += strlen(search);
    while (*p == ' ' || *p == '\t' || *p == '\n' || *p == '\r' || *p == ':')
        p++;

    if (*p != '"') return NULL;
    p++; /* skip opening quote */

    start = p;
    while (*p) {
        if (*p == '\\' && *(p + 1)) {
            p += 2;
            continue;
        }
        if (*p == '"') break;
        p++;
    }
    if (*p != '"') return NULL;
    end = p;

    return json_unescape_dup(start, end);
}

/*
 * Extract a JSON array of strings (e.g., ["arg1","arg2"]).
 * Returns count of extracted strings. Caller must free each arg and the array.
 */
static int json_extract_string_array(const char *json, const char *key,
                                      char ***out_args) {
    char search[256];
    const char *p;
    int count = 0, capacity = 8;
    char **args;

    snprintf(search, sizeof(search), "\"%s\"", key);
    p = strstr(json, search);
    if (!p) { *out_args = NULL; return 0; }

    p += strlen(search);
    while (*p == ' ' || *p == '\t' || *p == '\n' || *p == '\r' || *p == ':')
        p++;

    if (*p != '[') { *out_args = NULL; return 0; }
    p++; /* skip [ */

    args = malloc(sizeof(char *) * capacity);
    if (!args) { *out_args = NULL; return 0; }

    while (*p) {
        while (*p == ' ' || *p == '\t' || *p == '\n' || *p == '\r' || *p == ',')
            p++;
        if (*p == ']') break;
        if (*p != '"') break;
        p++; /* skip opening quote */

        const char *start = p;
        while (*p) {
            if (*p == '\\' && *(p + 1)) {
                p += 2;
                continue;
            }
            if (*p == '"') break;
            p++;
        }
        if (*p != '"') break;

        const char *end = p;
        p++; /* skip closing quote */

        if (count >= capacity) {
            capacity *= 2;
            char **new_args = realloc(args, sizeof(char *) * (size_t)capacity);
            if (!new_args) {
                for (int i = 0; i < count; i++) free(args[i]);
                free(args);
                *out_args = NULL;
                return 0;
            }
            args = new_args;
        }
        args[count] = json_unescape_dup(start, end);
        if (args[count]) {
            count++;
        }
    }

    *out_args = args;
    return count;
}

/*
 * Handle a single ZAP message — route to KV commands.
 * Returns 0 on successful reply write, -1 on I/O failure.
 */
static int handle_message(int client_fd, const uint8_t *data, size_t len,
                          bool framed, ZapScratch *scratch) {
    ZapHeader hdr;
    if (!zap_parse_header(data, len, &hdr)) {
        const char *err = "{\"error\":\"invalid ZAP message\"}";
        return send_zap_response(client_fd, 400, err, strlen(err), framed);
    }

    uint32_t path_len, body_len;
    const char *path = zap_read_text(data, len, hdr.root_offset, ZAP_FIELD_PATH, &path_len);
    const uint8_t *body = zap_read_bytes(data, len, hdr.root_offset, ZAP_FIELD_BODY, &body_len);

    char path_buf[256] = {0};
    if (path && path_len < sizeof(path_buf))
        memcpy(path_buf, path, path_len);

    char *body_buf = scratch->body_buf;
    size_t body_copy_len = 0;
    if (body && body_len < ZAP_BUF_SIZE) {
        memcpy(body_buf, body, body_len);
        body_copy_len = body_len;
    }
    body_buf[body_copy_len] = '\0';

    const char *result = NULL;
    uint32_t status = 200;
    char *result_buf = scratch->result_buf;

    ValkeyModuleCtx *ctx = ValkeyModule_GetThreadSafeContext(NULL);
    ValkeyModule_ThreadSafeContextLock(ctx);

    if (strcmp(path_buf, "/get") == 0) {
        /* GET — body is JSON: {"key":"mykey"} */
        char *key_str = json_extract_string(body_buf, "key");
        if (!key_str) {
            /* Fallback: treat raw body as key for backwards compat */
            key_str = strndup(body_buf, body_copy_len);
        }

        if (key_str && strlen(key_str) > 0) {
            ValkeyModuleString *key = ValkeyModule_CreateString(ctx, key_str, strlen(key_str));
            ValkeyModuleCallReply *reply = ValkeyModule_Call(ctx, "GET", "s", key);
            ValkeyModule_FreeString(ctx, key);

            if (reply && ValkeyModule_CallReplyType(reply) == VALKEYMODULE_REPLY_STRING) {
                size_t rlen;
                const char *rval = ValkeyModule_CallReplyStringPtr(reply, &rlen);
                json_format_wrapped(result_buf, ZAP_BUF_SIZE, "{\"value\":\"", rval, rlen, "\"}");
                result = result_buf;
            } else {
                result = "{\"error\":\"not found\"}";
                status = 404;
            }
            if (reply) ValkeyModule_FreeCallReply(reply);
        } else {
            result = "{\"error\":\"key required\"}";
            status = 400;
        }
        free(key_str);

    } else if (strcmp(path_buf, "/set") == 0) {
        /* SET — body is JSON: {"key":"mykey", "value":"myval"} */
        char *key_str = json_extract_string(body_buf, "key");
        char *val_str = json_extract_string(body_buf, "value");

        if (key_str && val_str) {
            ValkeyModuleString *key = ValkeyModule_CreateString(ctx, key_str, strlen(key_str));
            ValkeyModuleString *val = ValkeyModule_CreateString(ctx, val_str, strlen(val_str));
            ValkeyModuleCallReply *reply = ValkeyModule_Call(ctx, "SET", "ss", key, val);
            ValkeyModule_FreeString(ctx, key);
            ValkeyModule_FreeString(ctx, val);
            if (reply) ValkeyModule_FreeCallReply(reply);
            result = "{\"status\":\"ok\"}";
        } else {
            result = "{\"error\":\"key and value required in JSON body\"}";
            status = 400;
        }
        free(key_str);
        free(val_str);

    } else if (strcmp(path_buf, "/del") == 0) {
        /* DEL — body is JSON: {"key":"mykey"} */
        char *key_str = json_extract_string(body_buf, "key");
        if (!key_str) {
            key_str = strndup(body_buf, body_copy_len);
        }

        if (key_str && strlen(key_str) > 0) {
            ValkeyModuleString *key = ValkeyModule_CreateString(ctx, key_str, strlen(key_str));
            ValkeyModuleCallReply *reply = ValkeyModule_Call(ctx, "DEL", "s", key);
            ValkeyModule_FreeString(ctx, key);

            long long deleted = 0;
            if (reply && ValkeyModule_CallReplyType(reply) == VALKEYMODULE_REPLY_INTEGER)
                deleted = ValkeyModule_CallReplyInteger(reply);
            if (reply) ValkeyModule_FreeCallReply(reply);

            snprintf(result_buf, ZAP_BUF_SIZE,
                     "{\"status\":\"ok\",\"deleted\":%lld}", deleted);
            result = result_buf;
        } else {
            result = "{\"error\":\"key required\"}";
            status = 400;
        }
        free(key_str);

    } else if (strcmp(path_buf, "/cmd") == 0) {
        /* Generic command — body is JSON: {"cmd":"COMMAND","args":["arg1","arg2"]} */
        char *cmd_str = json_extract_string(body_buf, "cmd");

        if (cmd_str && strlen(cmd_str) > 0) {
            char **args = NULL;
            int argc = json_extract_string_array(body_buf, "args", &args);

            if (argc == 0) {
                /* No args — call command with no arguments */
                ValkeyModuleCallReply *reply = ValkeyModule_Call(ctx, cmd_str, "");
                if (reply) {
                    int rtype = ValkeyModule_CallReplyType(reply);
                    if (rtype == VALKEYMODULE_REPLY_STRING) {
                        size_t rlen;
                        const char *rval = ValkeyModule_CallReplyStringPtr(reply, &rlen);
                        json_format_wrapped(result_buf, ZAP_BUF_SIZE, "{\"result\":\"", rval, rlen, "\"}");
                        result = result_buf;
                    } else if (rtype == VALKEYMODULE_REPLY_INTEGER) {
                        long long ival = ValkeyModule_CallReplyInteger(reply);
                        snprintf(result_buf, ZAP_BUF_SIZE,
                                 "{\"result\":%lld}", ival);
                        result = result_buf;
                    } else if (rtype == VALKEYMODULE_REPLY_ERROR) {
                        size_t rlen;
                        const char *rval = ValkeyModule_CallReplyStringPtr(reply, &rlen);
                        json_format_wrapped(result_buf, ZAP_BUF_SIZE, "{\"error\":\"", rval, rlen, "\"}");
                        result = result_buf;
                        status = 400;
                    } else {
                        result = "{\"result\":\"ok\"}";
                    }
                    ValkeyModule_FreeCallReply(reply);
                } else {
                    result = "{\"error\":\"command failed\"}";
                    status = 500;
                }
            } else {
                /* Build ValkeyModuleString array for args (up to 8 arguments) */
                int call_argc = argc > 8 ? 8 : argc;
                ValkeyModuleString **rm_args = malloc(sizeof(ValkeyModuleString *) * (size_t)call_argc);
                if (rm_args) {
                    /* Build format string: "sss..." one 's' per arg */
                    char *fmt = malloc((size_t)call_argc + 1);
                    if (fmt) {
                        int i;
                        for (i = 0; i < call_argc; i++) {
                            rm_args[i] = ValkeyModule_CreateString(ctx, args[i], strlen(args[i]));
                            fmt[i] = 's';
                        }
                        fmt[call_argc] = '\0';

                        ValkeyModuleCallReply *reply = ValkeyModule_Call(ctx, cmd_str, fmt,
                            call_argc >= 1 ? rm_args[0] : NULL,
                            call_argc >= 2 ? rm_args[1] : NULL,
                            call_argc >= 3 ? rm_args[2] : NULL,
                            call_argc >= 4 ? rm_args[3] : NULL,
                            call_argc >= 5 ? rm_args[4] : NULL,
                            call_argc >= 6 ? rm_args[5] : NULL,
                            call_argc >= 7 ? rm_args[6] : NULL,
                            call_argc >= 8 ? rm_args[7] : NULL);

                        for (i = 0; i < call_argc; i++)
                            ValkeyModule_FreeString(ctx, rm_args[i]);
                        free(fmt);

                        if (reply) {
                            int rtype = ValkeyModule_CallReplyType(reply);
                            if (rtype == VALKEYMODULE_REPLY_STRING) {
                                size_t rlen;
                                const char *rval = ValkeyModule_CallReplyStringPtr(reply, &rlen);
                                json_format_wrapped(result_buf, ZAP_BUF_SIZE, "{\"result\":\"", rval, rlen, "\"}");
                                result = result_buf;
                            } else if (rtype == VALKEYMODULE_REPLY_INTEGER) {
                                long long ival = ValkeyModule_CallReplyInteger(reply);
                                snprintf(result_buf, ZAP_BUF_SIZE,
                                         "{\"result\":%lld}", ival);
                                result = result_buf;
                            } else if (rtype == VALKEYMODULE_REPLY_ERROR) {
                                size_t rlen;
                                const char *rval = ValkeyModule_CallReplyStringPtr(reply, &rlen);
                                json_format_wrapped(result_buf, ZAP_BUF_SIZE, "{\"error\":\"", rval, rlen, "\"}");
                                result = result_buf;
                                status = 400;
                            } else {
                                result = "{\"result\":\"ok\"}";
                            }
                            ValkeyModule_FreeCallReply(reply);
                        } else {
                            result = "{\"error\":\"command failed\"}";
                            status = 500;
                        }
                    } else {
                        result = "{\"error\":\"out of memory\"}";
                        status = 500;
                    }
                    free(rm_args);
                } else {
                    result = "{\"error\":\"out of memory\"}";
                    status = 500;
                }
            }

            /* Clean up args */
            if (args) {
                int i;
                for (i = 0; i < argc; i++)
                    free(args[i]);
                free(args);
            }
        } else {
            result = "{\"error\":\"cmd required in JSON body\"}";
            status = 400;
        }
        free(cmd_str);

    } else {
        result = "{\"error\":\"unknown path\"}";
        status = 400;
    }

    ValkeyModule_ThreadSafeContextUnlock(ctx);
    ValkeyModule_FreeThreadSafeContext(ctx);

    return send_zap_response(client_fd, status, result, strlen(result), framed);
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

        struct timeval tv;
        tv.tv_sec = ZAP_IO_TIMEOUT_SEC;
        tv.tv_usec = 0;
        setsockopt(client_fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
        setsockopt(client_fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));

        while (zap_running) {
            size_t frame_len = 0;
            bool framed = false;
            int rc = read_zap_frame(client_fd, scratch->recv_buf, ZAP_BUF_SIZE,
                                    &frame_len, &framed);
            if (rc <= 0)
                break;
            if (handle_message(client_fd, scratch->recv_buf, frame_len, framed, scratch) != 0)
                break;
        }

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
