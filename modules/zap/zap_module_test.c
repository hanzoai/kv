/*
 * zap_module_test.c — Unit & regression tests for modules/zap/zap_module.c.
 *
 * Verifies:
 *   1. zap_listener_thread + handle_message survive a 128 KiB musl-sized
 *      pthread stack without SIGSEGV (regression for Alpine/musl stack overflow).
 *   2. Every ValkeyModule_Call from the background listener thread holds the
 *      Valkey module GIL (ThreadSafeContextLock / ThreadSafeContextUnlock).
 *   3. Full ValkeyModule_OnLoad -> TCP ZAP /set, /get, /del, /cmd -> OnUnload
 *      lifecycle completes cleanly with zero leaks or UB.
 */
#define _POSIX_C_SOURCE 200809L

#include <arpa/inet.h>
#include <assert.h>
#include <netinet/in.h>
#include <pthread.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

#include "zap_module.c"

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

/* --- Mock ValkeyModule runtime --- */

typedef struct {
    char *data;
    size_t len;
} MockStr;

typedef struct {
    int type;
    char *str;
    size_t len;
    long long integer;
} MockReply;

static pthread_mutex_t mock_mu = PTHREAD_MUTEX_INITIALIZER;
static int mock_gil_held = 0;
static int mock_gil_locks = 0;
static int mock_gil_unlocks = 0;
static int mock_unlocked_calls = 0;
static char mock_kv_key[256];
static char mock_kv_val[256];
static int mock_kv_present = 0;

static void mock_log(ValkeyModuleCtx *ctx, const char *level, const char *fmt, ...) {
    (void)ctx; (void)level; (void)fmt;
}

static const char *mock_string_ptr_len(const ValkeyModuleString *s, size_t *len) {
    const MockStr *ms = (const MockStr *)s;
    if (len) *len = ms->len;
    return ms->data;
}

static ValkeyModuleString *mock_create_string(ValkeyModuleCtx *ctx, const char *ptr, size_t len) {
    (void)ctx;
    MockStr *ms = calloc(1, sizeof(*ms));
    assert(ms != NULL);
    ms->data = malloc(len + 1);
    assert(ms->data != NULL);
    memcpy(ms->data, ptr, len);
    ms->data[len] = '\0';
    ms->len = len;
    return (ValkeyModuleString *)ms;
}

static void mock_free_string(ValkeyModuleCtx *ctx, ValkeyModuleString *s) {
    (void)ctx;
    MockStr *ms = (MockStr *)s;
    if (!ms) return;
    free(ms->data);
    free(ms);
}

static ValkeyModuleCtx *mock_get_ts_ctx(ValkeyModuleBlockedClient *bc) {
    (void)bc;
    return (ValkeyModuleCtx *)calloc(1, sizeof(void *));
}

static void mock_free_ts_ctx(ValkeyModuleCtx *ctx) {
    free(ctx);
}

static void mock_ts_lock(ValkeyModuleCtx *ctx) {
    (void)ctx;
    pthread_mutex_lock(&mock_mu);
    assert(mock_gil_held == 0);
    mock_gil_held = 1;
    mock_gil_locks++;
}

static void mock_ts_unlock(ValkeyModuleCtx *ctx) {
    (void)ctx;
    assert(mock_gil_held == 1);
    mock_gil_held = 0;
    mock_gil_unlocks++;
    pthread_mutex_unlock(&mock_mu);
}

