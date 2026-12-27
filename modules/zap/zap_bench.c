/*
 * zap_bench.c — Real end-to-end TCP loopback benchmark for modules/zap/zap_module.c.
 *
 * Benchmarks framed keepalive /set, /get, /del, /cmd, pipelined batches,
 * escaped 4 KiB payloads, and unframed legacy keepalive against zap_listener_thread.
 */
#define _POSIX_C_SOURCE 200809L

#include <arpa/inet.h>
#include <assert.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <pthread.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <time.h>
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

/* --- Minimal mock Valkey runtime with realistic context & string allocs --- */

typedef struct {
    char *data;
    size_t len;
} BenchStr;

typedef struct {
    int type;
    char *str;
    size_t len;
    long long integer;
} BenchReply;

static pthread_mutex_t bench_mu = PTHREAD_MUTEX_INITIALIZER;
static char bench_key[256];
static char bench_val[8192];
static size_t bench_val_len = 0;
static int bench_present = 0;
static unsigned long bench_ctx_allocs = 0;
static unsigned long bench_str_allocs = 0;

static void b_log(ValkeyModuleCtx *ctx, const char *level, const char *fmt, ...) {
    (void)ctx; (void)level; (void)fmt;
}

static const char *b_string_ptr_len(const ValkeyModuleString *s, size_t *len) {
    const BenchStr *ms = (const BenchStr *)s;
    if (len) *len = ms->len;
    return ms->data;
}

static ValkeyModuleString *b_create_string(ValkeyModuleCtx *ctx, const char *ptr, size_t len) {
    (void)ctx;
    bench_str_allocs++;
    BenchStr *ms = malloc(sizeof(*ms));
    ms->data = malloc(len + 1);
    memcpy(ms->data, ptr, len);
    ms->data[len] = '\0';
    ms->len = len;
    return (ValkeyModuleString *)ms;
}

static void b_free_string(ValkeyModuleCtx *ctx, ValkeyModuleString *s) {
    (void)ctx;
    BenchStr *ms = (BenchStr *)s;
    if (!ms) return;
    free(ms->data);
    free(ms);
}

/* Simulates Valkey's detached ThreadSafeContext cost (~1 KiB client struct init). */
static ValkeyModuleCtx *b_get_ts_ctx(ValkeyModuleBlockedClient *bc) {
    (void)bc;
    bench_ctx_allocs++;
    return (ValkeyModuleCtx *)calloc(1, 1024);
}

static void b_free_ts_ctx(ValkeyModuleCtx *ctx) {
    free(ctx);
}

static void b_ts_lock(ValkeyModuleCtx *ctx) {
    (void)ctx;
    pthread_mutex_lock(&bench_mu);
}

static void b_ts_unlock(ValkeyModuleCtx *ctx) {
    (void)ctx;
    pthread_mutex_unlock(&bench_mu);
}

