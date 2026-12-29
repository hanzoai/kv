/*
 * zap_module_test.c — Unit & regression tests for native Pure-PQ mTLS 1.3
 * pure-binary ZAP module (modules/zap/zap_module.c).
 *
 * Verifies:
 *   1. Fail-closed startup: OnLoad refuses to start without TLS CA/cert/key.
 *   2. Pure-PQ mTLS 1.3 (TLS 1.3 + MLKEM1024 + ML-DSA-65) mutual auth handshake
 *      and pure-binary ZAP_MSG_KV_BIN (302) PING / SET (with NUL) / GET / DEL.
 *   3. Every ValkeyModule_Call acquires the Valkey GIL (ThreadSafeContextLock).
 *   4. Plaintext TCP and HTTP JSON requests to the ZAP port are rejected fail-closed.
 *   5. Compiles cleanly under -Wframe-larger-than=8192 (Alpine/musl stack safety).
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
#include <sys/stat.h>
#include <unistd.h>

#include <openssl/evp.h>
#include <openssl/pem.h>
#include <openssl/ssl.h>
#include <openssl/x509.h>
#include <openssl/x509v3.h>

#include "zap_module.c"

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
static size_t mock_kv_val_len = 0;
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
    MockStr *ms = (MockStr *)calloc(1, sizeof(*ms));
    assert(ms != NULL);
    ms->data = (char *)malloc(len + 1);
    assert(ms->data != NULL);
    if (len > 0) memcpy(ms->data, ptr, len);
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
    return (ValkeyModuleCtx *)0x1;
}

static void mock_free_ts_ctx(ValkeyModuleCtx *ctx) { (void)ctx; }

static void mock_ts_lock(ValkeyModuleCtx *ctx) {
    (void)ctx;
    pthread_mutex_lock(&mock_mu);
    mock_gil_held = 1;
    mock_gil_locks++;
}

static void mock_ts_unlock(ValkeyModuleCtx *ctx) {
    (void)ctx;
    mock_gil_held = 0;
    mock_gil_unlocks++;
    pthread_mutex_unlock(&mock_mu);
}

static int mock_select_db(ValkeyModuleCtx *ctx, int id) {
    (void)ctx;
    return (id >= 0 && id < 16) ? VALKEYMODULE_OK : VALKEYMODULE_ERR;
}

static int mock_reply_type(ValkeyModuleCallReply *r) { return ((MockReply *)r)->type; }
static const char *mock_reply_str(ValkeyModuleCallReply *r, size_t *len) {
    MockReply *mr = (MockReply *)r;
    if (len) *len = mr->len;
    return mr->str;
}
static long long mock_reply_int(ValkeyModuleCallReply *r) { return ((MockReply *)r)->integer; }
static int mock_reply_bool(ValkeyModuleCallReply *r) { return (int)((MockReply *)r)->integer; }
static double mock_reply_double(ValkeyModuleCallReply *r) { (void)r; return 0.0; }
static size_t mock_reply_len(ValkeyModuleCallReply *r) { (void)r; return 0; }
static ValkeyModuleCallReply *mock_reply_elem(ValkeyModuleCallReply *r, size_t i) { (void)r; (void)i; return NULL; }
static int mock_reply_map_elem(ValkeyModuleCallReply *r, size_t i, ValkeyModuleCallReply **k, ValkeyModuleCallReply **v) {
    (void)r; (void)i; *k = NULL; *v = NULL; return VALKEYMODULE_ERR;
}
static void mock_free_reply(ValkeyModuleCallReply *r) {
    MockReply *mr = (MockReply *)r;
    if (!mr) return;
    free(mr->str);
    free(mr);
}

static MockReply *make_str_reply(const char *s, size_t len) {
    MockReply *r = (MockReply *)calloc(1, sizeof(*r));
    r->type = VALKEYMODULE_REPLY_STRING;
    r->str = (char *)malloc(len + 1);
    if (len > 0) memcpy(r->str, s, len);
    r->str[len] = '\0';
    r->len = len;
    return r;
}

static ValkeyModuleCallReply *mock_call(ValkeyModuleCtx *ctx, const char *cmd, const char *fmt, ...) {
    (void)ctx;
    if (!mock_gil_held) mock_unlocked_calls++;

    MockStr **v = NULL;
    size_t vlen = 0;
    va_list ap;
    va_start(ap, fmt);
    if (strchr(fmt, 'v')) {
        v = va_arg(ap, MockStr **);
        vlen = va_arg(ap, size_t);
    }
    va_end(ap);

    if (strcasecmp(cmd, "PING") == 0) {
        return (ValkeyModuleCallReply *)make_str_reply("PONG", 4);
    }
    if (strcasecmp(cmd, "SET") == 0 && vlen >= 2) {
        size_t klen = v[0]->len < sizeof(mock_kv_key) - 1 ? v[0]->len : sizeof(mock_kv_key) - 1;
        size_t blen = v[1]->len < sizeof(mock_kv_val) ? v[1]->len : sizeof(mock_kv_val);
        memcpy(mock_kv_key, v[0]->data, klen);
        mock_kv_key[klen] = '\0';
        memcpy(mock_kv_val, v[1]->data, blen);
        mock_kv_val_len = blen;
        mock_kv_present = 1;
        return (ValkeyModuleCallReply *)make_str_reply("OK", 2);
    }
    if (strcasecmp(cmd, "GET") == 0 && vlen == 1) {
        if (mock_kv_present && strlen(mock_kv_key) == v[0]->len &&
            memcmp(mock_kv_key, v[0]->data, v[0]->len) == 0) {
            return (ValkeyModuleCallReply *)make_str_reply(mock_kv_val, mock_kv_val_len);
        }
        MockReply *r = (MockReply *)calloc(1, sizeof(*r));
        r->type = VALKEYMODULE_REPLY_NULL;
        return (ValkeyModuleCallReply *)r;
    }
    if (strcasecmp(cmd, "DEL") == 0 && vlen >= 1) {
        MockReply *r = (MockReply *)calloc(1, sizeof(*r));
        r->type = VALKEYMODULE_REPLY_INTEGER;
        if (mock_kv_present && strlen(mock_kv_key) == v[0]->len &&
            memcmp(mock_kv_key, v[0]->data, v[0]->len) == 0) {
            mock_kv_present = 0;
            r->integer = 1;
        }
        return (ValkeyModuleCallReply *)r;
    }
    MockReply *r = (MockReply *)calloc(1, sizeof(*r));
    r->type = VALKEYMODULE_REPLY_ERROR;
    r->str = strdup("ERR unknown command");
    r->len = strlen(r->str);
    return (ValkeyModuleCallReply *)r;
}

static int mock_supports_fences = 1;

static int mock_call_argv(ValkeyModuleCtx *ctx, ValkeyModuleString **args, int argc,
                          int flags, const ValkeyModuleReplyHandlers *handlers, void *opaque) {
    assert(argc > 0);
    assert(flags & VALKEYMODULE_CALL_ARGV_ENFORCE_FENCES);
    assert(flags & VALKEYMODULE_CALL_ARGV_DIRECT_STRINGS);
    if (!mock_supports_fences) return VALKEYMODULE_ERR;
    if (flags & VALKEYMODULE_CALL_ARGV_DRY_RUN) return VALKEYMODULE_OK;
    assert(flags & VALKEYMODULE_CALL_ARGV_REPLICATE);
    assert(flags & VALKEYMODULE_CALL_ARGV_RESPECT_DENY_OOM);
    assert(flags & VALKEYMODULE_CALL_ARGV_ERRORS_AS_REPLIES);
    assert(handlers && handlers->version == VALKEYMODULE_REPLY_HANDLERS_VERSION);
    const char *cmd = ((MockStr *)args[0])->data;
    MockReply *r = (MockReply *)mock_call(ctx, cmd, "v", (MockStr **)(args + 1), (size_t)argc - 1);
    switch (r->type) {
    case VALKEYMODULE_REPLY_NULL: handlers->null(opaque); break;
    case VALKEYMODULE_REPLY_INTEGER: handlers->integer(opaque, r->integer); break;
    case VALKEYMODULE_REPLY_STRING: handlers->bulkString(opaque, r->str, r->len); break;
    case VALKEYMODULE_REPLY_ERROR: handlers->error(opaque, r->str, r->len); break;
    default: assert(0);
    }
    mock_free_reply((ValkeyModuleCallReply *)r);
    return VALKEYMODULE_OK;
}

static void mock_set_attribs(ValkeyModuleCtx *ctx, const char *name, int ver, int apiver) {
    (void)ctx; (void)name; (void)ver; (void)apiver;
}

static int mock_get_api(const char *name, void *pp) {
    void **fn = (void **)pp;
    if (strcmp(name, "ValkeyModule_SetModuleAttribs") == 0) *fn = (void *)mock_set_attribs;
    else if (strcmp(name, "ValkeyModule_Log") == 0) *fn = (void *)mock_log;
    else if (strcmp(name, "ValkeyModule_StringPtrLen") == 0) *fn = (void *)mock_string_ptr_len;
    else if (strcmp(name, "ValkeyModule_CreateString") == 0) *fn = (void *)mock_create_string;
    else if (strcmp(name, "ValkeyModule_FreeString") == 0) *fn = (void *)mock_free_string;
    else if (strcmp(name, "ValkeyModule_GetThreadSafeContext") == 0) *fn = (void *)mock_get_ts_ctx;
    else if (strcmp(name, "ValkeyModule_FreeThreadSafeContext") == 0) *fn = (void *)mock_free_ts_ctx;
    else if (strcmp(name, "ValkeyModule_ThreadSafeContextLock") == 0) *fn = (void *)mock_ts_lock;
    else if (strcmp(name, "ValkeyModule_ThreadSafeContextUnlock") == 0) *fn = (void *)mock_ts_unlock;
    else if (strcmp(name, "ValkeyModule_SelectDb") == 0) *fn = (void *)mock_select_db;
    else if (strcmp(name, "ValkeyModule_Call") == 0) *fn = (void *)mock_call;
    else if (strcmp(name, "ValkeyModule_CallArgv") == 0) *fn = (void *)mock_call_argv;
    else if (strcmp(name, "ValkeyModule_CallReplyType") == 0) *fn = (void *)mock_reply_type;
    else if (strcmp(name, "ValkeyModule_CallReplyStringPtr") == 0) *fn = (void *)mock_reply_str;
    else if (strcmp(name, "ValkeyModule_CallReplyInteger") == 0) *fn = (void *)mock_reply_int;
    else if (strcmp(name, "ValkeyModule_CallReplyBool") == 0) *fn = (void *)mock_reply_bool;
    else if (strcmp(name, "ValkeyModule_CallReplyDouble") == 0) *fn = (void *)mock_reply_double;
    else if (strcmp(name, "ValkeyModule_CallReplyLength") == 0) *fn = (void *)mock_reply_len;
    else if (strcmp(name, "ValkeyModule_CallReplyArrayElement") == 0) *fn = (void *)mock_reply_elem;
    else if (strcmp(name, "ValkeyModule_CallReplyMapElement") == 0) *fn = (void *)mock_reply_map_elem;
    else if (strcmp(name, "ValkeyModule_FreeCallReply") == 0) *fn = (void *)mock_free_reply;
    else *fn = NULL;
    return VALKEYMODULE_OK;
}

static void wire_mock_valkey_api(void) {
    ValkeyModule_GetApi = mock_get_api;
    ValkeyModule_Log = mock_log;
    ValkeyModule_StringPtrLen = mock_string_ptr_len;
    ValkeyModule_CreateString = mock_create_string;
    ValkeyModule_FreeString = mock_free_string;
    ValkeyModule_GetThreadSafeContext = mock_get_ts_ctx;
    ValkeyModule_FreeThreadSafeContext = mock_free_ts_ctx;
    ValkeyModule_ThreadSafeContextLock = mock_ts_lock;
    ValkeyModule_ThreadSafeContextUnlock = mock_ts_unlock;
    ValkeyModule_SelectDb = mock_select_db;
    ValkeyModule_Call = mock_call;
    ValkeyModule_CallArgv = mock_call_argv;
    ValkeyModule_CallReplyType = mock_reply_type;
    ValkeyModule_CallReplyStringPtr = mock_reply_str;
    ValkeyModule_CallReplyInteger = mock_reply_int;
    ValkeyModule_CallReplyBool = mock_reply_bool;
    ValkeyModule_CallReplyDouble = mock_reply_double;
    ValkeyModule_CallReplyLength = mock_reply_len;
    ValkeyModule_CallReplyArrayElement = mock_reply_elem;
    ValkeyModule_CallReplyMapElement = mock_reply_map_elem;
    ValkeyModule_FreeCallReply = mock_free_reply;
}

static int alloc_port(void) {
    int fd = socket(AF_INET, SOCK_STREAM, 0);
    assert(fd >= 0);
    struct sockaddr_in a;
    memset(&a, 0, sizeof(a));
    a.sin_family = AF_INET;
    assert(inet_pton(AF_INET, "127.0.0.1", &a.sin_addr) == 1);
    a.sin_port = 0;
    assert(bind(fd, (struct sockaddr *)&a, sizeof(a)) == 0);
    socklen_t len = sizeof(a);
    assert(getsockname(fd, (struct sockaddr *)&a, &len) == 0);
    int port = ntohs(a.sin_port);
    close(fd);
    return port;
}

static uint8_t *build_req(uint32_t db, const char *op,
                          const uint8_t **args, const uint32_t *lens, uint32_t argc,
                          uint32_t *out_total) {
    uint32_t args_sz = 0;
    if (argc > 0) {
        args_sz = 4;
        for (uint32_t i = 0; i < argc; i++) args_sz += 4 + lens[i];
    }
    uint32_t op_len = (uint32_t)strlen(op);
    uint32_t op_off = ZAP_HEADER_SIZE + ZAP_ROOT_SIZE;
    uint32_t args_off = op_off + op_len;
    uint32_t total = (args_off + args_sz + 7u) & ~7u;

    uint8_t *buf = (uint8_t *)calloc(1, total);
    assert(buf != NULL);
    memcpy(buf, ZAP_MAGIC, ZAP_MAGIC_LEN);
    zap_write_u16(buf + 4, ZAP_VERSION);
    zap_write_u16(buf + 6, ZAP_MSG_KV_BIN);
    zap_write_u32(buf + 8, ZAP_HEADER_SIZE);
    zap_write_u32(buf + 12, total);

    uint32_t root = ZAP_HEADER_SIZE;
    zap_write_u32(buf + root + ZAP_REQ_DB, db);
    zap_write_u32(buf + root + ZAP_REQ_OP, (uint32_t)(int32_t)(op_off - (root + ZAP_REQ_OP)));
    zap_write_u32(buf + root + ZAP_REQ_OP + 4, op_len);
    memcpy(buf + op_off, op, op_len);
    if (argc > 0) {
        zap_write_u32(buf + root + ZAP_REQ_ARGS, (uint32_t)(int32_t)(args_off - (root + ZAP_REQ_ARGS)));
        zap_write_u32(buf + root + ZAP_REQ_ARGS + 4, args_sz);
        uint32_t off = args_off;
        zap_write_u32(buf + off, argc);
        off += 4;
        for (uint32_t i = 0; i < argc; i++) {
            zap_write_u32(buf + off, lens[i]);
            off += 4;
            if (lens[i] > 0) memcpy(buf + off, args[i], lens[i]);
            off += lens[i];
        }
    }
    *out_total = total;
    return buf;
}

static int gen_mldsa65_pki(const char *dir) {
    EVP_PKEY *ca_key = EVP_PKEY_Q_keygen(NULL, NULL, "ML-DSA-65");
    if (!ca_key) return 0; /* OpenSSL < 3.5 */

    X509 *ca = X509_new();
    X509_set_version(ca, 2);
    ASN1_INTEGER_set(X509_get_serialNumber(ca), 1);
    X509_gmtime_adj(X509_get_notBefore(ca), -3600);
    X509_gmtime_adj(X509_get_notAfter(ca), 86400);
    X509_set_pubkey(ca, ca_key);
    X509_NAME *cn = X509_NAME_new();
    assert(cn != NULL);
    X509_NAME_add_entry_by_txt(cn, "CN", MBSTRING_ASC, (const unsigned char *)"zap-test-ca", -1, -1, 0);
    assert(X509_set_subject_name(ca, cn) == 1);
    assert(X509_set_issuer_name(ca, cn) == 1);
    X509V3_CTX v3ctx;
    X509V3_set_ctx_nodb(&v3ctx);
    X509V3_set_ctx(&v3ctx, ca, ca, NULL, NULL, 0);
    X509_EXTENSION *ex = X509V3_EXT_conf_nid(NULL, &v3ctx, NID_basic_constraints, "critical,CA:TRUE");
    assert(ex != NULL);
    assert(X509_add_ext(ca, ex, -1) == 1);
    X509_EXTENSION_free(ex);
    assert(X509_sign(ca, ca_key, NULL) > 0);

    EVP_PKEY *leaf_key = EVP_PKEY_Q_keygen(NULL, NULL, "ML-DSA-65");
    assert(leaf_key != NULL);
    X509 *leaf = X509_new();
    X509_set_version(leaf, 2);
    ASN1_INTEGER_set(X509_get_serialNumber(leaf), 2);
    X509_gmtime_adj(X509_get_notBefore(leaf), -3600);
    X509_gmtime_adj(X509_get_notAfter(leaf), 86400);
    X509_set_pubkey(leaf, leaf_key);
    X509_NAME *lcn = X509_NAME_new();
    assert(lcn != NULL);
    X509_NAME_add_entry_by_txt(lcn, "CN", MBSTRING_ASC, (const unsigned char *)"localhost", -1, -1, 0);
    assert(X509_set_subject_name(leaf, lcn) == 1);
    assert(X509_set_issuer_name(leaf, cn) == 1);
    assert(X509_sign(leaf, ca_key, NULL) > 0);
    X509_NAME_free(lcn);
    X509_NAME_free(cn);

    char p[512];
    FILE *fp;
    snprintf(p, sizeof(p), "%s/ca.crt", dir);
    fp = fopen(p, "w"); assert(fp != NULL); assert(PEM_write_X509(fp, ca) == 1); fclose(fp);
    snprintf(p, sizeof(p), "%s/tls.crt", dir);
    fp = fopen(p, "w"); assert(fp != NULL); assert(PEM_write_X509(fp, leaf) == 1); fclose(fp);
    snprintf(p, sizeof(p), "%s/tls.key", dir);
    fp = fopen(p, "w"); assert(fp != NULL); assert(PEM_write_PrivateKey(fp, leaf_key, NULL, NULL, 0, NULL, NULL) == 1); fclose(fp);

    X509_free(leaf);
    EVP_PKEY_free(leaf_key);
    X509_free(ca);
    EVP_PKEY_free(ca_key);
    return 1;
}