static ValkeyModuleCallReply *mock_call(ValkeyModuleCtx *ctx, const char *cmd, const char *fmt, ...) {
    (void)ctx;
    if (!mock_gil_held) {
        mock_unlocked_calls++;
    }
    va_list ap;
    va_start(ap, fmt);

    MockReply *rep = calloc(1, sizeof(*rep));
    assert(rep != NULL);

    if (strcmp(cmd, "SET") == 0) {
        MockStr *k = (MockStr *)va_arg(ap, ValkeyModuleString *);
        MockStr *v = (MockStr *)va_arg(ap, ValkeyModuleString *);
        snprintf(mock_kv_key, sizeof(mock_kv_key), "%s", k->data);
        snprintf(mock_kv_val, sizeof(mock_kv_val), "%s", v->data);
        mock_kv_present = 1;
        rep->type = VALKEYMODULE_REPLY_STRING;
        rep->str = strdup("OK");
        rep->len = 2;
    } else if (strcmp(cmd, "GET") == 0) {
        MockStr *k = (MockStr *)va_arg(ap, ValkeyModuleString *);
        if (mock_kv_present && strcmp(k->data, mock_kv_key) == 0) {
            rep->type = VALKEYMODULE_REPLY_STRING;
            rep->str = strdup(mock_kv_val);
            rep->len = strlen(mock_kv_val);
        } else {
            rep->type = VALKEYMODULE_REPLY_NULL;
        }
    } else if (strcmp(cmd, "DEL") == 0) {
        MockStr *k = (MockStr *)va_arg(ap, ValkeyModuleString *);
        rep->type = VALKEYMODULE_REPLY_INTEGER;
        if (mock_kv_present && strcmp(k->data, mock_kv_key) == 0) {
            mock_kv_present = 0;
            rep->integer = 1;
        } else {
            rep->integer = 0;
        }
    } else if (strcmp(cmd, "PING") == 0) {
        rep->type = VALKEYMODULE_REPLY_STRING;
        rep->str = strdup("PONG");
        rep->len = 4;
    } else {
        rep->type = VALKEYMODULE_REPLY_ERROR;
        rep->str = strdup("unknown command");
        rep->len = strlen(rep->str);
    }

    va_end(ap);
    return (ValkeyModuleCallReply *)rep;
}

static int mock_reply_type(ValkeyModuleCallReply *rep) {
    return ((MockReply *)rep)->type;
}

static const char *mock_reply_str_ptr(ValkeyModuleCallReply *rep, size_t *len) {
    MockReply *mr = (MockReply *)rep;
    if (len) *len = mr->len;
    return mr->str;
}

static long long mock_reply_int(ValkeyModuleCallReply *rep) {
    return ((MockReply *)rep)->integer;
}

static void mock_free_reply(ValkeyModuleCallReply *rep) {
    MockReply *mr = (MockReply *)rep;
    if (!mr) return;
    free(mr->str);
    free(mr);
}

static void mock_set_attribs(ValkeyModuleCtx *ctx, const char *name, int ver, int apiver) {
    (void)ctx; (void)name; (void)ver; (void)apiver;
}

static int mock_get_api(const char *name, void *pp) {
    void **out = (void **)pp;
    if (strcmp(name, "ValkeyModule_SetModuleAttribs") == 0) { *out = (void *)mock_set_attribs; return 0; }
    if (strcmp(name, "ValkeyModule_Log") == 0) { *out = (void *)mock_log; return 0; }
    if (strcmp(name, "ValkeyModule_StringPtrLen") == 0) { *out = (void *)mock_string_ptr_len; return 0; }
    if (strcmp(name, "ValkeyModule_CreateString") == 0) { *out = (void *)mock_create_string; return 0; }
    if (strcmp(name, "ValkeyModule_FreeString") == 0) { *out = (void *)mock_free_string; return 0; }
    if (strcmp(name, "ValkeyModule_GetThreadSafeContext") == 0) { *out = (void *)mock_get_ts_ctx; return 0; }
    if (strcmp(name, "ValkeyModule_FreeThreadSafeContext") == 0) { *out = (void *)mock_free_ts_ctx; return 0; }
    if (strcmp(name, "ValkeyModule_ThreadSafeContextLock") == 0) { *out = (void *)mock_ts_lock; return 0; }
    if (strcmp(name, "ValkeyModule_ThreadSafeContextUnlock") == 0) { *out = (void *)mock_ts_unlock; return 0; }
    if (strcmp(name, "ValkeyModule_Call") == 0) { *out = (void *)mock_call; return 0; }
    if (strcmp(name, "ValkeyModule_CallReplyType") == 0) { *out = (void *)mock_reply_type; return 0; }
    if (strcmp(name, "ValkeyModule_CallReplyStringPtr") == 0) { *out = (void *)mock_reply_str_ptr; return 0; }
    if (strcmp(name, "ValkeyModule_CallReplyInteger") == 0) { *out = (void *)mock_reply_int; return 0; }
    if (strcmp(name, "ValkeyModule_FreeCallReply") == 0) { *out = (void *)mock_free_reply; return 0; }
    *out = NULL;
    return 0;
}