static ValkeyModuleCallReply *b_call(ValkeyModuleCtx *ctx, const char *cmd, const char *fmt, ...) {
    (void)ctx;
    va_list ap;
    va_start(ap, fmt);
    BenchReply *rep = calloc(1, sizeof(*rep));
    if (strcmp(cmd, "SET") == 0) {
        BenchStr *k = (BenchStr *)va_arg(ap, ValkeyModuleString *);
        BenchStr *v = (BenchStr *)va_arg(ap, ValkeyModuleString *);
        size_t kl = k->len < sizeof(bench_key) - 1 ? k->len : sizeof(bench_key) - 1;
        memcpy(bench_key, k->data, kl);
        bench_key[kl] = '\0';
        size_t vl = v->len < sizeof(bench_val) - 1 ? v->len : sizeof(bench_val) - 1;
        memcpy(bench_val, v->data, vl);
        bench_val[vl] = '\0';
        bench_val_len = vl;
        bench_present = 1;
        rep->type = VALKEYMODULE_REPLY_STRING;
        rep->str = strdup("OK");
        rep->len = 2;
    } else if (strcmp(cmd, "GET") == 0) {
        BenchStr *k = (BenchStr *)va_arg(ap, ValkeyModuleString *);
        if (bench_present && strcmp(k->data, bench_key) == 0) {
            rep->type = VALKEYMODULE_REPLY_STRING;
            rep->str = malloc(bench_val_len + 1);
            memcpy(rep->str, bench_val, bench_val_len + 1);
            rep->len = bench_val_len;
        } else {
            rep->type = VALKEYMODULE_REPLY_NULL;
        }
    } else if (strcmp(cmd, "DEL") == 0) {
        BenchStr *k = (BenchStr *)va_arg(ap, ValkeyModuleString *);
        rep->type = VALKEYMODULE_REPLY_INTEGER;
        if (bench_present && strcmp(k->data, bench_key) == 0) {
            bench_present = 0;
            rep->integer = 1;
        } else {
            rep->integer = 0;
        }
    } else if (strcmp(cmd, "PING") == 0) {
        rep->type = VALKEYMODULE_REPLY_STRING;
        rep->str = strdup("PONG");
        rep->len = 4;
    } else {
        rep->type = VALKEYMODULE_REPLY_STRING;
        rep->str = strdup("OK");
        rep->len = 2;
    }
    va_end(ap);
    return (ValkeyModuleCallReply *)rep;
}

static int b_reply_type(ValkeyModuleCallReply *rep) { return ((BenchReply *)rep)->type; }
static const char *b_reply_str_ptr(ValkeyModuleCallReply *rep, size_t *len) {
    BenchReply *mr = (BenchReply *)rep;
    if (len) *len = mr->len;
    return mr->str;
}
static long long b_reply_int(ValkeyModuleCallReply *rep) { return ((BenchReply *)rep)->integer; }
static void b_free_reply(ValkeyModuleCallReply *rep) {
    BenchReply *mr = (BenchReply *)rep;
    if (!mr) return;
    free(mr->str);
    free(mr);
}
static void b_set_attribs(ValkeyModuleCtx *ctx, const char *name, int ver, int apiver) {
    (void)ctx; (void)name; (void)ver; (void)apiver;
}

static int b_get_api(const char *name, void *pp) {
    void **out = (void **)pp;
    if (strcmp(name, "ValkeyModule_SetModuleAttribs") == 0) { *out = (void *)b_set_attribs; return 0; }
    if (strcmp(name, "ValkeyModule_Log") == 0) { *out = (void *)b_log; return 0; }
    if (strcmp(name, "ValkeyModule_StringPtrLen") == 0) { *out = (void *)b_string_ptr_len; return 0; }
    if (strcmp(name, "ValkeyModule_CreateString") == 0) { *out = (void *)b_create_string; return 0; }
    if (strcmp(name, "ValkeyModule_FreeString") == 0) { *out = (void *)b_free_string; return 0; }
    if (strcmp(name, "ValkeyModule_GetThreadSafeContext") == 0) { *out = (void *)b_get_ts_ctx; return 0; }
    if (strcmp(name, "ValkeyModule_FreeThreadSafeContext") == 0) { *out = (void *)b_free_ts_ctx; return 0; }
    if (strcmp(name, "ValkeyModule_ThreadSafeContextLock") == 0) { *out = (void *)b_ts_lock; return 0; }
    if (strcmp(name, "ValkeyModule_ThreadSafeContextUnlock") == 0) { *out = (void *)b_ts_unlock; return 0; }
    if (strcmp(name, "ValkeyModule_Call") == 0) { *out = (void *)b_call; return 0; }
    if (strcmp(name, "ValkeyModule_CallReplyType") == 0) { *out = (void *)b_reply_type; return 0; }
    if (strcmp(name, "ValkeyModule_CallReplyStringPtr") == 0) { *out = (void *)b_reply_str_ptr; return 0; }
    if (strcmp(name, "ValkeyModule_CallReplyInteger") == 0) { *out = (void *)b_reply_int; return 0; }
    if (strcmp(name, "ValkeyModule_FreeCallReply") == 0) { *out = (void *)b_free_reply; return 0; }
    *out = NULL;
    return 0;
}