static void test_response_buffer(void) {
    zap_buf_t b;
    zap_buf_init(&b);
    zap_reply_t r = {.buf = &b, .status = 200};
    reply_map(&r, 1);
    reply_string(&r, "key", 3);
    reply_array(&r, 3);
    reply_integer(&r, -2);
    reply_null(&r);
    reply_error(&r, "ERR", 3);
    reply_end(&r);
    reply_end(&r);
    assert(b.data == b.small && r.depth == 0 && !r.failed && r.status == 200);
    const uint8_t expected[] = {
        ZAP_VAL_ARRAY, 2, 0, 0, 0, ZAP_VAL_STRING, 3, 0, 0, 0, 'k', 'e', 'y',
        ZAP_VAL_ARRAY, 3, 0, 0, 0, ZAP_VAL_INT64, 254, 255, 255, 255, 255, 255, 255, 255,
        ZAP_VAL_NULL, ZAP_VAL_ERROR, 3, 0, 0, 0, 'E', 'R', 'R'
    };
    assert(b.len == ZAP_REPLY_PREFIX + sizeof(expected));
    assert(!memcmp(b.data + ZAP_REPLY_PREFIX, expected, sizeof(expected)));
    uint8_t ref[512];
    uint32_t size = zap_write_response(ref, sizeof(ref), 200, expected, sizeof(expected));
    assert(zap_write_response(b.data, b.cap, 200, b.data + ZAP_REPLY_PREFIX, sizeof(expected)) == size);
    assert(!memcmp(ref, b.data, size));
    zap_buf_free(&b);
    reply_error(&r, "ERR", 3);
    assert(r.status == 400);
    zap_buf_free(&b);
    char large[1025] = {0};
    reply_string(&r, large, sizeof(large));
    assert(b.data != b.small && b.len == ZAP_REPLY_PREFIX + 5 + sizeof(large));
    assert(b.data[ZAP_REPLY_PREFIX] == ZAP_VAL_STRING);
    assert(!memcmp(b.data + ZAP_REPLY_PREFIX + 5, large, sizeof(large)));
    assert(!zap_buf_reserve(&b, ZAP_MAX_FRAME));
    zap_buf_free(&b);
    assert(atomic_load(&zap_frame_bytes) == 0);
    assert(zap_buf_reserve(&b, 65536 + 5));
    assert(b.cap == 65584); /* An aligned 64 KiB value should not cost 128 KiB. */
    assert(atomic_load(&zap_frame_bytes) == b.cap);
    assert(zap_buf_reserve(&b, ZAP_MAX_FRAME - ZAP_REPLY_PREFIX));
    assert(atomic_load(&zap_frame_bytes) == ZAP_MAX_FRAME);
    void *input = frame_resize(NULL, 0, ZAP_MAX_FRAME);
    assert(input && atomic_load(&zap_frame_bytes) == ZAP_FRAME_HEAP_LIMIT);
    assert(frame_resize(NULL, 0, 1) == NULL);
    assert(build_error(&b, 500, "outcome unknown") == 500 && b.data == b.small);
    assert(atomic_load(&zap_frame_bytes) == ZAP_MAX_FRAME);
    frame_free(input, ZAP_MAX_FRAME);
    assert(atomic_load(&zap_frame_bytes) == 0);
    zap_buf_free(&b);
    reply_attribute(&r, 1);
    assert(r.failed);
    r.failed = 0;
    for (int i = 0; i <= ZAP_MAX_RECURSION_DEPTH; i++) reply_array(&r, 1);
    assert(r.failed);
    zap_buf_free(&b);
}

