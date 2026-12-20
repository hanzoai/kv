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

/*
 * Extract a string value for a given key from a JSON object.
 * Handles simple JSON like {"key":"value","other":"thing"}.
 * Returns a malloc'd string or NULL if not found. Caller must free().
 */
static char *json_extract_string(const char *json, const char *key) {
    char search[256];
    const char *p, *start, *end;
    size_t len;
    char *result;

    snprintf(search, sizeof(search), "\"%s\"", key);
    p = strstr(json, search);
    if (!p) return NULL;

    p += strlen(search);
    while (*p == ' ' || *p == '\t' || *p == '\n' || *p == '\r' || *p == ':')
        p++;

    if (*p != '"') return NULL;
    p++; /* skip opening quote */

    start = p;
    while (*p && !(*p == '"' && *(p - 1) != '\\'))
        p++;
    if (*p != '"') return NULL;
    end = p;

    len = end - start;
    result = malloc(len + 1);
    if (!result) return NULL;
    memcpy(result, start, len);
    result[len] = '\0';
    return result;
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
        while (*p && !(*p == '"' && *(p - 1) != '\\'))
            p++;
        if (*p != '"') break;

        size_t len = p - start;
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
        args[count] = malloc(len + 1);
        if (args[count]) {
            memcpy(args[count], start, len);
            args[count][len] = '\0';
            count++;
        }
    }

    *out_args = args;
    return count;
}

/*
 * Handle a single ZAP message — route to KV commands.
 */
static void handle_message(int client_fd, const uint8_t *data, size_t len,
                           ZapScratch *scratch) {
    ZapHeader hdr;
    if (!zap_parse_header(data, len, &hdr)) {
        const char *err = "{\"error\":\"invalid ZAP message\"}";
        uint32_t resp_size;
        uint8_t *resp = zap_build_response(400, (const uint8_t *)err, strlen(err), &resp_size);
        if (resp) { send(client_fd, resp, resp_size, 0); free(resp); }
        return;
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
                snprintf(result_buf, ZAP_BUF_SIZE,
                         "{\"value\":\"%.*s\"}", (int)rlen, rval);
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
                        snprintf(result_buf, ZAP_BUF_SIZE,
                                 "{\"result\":\"%.*s\"}", (int)rlen, rval);
                        result = result_buf;
                    } else if (rtype == VALKEYMODULE_REPLY_INTEGER) {
                        long long ival = ValkeyModule_CallReplyInteger(reply);
                        snprintf(result_buf, ZAP_BUF_SIZE,
                                 "{\"result\":%lld}", ival);
                        result = result_buf;
                    } else if (rtype == VALKEYMODULE_REPLY_ERROR) {
                        size_t rlen;
                        const char *rval = ValkeyModule_CallReplyStringPtr(reply, &rlen);
                        snprintf(result_buf, ZAP_BUF_SIZE,
                                 "{\"error\":\"%.*s\"}", (int)rlen, rval);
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
                                snprintf(result_buf, ZAP_BUF_SIZE,
                                         "{\"result\":\"%.*s\"}", (int)rlen, rval);
                                result = result_buf;
                            } else if (rtype == VALKEYMODULE_REPLY_INTEGER) {
                                long long ival = ValkeyModule_CallReplyInteger(reply);
                                snprintf(result_buf, ZAP_BUF_SIZE,
                                         "{\"result\":%lld}", ival);
                                result = result_buf;
                            } else if (rtype == VALKEYMODULE_REPLY_ERROR) {
                                size_t rlen;
                                const char *rval = ValkeyModule_CallReplyStringPtr(reply, &rlen);
                                snprintf(result_buf, ZAP_BUF_SIZE,
                                         "{\"error\":\"%.*s\"}", (int)rlen, rval);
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

    /* Send ZAP response */
    uint32_t resp_size;
    uint8_t *resp = zap_build_response(status, (const uint8_t *)result,
                                        strlen(result), &resp_size);
    if (resp) {
        send(client_fd, resp, resp_size, 0);
        free(resp);
    }
}

/*
 * Listener thread — accepts ZAP connections.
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

        ssize_t n = recv(client_fd, scratch->recv_buf, ZAP_BUF_SIZE, 0);
        if (n > 0)
            handle_message(client_fd, scratch->recv_buf, (size_t)n, scratch);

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