static uint64_t now_ns(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (uint64_t)ts.tv_sec * 1000000000ULL + (uint64_t)ts.tv_nsec;
}

static uint8_t *make_req(const char *path, const char *body, bool framed, uint32_t *out_len) {
    uint32_t path_len = (uint32_t)strlen(path);
    uint32_t body_len = (uint32_t)strlen(body);
    uint32_t data_start = ZAP_HEADER_SIZE + 24;
    uint32_t frame_total = (data_start + path_len + body_len + 7) & ~7U;
    uint32_t prefix = framed ? 4 : 0;
    uint8_t *buf = calloc(1, prefix + frame_total);
    assert(buf != NULL);
    if (framed) zap_write_u32be(buf, frame_total);
    uint8_t *f = buf + prefix;
    memcpy(f, ZAP_MAGIC, ZAP_MAGIC_LEN);
    zap_write_u16(f + 4, ZAP_VERSION);
    zap_write_u16(f + 6, ZAP_MSG_KV);
    zap_write_u32(f + 8, ZAP_HEADER_SIZE);
    zap_write_u32(f + 12, frame_total);
    uint32_t root = ZAP_HEADER_SIZE;
    zap_write_u32(f + root + ZAP_FIELD_PATH, data_start - (root + ZAP_FIELD_PATH));
    zap_write_u32(f + root + ZAP_FIELD_PATH + 4, path_len);
    zap_write_u32(f + root + ZAP_FIELD_BODY, (data_start + path_len) - (root + ZAP_FIELD_BODY));
    zap_write_u32(f + root + ZAP_FIELD_BODY + 4, body_len);
    memcpy(f + data_start, path, path_len);
    memcpy(f + data_start + path_len, body, body_len);
    *out_len = prefix + frame_total;
    return buf;
}

static int connect_local(int port) {
    int fd = socket(AF_INET, SOCK_STREAM, 0);
    assert(fd >= 0);
    int one = 1;
    setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof(one));
    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;
    addr.sin_port = htons((uint16_t)port);
    assert(inet_pton(AF_INET, "127.0.0.1", &addr.sin_addr) == 1);
    assert(connect(fd, (struct sockaddr *)&addr, sizeof(addr)) == 0);
    return fd;
}

static int read_resp_client(int fd, bool framed, uint8_t *buf, size_t cap) {
    if (framed) {
        uint8_t lp[4];
        if (read_exact(fd, lp, 4, false) != 1) return -1;
        uint32_t n = zap_read_u32be(lp);
        assert(n >= ZAP_HEADER_SIZE && n <= cap);
        if (read_exact(fd, buf, n, false) != 1) return -1;
        return (int)n;
    } else {
        if (read_exact(fd, buf, ZAP_HEADER_SIZE, false) != 1) return -1;
        uint32_t n = zap_read_u32(buf + 12);
        assert(n >= ZAP_HEADER_SIZE && n <= cap);
        if (n > ZAP_HEADER_SIZE) {
            if (read_exact(fd, buf + ZAP_HEADER_SIZE, n - ZAP_HEADER_SIZE, false) != 1) return -1;
        }
        return (int)n;
    }
}

static int pick_port(void) {
    int fd = socket(AF_INET, SOCK_STREAM, 0);
    assert(fd >= 0);
    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;
    inet_pton(AF_INET, "127.0.0.1", &addr.sin_addr);
    addr.sin_port = 0;
    assert(bind(fd, (struct sockaddr *)&addr, sizeof(addr)) == 0);
    socklen_t l = sizeof(addr);
    assert(getsockname(fd, (struct sockaddr *)&addr, &l) == 0);
    int p = ntohs(addr.sin_port);
    close(fd);
    return p;
}