/* Build a minimal ZAP request frame matching zap_protocol.h layout. */
static uint8_t *build_zap_request(const char *path, const char *body, uint32_t *out_len) {
    uint32_t path_len = (uint32_t)strlen(path);
    uint32_t body_len = (uint32_t)strlen(body);
    uint32_t data_start = ZAP_HEADER_SIZE + 24;
    uint32_t total = (data_start + path_len + body_len + 7) & ~7U;
    uint8_t *buf = calloc(1, total);
    assert(buf != NULL);

    memcpy(buf, ZAP_MAGIC, ZAP_MAGIC_LEN);
    zap_write_u16(buf + 4, ZAP_VERSION);
    zap_write_u16(buf + 6, ZAP_MSG_KV);
    zap_write_u32(buf + 8, ZAP_HEADER_SIZE);
    zap_write_u32(buf + 12, total);

    uint32_t root = ZAP_HEADER_SIZE;
    uint32_t path_field = root + ZAP_FIELD_PATH;
    uint32_t body_field = root + ZAP_FIELD_BODY;
    uint32_t path_abs = data_start;
    uint32_t body_abs = data_start + path_len;

    zap_write_u32(buf + path_field, path_abs - path_field);
    zap_write_u32(buf + path_field + 4, path_len);
    zap_write_u32(buf + body_field, body_abs - body_field);
    zap_write_u32(buf + body_field + 4, body_len);

    memcpy(buf + path_abs, path, path_len);
    memcpy(buf + body_abs, body, body_len);

    *out_len = total;
    return buf;
}

static void zap_roundtrip(int port, const char *path, const char *body,
                          uint32_t expect_status, const char *expect_substr) {
    int fd = socket(AF_INET, SOCK_STREAM, 0);
    assert(fd >= 0);

    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;
    addr.sin_port = htons((uint16_t)port);
    assert(inet_pton(AF_INET, "127.0.0.1", &addr.sin_addr) == 1);
    assert(connect(fd, (struct sockaddr *)&addr, sizeof(addr)) == 0);

    uint32_t req_len = 0;
    uint8_t *req = build_zap_request(path, body, &req_len);
    assert(send(fd, req, req_len, 0) == (ssize_t)req_len);
    free(req);

    uint8_t resp[4096];
    ssize_t n = recv(fd, resp, sizeof(resp), 0);
    close(fd);
    assert(n > ZAP_HEADER_SIZE);

    ZapHeader hdr;
    assert(zap_parse_header(resp, (size_t)n, &hdr));
    uint32_t status = zap_read_u32(resp + hdr.root_offset + ZAP_RESP_STATUS);
    uint32_t rbody_len = 0;
    const char *rbody = zap_read_text(resp, (size_t)n, hdr.root_offset, ZAP_RESP_BODY, &rbody_len);
    assert(status == expect_status);
    assert(rbody != NULL && rbody_len > 0);

    char out[1024];
    size_t copy = rbody_len < sizeof(out) - 1 ? rbody_len : sizeof(out) - 1;
    memcpy(out, rbody, copy);
    out[copy] = '\0';
    assert(strstr(out, expect_substr) != NULL);
}

static int pick_free_port(void) {
    int fd = socket(AF_INET, SOCK_STREAM, 0);
    assert(fd >= 0);
    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;
    assert(inet_pton(AF_INET, "127.0.0.1", &addr.sin_addr) == 1);
    addr.sin_port = 0;
    assert(bind(fd, (struct sockaddr *)&addr, sizeof(addr)) == 0);
    socklen_t len = sizeof(addr);
    assert(getsockname(fd, (struct sockaddr *)&addr, &len) == 0);
    int port = ntohs(addr.sin_port);
    close(fd);
    return port;
}