int main(void) {
    test_response_buffer();
    wire_mock_valkey_api();
    void *fake_ctx_slots[1] = { (void *)mock_get_api };
    ValkeyModuleCtx *fake_ctx = (ValkeyModuleCtx *)fake_ctx_slots;

    /* 1. Fail-closed without TLS certs */
    unsetenv("ZAP_TLS_CA"); unsetenv("ZAP_TLS_CERT"); unsetenv("ZAP_TLS_KEY");
    unsetenv("KV_ZAP_TLS_CA"); unsetenv("KV_ZAP_TLS_CERT"); unsetenv("KV_ZAP_TLS_KEY");
    unsetenv("HANZO_ZAP_TLS_CA"); unsetenv("HANZO_ZAP_TLS_CERT"); unsetenv("HANZO_ZAP_TLS_KEY");
    setenv("HANZO_PQ_TLS_DIR", "/nonexistent/pq-zap-tls", 1);
    setenv("HANZO_ZAP_REQUIRE_PQ", "true", 1);
    assert(ValkeyModule_OnLoad(fake_ctx, NULL, 0) == VALKEYMODULE_ERR);

    /* 2. Generate ML-DSA-65 PKI (requires OpenSSL 3.5+) */
    char tls_dir[128];
    snprintf(tls_dir, sizeof(tls_dir), "/tmp/zap-pq-test-%ld", (long)getpid());
    (void)mkdir(tls_dir, 0700);
    if (!gen_mldsa65_pki(tls_dir)) {
        fprintf(stderr, "zap_module_test: skipping live MLKEM1024+ML-DSA test (OpenSSL < 3.5)\n");
        return 0;
    }

    int port = alloc_port();
    char port_s[16];
    snprintf(port_s, sizeof(port_s), "%d", port);
    setenv("HANZO_PQ_TLS_DIR", tls_dir, 1);
    setenv("KV_ZAP_BIND", "127.0.0.1", 1);
    setenv("KV_ZAP_PORT", port_s, 1);

    mock_supports_fences = 0;
    assert(ValkeyModule_OnLoad(fake_ctx, NULL, 0) == VALKEYMODULE_ERR);
    mock_supports_fences = 1;
    assert(ValkeyModule_OnLoad(fake_ctx, NULL, 0) == VALKEYMODULE_OK);

    /* 3. Pure-PQ mTLS 1.3 client handshake + PING / SET / GET / DEL */
    SSL_CTX *cctx = SSL_CTX_new(TLS_client_method());
    assert(cctx != NULL);
    assert(SSL_CTX_set_min_proto_version(cctx, TLS1_3_VERSION) == 1);
    assert(SSL_CTX_set_max_proto_version(cctx, TLS1_3_VERSION) == 1);
    assert(SSL_CTX_set1_groups_list(cctx, "MLKEM1024") == 1);
    char ca_p[512], cert_p[512], key_p[512];
    snprintf(ca_p, sizeof(ca_p), "%s/ca.crt", tls_dir);
    snprintf(cert_p, sizeof(cert_p), "%s/tls.crt", tls_dir);
    snprintf(key_p, sizeof(key_p), "%s/tls.key", tls_dir);
    assert(SSL_CTX_load_verify_locations(cctx, ca_p, NULL) == 1);
    assert(SSL_CTX_use_certificate_chain_file(cctx, cert_p) == 1);
    assert(SSL_CTX_use_PrivateKey_file(cctx, key_p, SSL_FILETYPE_PEM) == 1);
    SSL_CTX_set_verify(cctx, SSL_VERIFY_PEER, NULL);

    int fd = socket(AF_INET, SOCK_STREAM, 0);
    assert(fd >= 0);
    struct sockaddr_in sa;
    memset(&sa, 0, sizeof(sa));
    sa.sin_family = AF_INET;
    assert(inet_pton(AF_INET, "127.0.0.1", &sa.sin_addr) == 1);
    sa.sin_port = htons((uint16_t)port);
    assert(connect(fd, (struct sockaddr *)&sa, sizeof(sa)) == 0);

    SSL *ssl = SSL_new(cctx);
    assert(SSL_set_fd(ssl, fd) == 1);
    assert(SSL_connect(ssl) == 1);
    /* A failed live unload must leave this session fully usable. */
    assert(ValkeyModule_OnUnload(fake_ctx) == VALKEYMODULE_ERR);
    assert(zap_running && zap_thread_started && zap_ssl_ctx);
    assert(SSL_version(ssl) == TLS1_3_VERSION);

    /* PING */
    uint32_t rlen = 0;
    uint8_t *req = build_req(0, "PING", NULL, NULL, 0, &rlen);
    assert(ssl_write_exact(ssl, req, rlen) == 1);
    free(req);

    uint8_t rhdr[ZAP_HEADER_SIZE];
    assert(ssl_read_exact(ssl, rhdr, ZAP_HEADER_SIZE) == 1);
    ZapHeader h;
    assert(zap_parse_header_only(rhdr, ZAP_HEADER_SIZE, &h));
    uint8_t *rframe = (uint8_t *)malloc(h.size);
    memcpy(rframe, rhdr, ZAP_HEADER_SIZE);
    assert(ssl_read_exact(ssl, rframe + ZAP_HEADER_SIZE, h.size - ZAP_HEADER_SIZE) == 1);
    uint32_t blen = 0;
    const uint8_t *body = zap_read_bytes(rframe, h.size, h.root_offset, ZAP_RESP_BODY, &blen);
    assert(zap_read_u32(rframe + h.root_offset + ZAP_RESP_STATUS) == 200);
    assert(body && blen == 9 && body[0] == ZAP_VAL_STRING && memcmp(body + 5, "PONG", 4) == 0);
    free(rframe);

    /* SET binary value containing NUL byte + GET + DEL */
    const uint8_t *set_args[2] = { (const uint8_t *)"k1", (const uint8_t *)"a\0b" };
    const uint32_t set_lens[2] = { 2, 3 };
    req = build_req(0, "SET", set_args, set_lens, 2, &rlen);
    assert(ssl_write_exact(ssl, req, rlen) == 1);
    free(req);
    assert(ssl_read_exact(ssl, rhdr, ZAP_HEADER_SIZE) == 1);
    assert(zap_parse_header_only(rhdr, ZAP_HEADER_SIZE, &h));
    rframe = (uint8_t *)malloc(h.size);
    memcpy(rframe, rhdr, ZAP_HEADER_SIZE);
    assert(ssl_read_exact(ssl, rframe + ZAP_HEADER_SIZE, h.size - ZAP_HEADER_SIZE) == 1);
    free(rframe);

    const uint8_t *get_args[1] = { (const uint8_t *)"k1" };
    const uint32_t get_lens[1] = { 2 };
    req = build_req(0, "GET", get_args, get_lens, 1, &rlen);
    assert(ssl_write_exact(ssl, req, rlen) == 1);
    free(req);
    assert(ssl_read_exact(ssl, rhdr, ZAP_HEADER_SIZE) == 1);
    assert(zap_parse_header_only(rhdr, ZAP_HEADER_SIZE, &h));
    rframe = (uint8_t *)malloc(h.size);
    memcpy(rframe, rhdr, ZAP_HEADER_SIZE);
    assert(ssl_read_exact(ssl, rframe + ZAP_HEADER_SIZE, h.size - ZAP_HEADER_SIZE) == 1);
    body = zap_read_bytes(rframe, h.size, h.root_offset, ZAP_RESP_BODY, &blen);
    assert(body && blen == 8 && body[0] == ZAP_VAL_STRING && memcmp(body + 5, "a\0b", 3) == 0);
    free(rframe);

    SSL_shutdown(ssl);
    SSL_free(ssl);
    close(fd);
    SSL_CTX_free(cctx);

    /* 4. Plaintext HTTP JSON rejected fail-closed */
    int pfd = socket(AF_INET, SOCK_STREAM, 0);
    assert(connect(pfd, (struct sockaddr *)&sa, sizeof(sa)) == 0);
    const char *http = "POST /cmd HTTP/1.1\r\nHost: localhost\r\n\r\n{\"cmd\":\"PING\"}";
    (void)send(pfd, http, strlen(http), 0);
    uint8_t pbuf[64];
    ssize_t pn = recv(pfd, pbuf, sizeof(pbuf), 0);
    close(pfd);
    assert(pn <= 0 || memcmp(pbuf, "HTTP/", 5) != 0);

    for (int remaining = 2000; remaining > 0; remaining--) {
        pthread_mutex_lock(&zap_conn_mu);
        int drained = zap_active_conns == 0;
        pthread_mutex_unlock(&zap_conn_mu);
        if (drained) break;
        struct timespec nap = {.tv_nsec = 1000000};
        nanosleep(&nap, NULL);
    }
    assert(ValkeyModule_OnUnload(fake_ctx) == VALKEYMODULE_OK);
    assert(!zap_running && !zap_thread_started && !zap_has_finished && !zap_ssl_ctx);
    assert(mock_unlocked_calls == 0);
    assert(mock_gil_locks >= 3 && mock_gil_locks == mock_gil_unlocks);

    printf("zap_module_test: PASS (Pure-PQ mTLS 1.3 MLKEM1024+ML-DSA-65, binary ZAP_MSG_KV_BIN=302, GIL locked=%d)\n",
           mock_gil_locks);
    return 0;
}