int main(void) {
    void *fake_ctx_slots[1] = { (void *)b_get_api };
    ValkeyModuleCtx *fake_ctx = (ValkeyModuleCtx *)fake_ctx_slots;
    assert(ValkeyModule_Init(fake_ctx, "zap", 1, VALKEYMODULE_APIVER_1) == VALKEYMODULE_OK);

    int port = pick_port();
    char port_str[16];
    snprintf(port_str, sizeof(port_str), "%d", port);
    BenchStr a0 = { "BIND", 4 }, a1 = { "127.0.0.1", 9 }, a2 = { "PORT", 4 }, a3 = { port_str, strlen(port_str) };
    ValkeyModuleString *argv[4] = {
        (ValkeyModuleString *)&a0, (ValkeyModuleString *)&a1,
        (ValkeyModuleString *)&a2, (ValkeyModuleString *)&a3,
    };
    assert(ValkeyModule_OnLoad(fake_ctx, argv, 4) == VALKEYMODULE_OK);

    uint8_t *rbuf = malloc(16384);
    assert(rbuf != NULL);
    const size_t rbuf_cap = 16384;

    /* 1. Framed keepalive SET+GET (10,000 ops each) */
    {
        int fd = connect_local(port);
        uint32_t set_len, get_len;
        uint8_t *set_req = make_req("/set", "{\"key\":\"bench:key:1\",\"value\":\"hello-hanzo-kv-zap-value-0123456789\"}", true, &set_len);
        uint8_t *get_req = make_req("/get", "{\"key\":\"bench:key:1\"}", true, &get_len);

        /* Warmup */
        for (int i = 0; i < 200; i++) {
            assert(write_all(fd, set_req, set_len) == 0);
            assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);
            assert(write_all(fd, get_req, get_len) == 0);
            assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);
        }

        const int N = 10000;
        bench_ctx_allocs = 0;
        uint64_t t0 = now_ns();
        for (int i = 0; i < N; i++) {
            assert(write_all(fd, set_req, set_len) == 0);
            assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);
        }
        uint64_t t1 = now_ns();
        printf("ZAP_Framed_SET_Keepalive:      %8.1f ns/op  (%9.0f ops/s)  ctx_allocs=%lu\n",
               (double)(t1 - t0) / N, (double)N * 1e9 / (double)(t1 - t0), bench_ctx_allocs);

        bench_ctx_allocs = 0;
        uint64_t t2 = now_ns();
        for (int i = 0; i < N; i++) {
            assert(write_all(fd, get_req, get_len) == 0);
            assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);
        }
        uint64_t t3 = now_ns();
        printf("ZAP_Framed_GET_Keepalive:      %8.1f ns/op  (%9.0f ops/s)  ctx_allocs=%lu\n",
               (double)(t3 - t2) / N, (double)N * 1e9 / (double)(t3 - t2), bench_ctx_allocs);

        free(set_req);
        free(get_req);
        close(fd);
    }

    /* 2. Pipelined keepalive GET (batch=32, 32,000 total ops) */
    {
        int fd = connect_local(port);
        uint32_t get_len;
        uint8_t *get_req = make_req("/get", "{\"key\":\"bench:key:1\"}", true, &get_len);
        const int BATCH = 32;
        const int ROUNDS = 1000;
        uint8_t *batch_buf = malloc((size_t)get_len * BATCH);
        for (int i = 0; i < BATCH; i++) memcpy(batch_buf + i * get_len, get_req, get_len);

        /* Warmup */
        for (int r = 0; r < 20; r++) {
            assert(write_all(fd, batch_buf, (size_t)get_len * BATCH) == 0);
            for (int i = 0; i < BATCH; i++) assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);
        }

        bench_ctx_allocs = 0;
        uint64_t t0 = now_ns();
        for (int r = 0; r < ROUNDS; r++) {
            assert(write_all(fd, batch_buf, (size_t)get_len * BATCH) == 0);
            for (int i = 0; i < BATCH; i++) assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);
        }
        uint64_t t1 = now_ns();
        int total = BATCH * ROUNDS;
        printf("ZAP_Framed_GET_Pipeline32:     %8.1f ns/op  (%9.0f ops/s)  ctx_allocs=%lu\n",
               (double)(t1 - t0) / total, (double)total * 1e9 / (double)(t1 - t0), bench_ctx_allocs);

        free(batch_buf);
        free(get_req);
        close(fd);
    }

    /* 3. Framed /cmd with 4 args (5,000 ops) */
    {
        int fd = connect_local(port);
        uint32_t cmd_len;
        uint8_t *cmd_req = make_req("/cmd", "{\"cmd\":\"HSET\",\"args\":[\"user:1\",\"name\",\"alice\",\"role\"]}", true, &cmd_len);
        for (int i = 0; i < 100; i++) {
            assert(write_all(fd, cmd_req, cmd_len) == 0);
            assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);
        }
        const int N = 5000;
        bench_ctx_allocs = 0;
        uint64_t t0 = now_ns();
        for (int i = 0; i < N; i++) {
            assert(write_all(fd, cmd_req, cmd_len) == 0);
            assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);
        }
        uint64_t t1 = now_ns();
        printf("ZAP_Framed_CMD_4Args:          %8.1f ns/op  (%9.0f ops/s)  ctx_allocs=%lu\n",
               (double)(t1 - t0) / N, (double)N * 1e9 / (double)(t1 - t0), bench_ctx_allocs);
        free(cmd_req);
        close(fd);
    }

    /* 4. Large 4 KiB value SET+GET with escaping (4,000 ops) */
    {
        int fd = connect_local(port);
        char *big_body = malloc(5000);
        assert(big_body != NULL);
        size_t pos = 0;
        pos += (size_t)snprintf(big_body + pos, 5000 - pos, "{\"key\":\"big\",\"value\":\"");
        for (int i = 0; i < 100; i++) {
            pos += (size_t)snprintf(big_body + pos, 5000 - pos, "chunk-%03d-payload-\\\"quoted\\\"-line\\n1234", i);
        }
        snprintf(big_body + pos, 5000 - pos, "\"}");

        uint32_t set_len, get_len;
        uint8_t *set_req = make_req("/set", big_body, true, &set_len);
        uint8_t *get_req = make_req("/get", "{\"key\":\"big\"}", true, &get_len);
        free(big_body);
        assert(write_all(fd, set_req, set_len) == 0);
        assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);

        const int N = 4000;
        uint64_t t0 = now_ns();
        for (int i = 0; i < N; i++) {
            assert(write_all(fd, set_req, set_len) == 0);
            assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);
            assert(write_all(fd, get_req, get_len) == 0);
            assert(read_resp_client(fd, true, rbuf, rbuf_cap) > 0);
        }
        uint64_t t1 = now_ns();
        printf("ZAP_Framed_4KB_SET_GET_Pair:   %8.1f ns/op  (%9.0f ops/s)\n",
               (double)(t1 - t0) / N, (double)N * 1e9 / (double)(t1 - t0));
        free(set_req);
        free(get_req);
        close(fd);
    }

    /* 5. Unframed legacy keepalive GET (10,000 ops) */
    {
        int fd = connect_local(port);
        uint32_t get_len;
        uint8_t *get_req = make_req("/get", "{\"key\":\"bench:key:1\"}", false, &get_len);
        for (int i = 0; i < 100; i++) {
            assert(write_all(fd, get_req, get_len) == 0);
            assert(read_resp_client(fd, false, rbuf, rbuf_cap) > 0);
        }
        const int N = 10000;
        uint64_t t0 = now_ns();
        for (int i = 0; i < N; i++) {
            assert(write_all(fd, get_req, get_len) == 0);
            assert(read_resp_client(fd, false, rbuf, rbuf_cap) > 0);
        }
        uint64_t t1 = now_ns();
        printf("ZAP_Unframed_GET_Keepalive:    %8.1f ns/op  (%9.0f ops/s)\n",
               (double)(t1 - t0) / N, (double)N * 1e9 / (double)(t1 - t0));
        free(get_req);
        close(fd);
    }

    free(rbuf);
    assert(ValkeyModule_OnUnload(fake_ctx) == VALKEYMODULE_OK);
    return 0;
}