int main(void) {
    void *fake_ctx_slots[1] = { (void *)mock_get_api };
    ValkeyModuleCtx *fake_ctx = (ValkeyModuleCtx *)fake_ctx_slots;
    assert(ValkeyModule_Init(fake_ctx, "zap", 1, VALKEYMODULE_APIVER_1) == VALKEYMODULE_OK);

    /* Test 1: Run zap_listener_thread on a musl-sized 128 KiB stack and execute
     * full ZAP /set -> /get -> /cmd -> /del roundtrips. */
    int port1 = pick_free_port();
    zap_server_fd = socket(AF_INET, SOCK_STREAM, 0);
    assert(zap_server_fd >= 0);
    int opt = 1;
    setsockopt(zap_server_fd, SOL_SOCKET, SO_REUSEADDR, &opt, sizeof(opt));
    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;
    assert(inet_pton(AF_INET, "127.0.0.1", &addr.sin_addr) == 1);
    addr.sin_port = htons((uint16_t)port1);
    assert(bind(zap_server_fd, (struct sockaddr *)&addr, sizeof(addr)) == 0);
    assert(listen(zap_server_fd, 16) == 0);

    pthread_attr_t musl_attr;
    pthread_attr_init(&musl_attr);
    assert(pthread_attr_setstacksize(&musl_attr, 128 * 1024) == 0);
    zap_running = 1;
    assert(pthread_create(&zap_thread, &musl_attr, zap_listener_thread, NULL) == 0);
    pthread_attr_destroy(&musl_attr);
    zap_thread_started = 1;

    zap_roundtrip(port1, "/set", "{\"key\":\"hello\",\"value\":\"pure-pq\"}", 200, "\"status\":\"ok\"");
    zap_roundtrip(port1, "/get", "{\"key\":\"hello\"}", 200, "\"value\":\"pure-pq\"");
    zap_roundtrip(port1, "/cmd", "{\"cmd\":\"PING\"}", 200, "\"result\":\"PONG\"");
    zap_roundtrip(port1, "/del", "{\"key\":\"hello\"}", 200, "\"deleted\":1");
    zap_roundtrip(port1, "/get", "{\"key\":\"hello\"}", 404, "\"error\":\"not found\"");

    assert(ValkeyModule_OnUnload(fake_ctx) == VALKEYMODULE_OK);
    assert(mock_unlocked_calls == 0);
    assert(mock_gil_locks == 5);
    assert(mock_gil_unlocks == 5);
    assert(mock_gil_held == 0);

    /* Test 2: Full ValkeyModule_OnLoad -> TCP ZAP roundtrip -> ValkeyModule_OnUnload */
    int port2 = pick_free_port();
    char port_str[16];
    snprintf(port_str, sizeof(port_str), "%d", port2);
    MockStr a0 = { "BIND", 4 };
    MockStr a1 = { "127.0.0.1", 9 };
    MockStr a2 = { "PORT", 4 };
    MockStr a3 = { port_str, strlen(port_str) };
    ValkeyModuleString *argv[4] = {
        (ValkeyModuleString *)&a0,
        (ValkeyModuleString *)&a1,
        (ValkeyModuleString *)&a2,
        (ValkeyModuleString *)&a3,
    };
    assert(ValkeyModule_OnLoad(fake_ctx, argv, 4) == VALKEYMODULE_OK);
    zap_roundtrip(port2, "/set", "{\"key\":\"k2\",\"value\":\"v2\"}", 200, "\"status\":\"ok\"");
    zap_roundtrip(port2, "/get", "{\"key\":\"k2\"}", 200, "\"value\":\"v2\"");

    /* Test 3: Persistent keepalive connection with canonical 4-byte BE length-prefixed
     * framing, byte-by-byte fragmented delivery, and JSON escaping of quotes/backslashes/newlines. */
    {
        int fd = socket(AF_INET, SOCK_STREAM, 0);
        assert(fd >= 0);
        struct sockaddr_in ka;
        memset(&ka, 0, sizeof(ka));
        ka.sin_family = AF_INET;
        ka.sin_port = htons((uint16_t)port2);
        assert(inet_pton(AF_INET, "127.0.0.1", &ka.sin_addr) == 1);
        assert(connect(fd, (struct sockaddr *)&ka, sizeof(ka)) == 0);

        /* Request 1 on keepalive: framed /set with escaped value, sent 1 byte at a time */
        uint32_t req1_len = 0;
        uint8_t *req1 = build_zap_request("/set", "{\"key\":\"esc\",\"value\":\"a\\\"b\\\\c\\nd\"}", &req1_len);
        uint8_t lp1[4];
        zap_write_u32be(lp1, req1_len);
        for (size_t i = 0; i < 4; i++) assert(send(fd, lp1 + i, 1, 0) == 1);
        for (uint32_t i = 0; i < req1_len; i++) assert(send(fd, req1 + i, 1, 0) == 1);
        free(req1);

        uint8_t rlp[4];
        assert(read_exact(fd, rlp, 4, false) == 1);
        uint32_t rlen = zap_read_u32be(rlp);
        assert(rlen > ZAP_HEADER_SIZE && rlen < 4096);
        uint8_t rbuf[4096];
        assert(read_exact(fd, rbuf, rlen, false) == 1);
        ZapHeader rhdr;
        assert(zap_parse_header(rbuf, rlen, &rhdr));
        assert(zap_read_u32(rbuf + rhdr.root_offset + ZAP_RESP_STATUS) == 200);

        /* Request 2 on SAME connection: framed /get verifying escaped JSON roundtrip */
        uint32_t req2_len = 0;
        uint8_t *req2 = build_zap_request("/get", "{\"key\":\"esc\"}", &req2_len);
        uint8_t lp2[4];
        zap_write_u32be(lp2, req2_len);
        assert(write_all(fd, lp2, 4) == 0);
        assert(write_all(fd, req2, req2_len) == 0);
        free(req2);

        assert(read_exact(fd, rlp, 4, false) == 1);
        rlen = zap_read_u32be(rlp);
        assert(rlen > ZAP_HEADER_SIZE && rlen < 4096);
        assert(read_exact(fd, rbuf, rlen, false) == 1);
        assert(zap_parse_header(rbuf, rlen, &rhdr));
        assert(zap_read_u32(rbuf + rhdr.root_offset + ZAP_RESP_STATUS) == 200);
        uint32_t rbody_len = 0;
        const char *rbody = zap_read_text(rbuf, rlen, rhdr.root_offset, ZAP_RESP_BODY, &rbody_len);
        assert(rbody != NULL && rbody_len > 0);
        char out[512];
        size_t copy = rbody_len < sizeof(out) - 1 ? rbody_len : sizeof(out) - 1;
        memcpy(out, rbody, copy);
        out[copy] = '\0';
        assert(strcmp(out, "{\"value\":\"a\\\"b\\\\c\\nd\"}") == 0);

        /* Request 3 & 4 pipelined in a SINGLE send() on the SAME keepalive connection */
        uint32_t p1_len = 0, p2_len = 0;
        uint8_t *p1 = build_zap_request("/set", "{\"key\":\"pipe\",\"value\":\"ok\"}", &p1_len);
        uint8_t *p2 = build_zap_request("/get", "{\"key\":\"pipe\"}", &p2_len);
        uint8_t *batch = malloc(4 + p1_len + 4 + p2_len);
        assert(batch != NULL);
        zap_write_u32be(batch, p1_len);
        memcpy(batch + 4, p1, p1_len);
        zap_write_u32be(batch + 4 + p1_len, p2_len);
        memcpy(batch + 4 + p1_len + 4, p2, p2_len);
        assert(write_all(fd, batch, 4 + p1_len + 4 + p2_len) == 0);
        free(batch);
        free(p1);
        free(p2);

        /* Read both pipelined responses */
        assert(read_exact(fd, rlp, 4, false) == 1);
        rlen = zap_read_u32be(rlp);
        assert(rlen > ZAP_HEADER_SIZE && rlen < 4096);
        assert(read_exact(fd, rbuf, rlen, false) == 1);
        assert(zap_parse_header(rbuf, rlen, &rhdr));
        assert(zap_read_u32(rbuf + rhdr.root_offset + ZAP_RESP_STATUS) == 200);

        assert(read_exact(fd, rlp, 4, false) == 1);
        rlen = zap_read_u32be(rlp);
        assert(rlen > ZAP_HEADER_SIZE && rlen < 4096);
        assert(read_exact(fd, rbuf, rlen, false) == 1);
        assert(zap_parse_header(rbuf, rlen, &rhdr));
        assert(zap_read_u32(rbuf + rhdr.root_offset + ZAP_RESP_STATUS) == 200);
        rbody = zap_read_text(rbuf, rlen, rhdr.root_offset, ZAP_RESP_BODY, &rbody_len);
        assert(rbody != NULL && rbody_len == strlen("{\"value\":\"ok\"}"));
        assert(memcmp(rbody, "{\"value\":\"ok\"}", rbody_len) == 0);

        close(fd);
    }

    assert(ValkeyModule_OnUnload(fake_ctx) == VALKEYMODULE_OK);

    assert(mock_unlocked_calls == 0);
    assert(mock_gil_locks == 11);
    assert(mock_gil_unlocks == 11);
    assert(mock_gil_held == 0);

    printf("PASS: zap_module_test (128 KiB musl stack + keepalive + pipelining + BE framing + JSON escaping + GIL locking)\n");
    return 0;
}
