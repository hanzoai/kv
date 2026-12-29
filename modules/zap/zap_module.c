/*
 * zap_module.c — Native Pure-PQ mTLS 1.3 binary ZAP module for hanzo/kv.
 *
 * Listens on port 9653 (configurable) exclusively over Pure-PQ mTLS 1.3
 * (TLS 1.3 + FIPS 203 ML-KEM-1024 + FIPS 204 ML-DSA mutual authentication)
 * and speaks pure binary ZAP v1 KV framing (ZAP_MSG_KV_BIN = 302) with zero
 * plaintext TCP, zero HTTP, and zero JSON anywhere on the wire.
 *
 * Fail-closed guarantees:
 *   - Refuses to start without valid TLS CA, certificate, and private key.
 *   - Pins TLS 1.3 exclusively (min = max = TLS1_3_VERSION) with no tickets.
 *   - Pins PQ KEM group to MLKEM1024 (strict default / HANZO_ZAP_REQUIRE_PQ=true)
 *     or MLKEM1024:X25519MLKEM768 (only when pure-PQ explicitly disabled).
 *   - Enforces mutual TLS (SSL_VERIFY_PEER | SSL_VERIFY_FAIL_IF_NO_PEER_CERT).
 *   - Verifies server & peer certificate chains use FIPS 204 ML-DSA in Pure-PQ mode.
 *   - Verifies post-handshake negotiated KEM group on every connection.
 *   - Rejects plaintext TCP, RESP, HTTP, and JSON frames immediately.
 *   - Heap-allocates connection buffers so every stack frame stays < 8 KiB
 *     (safe on Alpine/musl 128 KiB default pthread stacks).
 *   - Acquires ValkeyModule_ThreadSafeContextLock around every KV call and
 *     passes '!' to replicate writes to AOF and replicas.
 */
#define _POSIX_C_SOURCE 200809L

#include "valkeymodule.h"
#include "zap_protocol.h"

#include <arpa/inet.h>
#include <errno.h>
#include <limits.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <pthread.h>
#include <signal.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <unistd.h>

#include <openssl/crypto.h>
#include <openssl/err.h>
#include <openssl/evp.h>
#include <openssl/objects.h>
#include <openssl/pem.h>
#include <openssl/sha.h>
#include <openssl/ssl.h>
#include <openssl/x509.h>

#define ZAP_DEFAULT_PORT            9653
#define ZAP_DEFAULT_TLS_DIR         "/etc/hanzo/pq-zap-tls"
#define ZAP_MAX_CONNS               1024
#define ZAP_HANDSHAKE_TIMEOUT_SEC   5
#define ZAP_IDLE_TIMEOUT_SEC        300
#define ZAP_THREAD_STACK_SIZE       (512 * 1024)
#define ZAP_CONN_SCRATCH_SIZE       65536u
#define ZAP_MAX_CMD_LEN             64u
#define ZAP_MAX_RECURSION_DEPTH     32

static int zap_port = ZAP_DEFAULT_PORT;
static char zap_bind[64] = "0.0.0.0";
static char zap_tls_ca[PATH_MAX] = "";
static char zap_tls_cert[PATH_MAX] = "";
static char zap_tls_key[PATH_MAX] = "";
static int zap_pure_pq = 1;

static volatile int zap_running = 0;
static int zap_thread_started = 0;
static pthread_t zap_thread;
static int zap_server_fd = -1;
static SSL_CTX *zap_ssl_ctx = NULL;

static pthread_mutex_t zap_conn_mu = PTHREAD_MUTEX_INITIALIZER;
static int zap_active_conns = 0;

/* --------------------------------------------------------------------------
 * Helpers: parsing, env lookup, dynamic byte buffer
 * -------------------------------------------------------------------------- */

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

static int parse_bool_str(const char *s, int *out_val) {
    if (!s || *s == '\0') return 0;
    if (strcasecmp(s, "1") == 0 || strcasecmp(s, "true") == 0 ||
        strcasecmp(s, "yes") == 0 || strcasecmp(s, "on") == 0) {
        *out_val = 1;
        return 1;
    }
    if (strcasecmp(s, "0") == 0 || strcasecmp(s, "false") == 0 ||
        strcasecmp(s, "no") == 0 || strcasecmp(s, "off") == 0) {
        *out_val = 0;
        return 1;
    }
    return 0;
}

static const char *first_env(const char *a, const char *b, const char *c) {
    const char *v;
    if (a && (v = getenv(a)) && v[0] != '\0') return v;
    if (b && (v = getenv(b)) && v[0] != '\0') return v;
    if (c && (v = getenv(c)) && v[0] != '\0') return v;
    return NULL;
}

static void format_openssl_error(char *buf, size_t buflen) {
    unsigned long err = ERR_get_error();
    if (err == 0) {
        snprintf(buf, buflen, "unknown OpenSSL error");
        return;
    }
    ERR_error_string_n(err, buf, buflen);
}

typedef struct {
    uint8_t *data;
    size_t len;
    size_t cap;
} zap_buf_t;

static void zap_buf_init(zap_buf_t *b) {
    b->data = NULL;
    b->len = 0;
    b->cap = 0;
}

static void zap_buf_free(zap_buf_t *b) {
    free(b->data);
    b->data = NULL;
    b->len = 0;
    b->cap = 0;
}

static int zap_buf_reserve(zap_buf_t *b, size_t extra) {
    if (extra > ZAP_MAX_FRAME || b->len > ZAP_MAX_FRAME - extra)
        return 0;
    size_t need = b->len + extra;
    if (need <= b->cap) return 1;
    size_t new_cap = b->cap ? b->cap : 256;
    while (new_cap < need) {
        if (new_cap > ZAP_MAX_FRAME / 2) {
            new_cap = ZAP_MAX_FRAME;
            break;
        }
        new_cap *= 2;
    }
    if (new_cap < need) return 0;
    uint8_t *p = (uint8_t *)realloc(b->data, new_cap);
    if (!p) return 0;
    b->data = p;
    b->cap = new_cap;
    return 1;
}

static int zap_buf_push_u8(zap_buf_t *b, uint8_t v) {
    if (!zap_buf_reserve(b, 1)) return 0;
    b->data[b->len++] = v;
    return 1;
}

static int zap_buf_push_u32(zap_buf_t *b, uint32_t v) {
    if (!zap_buf_reserve(b, 4)) return 0;
    zap_write_u32(b->data + b->len, v);
    b->len += 4;
    return 1;
}

static int zap_buf_push_u64(zap_buf_t *b, uint64_t v) {
    if (!zap_buf_reserve(b, 8)) return 0;
    zap_write_u64(b->data + b->len, v);
    b->len += 8;
    return 1;
}

static int zap_buf_push_bytes(zap_buf_t *b, const void *src, size_t n) {
    if (n == 0) return 1;
    if (!zap_buf_reserve(b, n)) return 0;
    memcpy(b->data + b->len, src, n);
    b->len += n;
    return 1;
}

static int zap_tlv_error(zap_buf_t *b, const char *msg, size_t len) {
    if (len > UINT32_MAX) return 0;
    return zap_buf_push_u8(b, ZAP_VAL_ERROR) &&
           zap_buf_push_u32(b, (uint32_t)len) &&
           zap_buf_push_bytes(b, msg, len);
}

/* --------------------------------------------------------------------------
 * Pure-PQ mTLS 1.3 verification helpers (FIPS 203 ML-KEM-1024 + FIPS 204 ML-DSA)
 * -------------------------------------------------------------------------- */

static int is_mldsa_alg_name(const char *name) {
    if (!name) return 0;
    return strcasecmp(name, "ML-DSA-44") == 0 ||
           strcasecmp(name, "ML-DSA-65") == 0 ||
           strcasecmp(name, "ML-DSA-87") == 0 ||
           strcasecmp(name, "MLDSA44") == 0 ||
           strcasecmp(name, "MLDSA65") == 0 ||
           strcasecmp(name, "MLDSA87") == 0 ||
           strcasecmp(name, "id-ml-dsa-44") == 0 ||
           strcasecmp(name, "id-ml-dsa-65") == 0 ||
           strcasecmp(name, "id-ml-dsa-87") == 0;
}

static int is_mldsa_cert(X509 *cert) {
    if (!cert) return 0;

    EVP_PKEY *pk = X509_get0_pubkey(cert);
    if (!pk) return 0;

    int key_ok = 0;
#if OPENSSL_VERSION_NUMBER >= 0x30000000L
    if (EVP_PKEY_is_a(pk, "ML-DSA-44") ||
        EVP_PKEY_is_a(pk, "ML-DSA-65") ||
        EVP_PKEY_is_a(pk, "ML-DSA-87")) {
        key_ok = 1;
    }
#endif
    if (!key_ok) return 0;

    int sig_nid = X509_get_signature_nid(cert);
    if (sig_nid == NID_undef) return 0;
    const char *sn = OBJ_nid2sn(sig_nid);
    const char *ln = OBJ_nid2ln(sig_nid);
    if (!is_mldsa_alg_name(sn) && !is_mldsa_alg_name(ln)) {
        return 0;
    }
    return 1;
}

static int verify_pem_file_all_mldsa(const char *path, ValkeyModuleCtx *ctx, const char *label) {
    FILE *fp = fopen(path, "r");
    if (!fp) {
        ValkeyModule_Log(ctx, "warning", "zap: failed to open %s '%s': %s", label, path, strerror(errno));
        return 0;
    }
    int count = 0;
    int ok = 1;
    for (;;) {
        X509 *cert = PEM_read_X509(fp, NULL, NULL, NULL);
        if (!cert) break;
        count++;
        if (!is_mldsa_cert(cert)) {
            int sig_nid = X509_get_signature_nid(cert);
            ValkeyModule_Log(ctx, "warning",
                "zap: %s '%s' cert[%d] is not FIPS 204 ML-DSA (sig=%s) — fail-closed",
                label, path, count - 1, OBJ_nid2ln(sig_nid) ? OBJ_nid2ln(sig_nid) : "unknown");
            ok = 0;
        }
        X509_free(cert);
        if (!ok) break;
    }
    ERR_clear_error();
    fclose(fp);
    if (count == 0) {
        ValkeyModule_Log(ctx, "warning", "zap: no certificates found in %s '%s'", label, path);
        return 0;
    }
    return ok;
}

static int is_allowed_pq_group(const char *gname, int pure_pq) {
    if (!gname) return 0;
    if (strcasecmp(gname, "MLKEM1024") == 0 ||
        strcasecmp(gname, "ML-KEM-1024") == 0 ||
        strcasecmp(gname, "id-alg-ml-kem-1024") == 0) {
        return 1;
    }
    if (!pure_pq && strcasecmp(gname, "X25519MLKEM768") == 0) {
        return 1;
    }
    return 0;
}

static int verify_accepted_pq_mtls(SSL *ssl, int pure_pq) {
    if (SSL_version(ssl) != TLS1_3_VERSION) {
        return 0;
    }

    int gid = (int)SSL_get_negotiated_group(ssl);
    const char *gname = NULL;
#if OPENSSL_VERSION_NUMBER >= 0x30200000L
    gname = SSL_group_to_name(ssl, gid);
#endif
    if (!gname && gid != NID_undef) {
        gname = OBJ_nid2sn(gid);
    }
    if (!is_allowed_pq_group(gname, pure_pq)) {
        return 0;
    }

    if (SSL_get_verify_result(ssl) != X509_V_OK) {
        return 0;
    }

    X509 *peer = SSL_get1_peer_certificate(ssl);
    if (!peer) {
        return 0;
    }

    int ok = 1;
    if (pure_pq) {
        if (!is_mldsa_cert(peer)) {
            ok = 0;
        } else {
            STACK_OF(X509) *chain = SSL_get0_verified_chain(ssl);
            if (!chain || sk_X509_num(chain) <= 0) {
                ok = 0;
            } else {
                int n = sk_X509_num(chain);
                for (int i = 0; i < n; i++) {
                    if (!is_mldsa_cert(sk_X509_value(chain, i))) {
                        ok = 0;
                        break;
                    }
                }
            }
        }
    }
    X509_free(peer);
    return ok;
}

static SSL_CTX *init_pq_ssl_ctx(ValkeyModuleCtx *ctx) {
    char errbuf[256];
    const SSL_METHOD *method = TLS_server_method();
    SSL_CTX *ssl_ctx = SSL_CTX_new(method);
    if (!ssl_ctx) {
        format_openssl_error(errbuf, sizeof(errbuf));
        ValkeyModule_Log(ctx, "warning", "zap: SSL_CTX_new failed: %s", errbuf);
        return NULL;
    }

    /* Strict TLS 1.3 only, no session tickets (fresh PQ KEM + peer cert every handshake). */
    if (SSL_CTX_set_min_proto_version(ssl_ctx, TLS1_3_VERSION) != 1 ||
        SSL_CTX_set_max_proto_version(ssl_ctx, TLS1_3_VERSION) != 1) {
        format_openssl_error(errbuf, sizeof(errbuf));
        ValkeyModule_Log(ctx, "warning", "zap: failed to pin TLS 1.3: %s", errbuf);
        SSL_CTX_free(ssl_ctx);
        return NULL;
    }
    SSL_CTX_set_options(ssl_ctx, SSL_OP_NO_TICKET);

    /* Pin KEM groups strictly to PQ (fail closed if OpenSSL < 3.5 lacks MLKEM1024). */
    const char *groups = zap_pure_pq ? "MLKEM1024" : "MLKEM1024:X25519MLKEM768";
    if (SSL_CTX_set1_groups_list(ssl_ctx, groups) != 1) {
        format_openssl_error(errbuf, sizeof(errbuf));
        ValkeyModule_Log(ctx, "warning",
            "zap: SSL_CTX_set1_groups_list('%s') failed (requires OpenSSL 3.5+ with native MLKEM1024): %s",
            groups, errbuf);
        SSL_CTX_free(ssl_ctx);
        return NULL;
    }

    if (zap_pure_pq) {
        if (SSL_CTX_set1_sigalgs_list(ssl_ctx, "mldsa65:mldsa87:mldsa44") != 1 ||
            SSL_CTX_set1_client_sigalgs_list(ssl_ctx, "mldsa65:mldsa87:mldsa44") != 1) {
            format_openssl_error(errbuf, sizeof(errbuf));
            ValkeyModule_Log(ctx, "warning",
                "zap: SSL_CTX_set1_sigalgs_list('mldsa65:mldsa87:mldsa44') failed: %s", errbuf);
            SSL_CTX_free(ssl_ctx);
            return NULL;
        }
        if (!verify_pem_file_all_mldsa(zap_tls_cert, ctx, "server cert") ||
            !verify_pem_file_all_mldsa(zap_tls_ca, ctx, "client CA")) {
            SSL_CTX_free(ssl_ctx);
            return NULL;
        }
    }

    if (SSL_CTX_use_certificate_chain_file(ssl_ctx, zap_tls_cert) != 1) {
        format_openssl_error(errbuf, sizeof(errbuf));
        ValkeyModule_Log(ctx, "warning", "zap: failed to load server cert '%s': %s", zap_tls_cert, errbuf);
        SSL_CTX_free(ssl_ctx);
        return NULL;
    }
    if (SSL_CTX_use_PrivateKey_file(ssl_ctx, zap_tls_key, SSL_FILETYPE_PEM) != 1) {
        format_openssl_error(errbuf, sizeof(errbuf));
        ValkeyModule_Log(ctx, "warning", "zap: failed to load server key '%s': %s", zap_tls_key, errbuf);
        SSL_CTX_free(ssl_ctx);
        return NULL;
    }
    if (SSL_CTX_check_private_key(ssl_ctx) != 1) {
        format_openssl_error(errbuf, sizeof(errbuf));
        ValkeyModule_Log(ctx, "warning", "zap: server cert/key mismatch: %s", errbuf);
        SSL_CTX_free(ssl_ctx);
        return NULL;
    }

    /* Mutual TLS: require and verify client certificate against CA bundle. */
    if (SSL_CTX_load_verify_locations(ssl_ctx, zap_tls_ca, NULL) != 1) {
        format_openssl_error(errbuf, sizeof(errbuf));
        ValkeyModule_Log(ctx, "warning", "zap: failed to load client CA '%s': %s", zap_tls_ca, errbuf);
        SSL_CTX_free(ssl_ctx);
        return NULL;
    }
    STACK_OF(X509_NAME) *ca_names = SSL_load_client_CA_file(zap_tls_ca);
    if (ca_names) {
        SSL_CTX_set_client_CA_list(ssl_ctx, ca_names);
    }
    SSL_CTX_set_verify(ssl_ctx, SSL_VERIFY_PEER | SSL_VERIFY_FAIL_IF_NO_PEER_CERT, NULL);

    return ssl_ctx;
}

/* --------------------------------------------------------------------------
 * SSL framed I/O helpers
 * -------------------------------------------------------------------------- */

static int ssl_read_exact(SSL *ssl, uint8_t *buf, size_t len) {
    size_t off = 0;
    while (off < len) {
        int chunk = (len - off) > (size_t)INT_MAX ? INT_MAX : (int)(len - off);
        int n = SSL_read(ssl, buf + off, chunk);
        if (n > 0) {
            off += (size_t)n;
            continue;
        }
        int err = SSL_get_error(ssl, n);
        if (err == SSL_ERROR_WANT_READ || err == SSL_ERROR_WANT_WRITE) {
            continue;
        }
        return 0;
    }
    return 1;
}

static int ssl_write_exact(SSL *ssl, const uint8_t *buf, size_t len) {
    size_t off = 0;
    while (off < len) {
        int chunk = (len - off) > (size_t)INT_MAX ? INT_MAX : (int)(len - off);
        int n = SSL_write(ssl, buf + off, chunk);
        if (n > 0) {
            off += (size_t)n;
            continue;
        }
        int err = SSL_get_error(ssl, n);
        if (err == SSL_ERROR_WANT_READ || err == SSL_ERROR_WANT_WRITE) {
            continue;
        }
        return 0;
    }
    return 1;
}

/* --------------------------------------------------------------------------
 * Recursive binary TLV encoder for ValkeyModuleCallReply (zero JSON)
 * -------------------------------------------------------------------------- */

static int encode_reply_tlv(ValkeyModuleCallReply *reply, zap_buf_t *out, int depth) {
    if (depth > ZAP_MAX_RECURSION_DEPTH) {
        return zap_tlv_error(out, "reply nesting depth exceeded", 28);
    }
    if (!reply) {
        return zap_buf_push_u8(out, ZAP_VAL_NULL);
    }

    int rtype = ValkeyModule_CallReplyType(reply);
    switch (rtype) {
    case VALKEYMODULE_REPLY_NULL:
    case VALKEYMODULE_REPLY_ARRAY_NULL:
        return zap_buf_push_u8(out, ZAP_VAL_NULL);

    case VALKEYMODULE_REPLY_STRING:
    case VALKEYMODULE_REPLY_SIMPLE_STRING:
    case VALKEYMODULE_REPLY_VERBATIM_STRING:
    case VALKEYMODULE_REPLY_BIG_NUMBER: {
        size_t slen = 0;
        const char *sptr = ValkeyModule_CallReplyStringPtr(reply, &slen);
        if (!sptr) slen = 0;
        if (slen > UINT32_MAX) return 0;
        return zap_buf_push_u8(out, ZAP_VAL_STRING) &&
               zap_buf_push_u32(out, (uint32_t)slen) &&
               zap_buf_push_bytes(out, sptr, slen);
    }

    case VALKEYMODULE_REPLY_INTEGER: {
        int64_t ival = (int64_t)ValkeyModule_CallReplyInteger(reply);
        return zap_buf_push_u8(out, ZAP_VAL_INT64) &&
               zap_buf_push_u64(out, (uint64_t)ival);
    }

    case VALKEYMODULE_REPLY_ERROR: {
        size_t elen = 0;
        const char *eptr = ValkeyModule_CallReplyStringPtr(reply, &elen);
        if (!eptr) {
            eptr = "command error";
            elen = 13;
        }
        return zap_tlv_error(out, eptr, elen);
    }

    case VALKEYMODULE_REPLY_BOOL: {
        uint8_t b = ValkeyModule_CallReplyBool(reply) ? 1 : 0;
        return zap_buf_push_u8(out, ZAP_VAL_BOOL) &&
               zap_buf_push_u8(out, b);
    }

    case VALKEYMODULE_REPLY_DOUBLE: {
        double d = ValkeyModule_CallReplyDouble(reply);
        uint64_t bits = 0;
        memcpy(&bits, &d, sizeof(bits));
        return zap_buf_push_u8(out, ZAP_VAL_DOUBLE) &&
               zap_buf_push_u64(out, bits);
    }

    case VALKEYMODULE_REPLY_ARRAY:
    case VALKEYMODULE_REPLY_SET: {
        size_t n = ValkeyModule_CallReplyLength(reply);
        if (n > UINT32_MAX) return 0;
        if (!zap_buf_push_u8(out, ZAP_VAL_ARRAY) ||
            !zap_buf_push_u32(out, (uint32_t)n)) {
            return 0;
        }
        for (size_t i = 0; i < n; i++) {
            ValkeyModuleCallReply *elem = ValkeyModule_CallReplyArrayElement(reply, i);
            if (!encode_reply_tlv(elem, out, depth + 1)) return 0;
        }
        return 1;
    }

    case VALKEYMODULE_REPLY_MAP: {
        size_t pairs = ValkeyModule_CallReplyLength(reply);
        if (pairs > UINT32_MAX / 2) return 0;
        if (!zap_buf_push_u8(out, ZAP_VAL_ARRAY) ||
            !zap_buf_push_u32(out, (uint32_t)(pairs * 2))) {
            return 0;
        }
        for (size_t i = 0; i < pairs; i++) {
            ValkeyModuleCallReply *k = NULL;
            ValkeyModuleCallReply *v = NULL;
            ValkeyModule_CallReplyMapElement(reply, i, &k, &v);
            if (!encode_reply_tlv(k, out, depth + 1) ||
                !encode_reply_tlv(v, out, depth + 1)) {
                return 0;
            }
        }
        return 1;
    }

    default:
        return zap_buf_push_u8(out, ZAP_VAL_NULL);
    }
}

/* --------------------------------------------------------------------------
 * Binary ZAP KV request dispatch (ZAP_MSG_KV_BIN = 302)
 * -------------------------------------------------------------------------- */

typedef struct {
    const uint8_t *ptr;
    uint32_t len;
} zap_arg_slice_t;

static int parse_binary_argv(const uint8_t *buf, uint32_t len,
                             zap_arg_slice_t **out_args, uint32_t *out_argc) {
    *out_args = NULL;
    *out_argc = 0;
    if (!buf || len == 0) return 1;
    if (len < 4) return 0;

    uint32_t argc = zap_read_u32(buf);
    if (argc > ZAP_MAX_ARGS) return 0;
    if (argc == 0) return (len == 4);

    zap_arg_slice_t *args = (zap_arg_slice_t *)malloc(sizeof(zap_arg_slice_t) * argc);
    if (!args) return 0;

    uint32_t off = 4;
    for (uint32_t i = 0; i < argc; i++) {
        if (off + 4 > len) {
            free(args);
            return 0;
        }
        uint32_t alen = zap_read_u32(buf + off);
        off += 4;
        if (alen > len - off) {
            free(args);
            return 0;
        }
        args[i].ptr = buf + off;
        args[i].len = alen;
        off += alen;
    }
    if (off != len) {
        free(args);
        return 0;
    }

    *out_args = args;
    *out_argc = argc;
    return 1;
}

static int send_binary_response(SSL *ssl, uint32_t status, const uint8_t *body, uint32_t body_len) {
    uint32_t resp_size = 0;
    uint8_t *resp = zap_build_response(status, body, body_len, &resp_size);
    if (!resp) return 0;
    int ok = ssl_write_exact(ssl, resp, resp_size);
    free(resp);
    return ok;
}

/*
 * Handle AUTH [username] password inside ValkeyModule thread-safe context.
 * ValkeyModule_Call(ctx, "AUTH", ...) is disallowed on module contexts, so we
 * validate the credentials directly against Valkey's live ACL table via
 * `ACL GETUSER <user>` using constant-time SHA-256 comparison (OpenSSL
 * SHA256 + CRYPTO_memcmp) on top of already-verified Pure-PQ mTLS 1.3.
 */
static int handle_zap_auth(ValkeyModuleCtx *ctx,
                           const zap_arg_slice_t *args,
                           uint32_t argc,
                           zap_buf_t *out,
                           uint32_t *out_status) {
    const char *user_ptr = "default";
    size_t user_len = 7;
    const uint8_t *pass_ptr = NULL;
    size_t pass_len = 0;

    if (argc == 1) {
        pass_ptr = args[0].ptr;
        pass_len = args[0].len;
    } else if (argc == 2) {
        user_ptr = (const char *)args[0].ptr;
        user_len = args[0].len;
        pass_ptr = args[1].ptr;
        pass_len = args[1].len;
    } else {
        *out_status = 400;
        const char *msg = "ERR wrong number of arguments for 'auth' command";
        return zap_tlv_error(out, msg, strlen(msg));
    }

    uint8_t digest[SHA256_DIGEST_LENGTH];
    SHA256(pass_ptr, pass_len, digest);
    static const char hex_chars[] = "0123456789abcdef";
    char digest_hex[SHA256_DIGEST_LENGTH * 2];
    for (int i = 0; i < SHA256_DIGEST_LENGTH; i++) {
        digest_hex[i * 2]     = hex_chars[(digest[i] >> 4) & 0x0f];
        digest_hex[i * 2 + 1] = hex_chars[digest[i] & 0x0f];
    }

    ValkeyModuleString *u_str = ValkeyModule_CreateString(ctx, user_ptr, user_len);
    ValkeyModuleCallReply *acl = ValkeyModule_Call(ctx, "ACL", "cs", "GETUSER", u_str);
    ValkeyModule_FreeString(ctx, u_str);

    int enabled = 0;
    int nopass = 0;
    int pass_match = 0;

    if (acl && (ValkeyModule_CallReplyType(acl) == VALKEYMODULE_REPLY_ARRAY ||
                ValkeyModule_CallReplyType(acl) == VALKEYMODULE_REPLY_MAP)) {
        size_t n = ValkeyModule_CallReplyLength(acl);
        /* RESP2 array returns alternating key, val pairs (2*i, 2*i+1). */
        for (size_t i = 0; i + 1 < n; i += 2) {
            ValkeyModuleCallReply *k = ValkeyModule_CallReplyArrayElement(acl, i);
            ValkeyModuleCallReply *v = ValkeyModule_CallReplyArrayElement(acl, i + 1);
            if (!k || !v) continue;
            size_t klen = 0;
            const char *ks = ValkeyModule_CallReplyStringPtr(k, &klen);
            if (!ks) continue;

            if (klen == 5 && memcmp(ks, "flags", 5) == 0 &&
                ValkeyModule_CallReplyType(v) == VALKEYMODULE_REPLY_ARRAY) {
                size_t fn = ValkeyModule_CallReplyLength(v);
                for (size_t j = 0; j < fn; j++) {
                    ValkeyModuleCallReply *fe = ValkeyModule_CallReplyArrayElement(v, j);
                    size_t flen = 0;
                    const char *fs = fe ? ValkeyModule_CallReplyStringPtr(fe, &flen) : NULL;
                    if (!fs) continue;
                    if (flen == 2 && memcmp(fs, "on", 2) == 0) enabled = 1;
                    if (flen == 6 && memcmp(fs, "nopass", 6) == 0) nopass = 1;
                }
            } else if (klen == 9 && memcmp(ks, "passwords", 9) == 0 &&
                       ValkeyModule_CallReplyType(v) == VALKEYMODULE_REPLY_ARRAY) {
                size_t pn = ValkeyModule_CallReplyLength(v);
                for (size_t j = 0; j < pn; j++) {
                    ValkeyModuleCallReply *pe = ValkeyModule_CallReplyArrayElement(v, j);
                    size_t plen = 0;
                    const char *ps = pe ? ValkeyModule_CallReplyStringPtr(pe, &plen) : NULL;
                    if (ps && plen == sizeof(digest_hex) &&
                        CRYPTO_memcmp(ps, digest_hex, sizeof(digest_hex)) == 0) {
                        pass_match = 1;
                    }
                }
            }
        }
    }
    if (acl) {
        ValkeyModule_FreeCallReply(acl);
    }
    OPENSSL_cleanse(digest, sizeof(digest));
    OPENSSL_cleanse(digest_hex, sizeof(digest_hex));

    if (enabled && (nopass || pass_match)) {
        *out_status = 200;
        return zap_buf_push_u8(out, ZAP_VAL_STRING) &&
               zap_buf_push_u32(out, 2) &&
               zap_buf_push_bytes(out, "OK", 2);
    }
    *out_status = 400;
    const char *msg = "WRONGPASS invalid username-password pair or user is disabled.";
    return zap_tlv_error(out, msg, strlen(msg));
}

/*
 * Enforce Valkey's replica-read-only (READONLY) and min-replicas-to-write
 * (NOREPLICAS) write fences on binary ZAP commands. ValkeyModule_Call executes
 * through an internal fake client that bypasses processCommand's normal write
 * gates, so ZAP must explicitly honor replica role and min-replicas-to-write
 * (used by hanzod HA fencing to prove a fenced node refuses writes).
 */
static int is_zap_write_cmd(const char *cmd) {
    static const char *const write_cmds[] = {
        "SET", "SETEX", "PSETEX", "SETNX", "MSET", "MSETNX", "GETSET", "GETDEL",
        "APPEND", "INCR", "INCRBY", "INCRBYFLOAT", "DECR", "DECRBY",
        "DEL", "UNLINK", "EXPIRE", "EXPIREAT", "PEXPIRE", "PEXPIREAT", "PERSIST",
        "RENAME", "RENAMENX", "COPY", "RESTORE", "MIGRATE",
        "HSET", "HSETNX", "HMSET", "HDEL", "HINCRBY", "HINCRBYFLOAT",
        "LPUSH", "LPUSHX", "RPUSH", "RPUSHX", "LPOP", "RPOP", "LSET", "LREM", "LTRIM", "LMOVE",
        "SADD", "SREM", "SPOP", "SMOVE", "SUNIONSTORE", "SINTERSTORE", "SDIFFSTORE",
        "ZADD", "ZREM", "ZINCRBY", "ZPOPMIN", "ZPOPMAX", "ZREMRANGEBYSCORE", "ZREMRANGEBYRANK", "ZREMRANGEBYLEX",
        "XADD", "XDEL", "XTRIM", "XACK", "XGROUP", "XCLAIM", "XAUTOCLAIM",
        "PFADD", "PFMERGE", "BITOP", "SETBIT", "SETRANGE",
        "FLUSHDB", "FLUSHALL", "SWAPDB", "EVAL", "EVALSHA", "FCALL",
        NULL
    };
    for (int i = 0; write_cmds[i] != NULL; i++) {
        if (strcasecmp(cmd, write_cmds[i]) == 0) return 1;
    }
    return 0;
}

static int check_zap_write_fence(ValkeyModuleCtx *ctx, const char *cmd_name,
                                 zap_buf_t *out, uint32_t *out_status) {
    if (!is_zap_write_cmd(cmd_name)) return 1; /* read/admin command allowed */

    int cflags = ValkeyModule_GetContextFlags(ctx);
    if (cflags & VALKEYMODULE_CTX_FLAGS_REPLICA) {
        *out_status = 400;
        const char *msg = "READONLY You can't write against a read only replica.";
        zap_tlv_error(out, msg, strlen(msg));
        return 0;
    }

    long min_replicas = 0;
    ValkeyModuleCallReply *cfg = ValkeyModule_Call(ctx, "CONFIG", "cc", "GET", "min-replicas-to-write");
    if (cfg && (ValkeyModule_CallReplyType(cfg) == VALKEYMODULE_REPLY_ARRAY ||
                ValkeyModule_CallReplyType(cfg) == VALKEYMODULE_REPLY_MAP) &&
        ValkeyModule_CallReplyLength(cfg) >= 2) {
        ValkeyModuleCallReply *val = ValkeyModule_CallReplyArrayElement(cfg, 1);
        size_t vlen = 0;
        const char *vs = val ? ValkeyModule_CallReplyStringPtr(val, &vlen) : NULL;
        if (vs && vlen > 0) {
            char tmp[32];
            size_t clen = vlen < sizeof(tmp) - 1 ? vlen : sizeof(tmp) - 1;
            memcpy(tmp, vs, clen);
            tmp[clen] = '\0';
            min_replicas = strtol(tmp, NULL, 10);
        }
    }
    if (cfg) ValkeyModule_FreeCallReply(cfg);

    if (min_replicas > 0) {
        long good_slaves = 0;
        ValkeyModuleCallReply *info = ValkeyModule_Call(ctx, "INFO", "c", "replication");
        if (info) {
            size_t ilen = 0;
            const char *is = ValkeyModule_CallReplyStringPtr(info, &ilen);
            if (is && ilen > 0) {
                const char *p = strstr(is, "connected_slaves:");
                if (p) {
                    good_slaves = strtol(p + 17, NULL, 10);
                }
            }
            ValkeyModule_FreeCallReply(info);
        }
        if (good_slaves < min_replicas) {
            *out_status = 400;
            const char *msg = "NOREPLICAS Not enough good replicas to write.";
            zap_tlv_error(out, msg, strlen(msg));
            return 0;
        }
    }
    return 1;
}

static int handle_binary_frame(SSL *ssl, ValkeyModuleCtx *ctx,
                               const uint8_t *frame, const ZapHeader *hdr) {
    zap_buf_t out;
    zap_buf_init(&out);
    uint32_t status = 200;

    if (hdr->msg_type != ZAP_MSG_KV_BIN) {
        /* Fail-closed: reject legacy JSON msg_type=301 or unknown message types. */
        const char *msg = "unsupported ZAP msg_type: pure binary ZAP_MSG_KV_BIN (302) required";
        zap_tlv_error(&out, msg, strlen(msg));
        int ok = send_binary_response(ssl, 400, out.data, (uint32_t)out.len);
        zap_buf_free(&out);
        (void)ok;
        return 0; /* close connection fail-closed */
    }

    uint32_t db = zap_read_u32(frame + hdr->root_offset + ZAP_REQ_DB);
    uint32_t op_len = 0;
    const char *op = zap_read_text(frame, hdr->size, hdr->root_offset, ZAP_REQ_OP, &op_len);
    if (!op || op_len == 0 || op_len > ZAP_MAX_CMD_LEN) {
        const char *msg = "invalid or missing KV command opcode";
        zap_tlv_error(&out, msg, strlen(msg));
        int ok = send_binary_response(ssl, 400, out.data, (uint32_t)out.len);
        zap_buf_free(&out);
        return ok;
    }

    /* Validate command name has no NUL bytes or HTTP/JSON leading characters. */
    char cmd_name[ZAP_MAX_CMD_LEN + 1];
    for (uint32_t i = 0; i < op_len; i++) {
        unsigned char ch = (unsigned char)op[i];
        if (ch < 0x21 || ch > 0x7E || ch == '/' || ch == '{') {
            const char *msg = "invalid KV command name (pure binary opcode required)";
            zap_tlv_error(&out, msg, strlen(msg));
            int ok = send_binary_response(ssl, 400, out.data, (uint32_t)out.len);
            zap_buf_free(&out);
            return ok;
        }
        cmd_name[i] = (char)ch;
    }
    cmd_name[op_len] = '\0';

    uint32_t args_blob_len = 0;
    const uint8_t *args_blob = zap_read_bytes(frame, hdr->size, hdr->root_offset,
                                              ZAP_REQ_ARGS, &args_blob_len);
    zap_arg_slice_t *args = NULL;
    uint32_t argc = 0;
    if (!parse_binary_argv(args_blob, args_blob_len, &args, &argc)) {
        const char *msg = "malformed binary argv payload";
        zap_tlv_error(&out, msg, strlen(msg));
        int ok = send_binary_response(ssl, 400, out.data, (uint32_t)out.len);
        zap_buf_free(&out);
        return ok;
    }

    ValkeyModule_ThreadSafeContextLock(ctx);

    if (ValkeyModule_SelectDb(ctx, (int)db) != VALKEYMODULE_OK) {
        ValkeyModule_ThreadSafeContextUnlock(ctx);
        free(args);
        const char *msg = "invalid database index";
        zap_tlv_error(&out, msg, strlen(msg));
        int ok = send_binary_response(ssl, 400, out.data, (uint32_t)out.len);
        zap_buf_free(&out);
        return ok;
    }

    ValkeyModuleCallReply *reply = NULL;
    if (strcasecmp(cmd_name, "AUTH") == 0) {
        if (!handle_zap_auth(ctx, args, argc, &out, &status)) {
            zap_buf_free(&out);
            status = 500;
            const char *msg = "failed to encode auth reply";
            zap_tlv_error(&out, msg, strlen(msg));
        }
        ValkeyModule_ThreadSafeContextUnlock(ctx);
        free(args);
        int ok = send_binary_response(ssl, status, out.data, (uint32_t)out.len);
        zap_buf_free(&out);
        return ok;
    }

    if (!check_zap_write_fence(ctx, cmd_name, &out, &status)) {
        ValkeyModule_ThreadSafeContextUnlock(ctx);
        free(args);
        int ok = send_binary_response(ssl, status, out.data, (uint32_t)out.len);
        zap_buf_free(&out);
        return ok;
    }

    if (argc == 0) {
        reply = ValkeyModule_Call(ctx, cmd_name, "!E");
    } else {
        ValkeyModuleString **rm_args = (ValkeyModuleString **)malloc(sizeof(ValkeyModuleString *) * argc);
        if (rm_args) {
            for (uint32_t i = 0; i < argc; i++) {
                rm_args[i] = ValkeyModule_CreateString(ctx, (const char *)args[i].ptr, args[i].len);
            }
            reply = ValkeyModule_Call(ctx, cmd_name, "v!E", rm_args, (size_t)argc);
            for (uint32_t i = 0; i < argc; i++) {
                ValkeyModule_FreeString(ctx, rm_args[i]);
            }
            free(rm_args);
        }
    }

    if (!reply) {
        status = 500;
        const char *msg = "command execution failed";
        zap_tlv_error(&out, msg, strlen(msg));
    } else {
        if (ValkeyModule_CallReplyType(reply) == VALKEYMODULE_REPLY_ERROR) {
            status = 400;
        }
        if (!encode_reply_tlv(reply, &out, 0)) {
            zap_buf_free(&out);
            status = 500;
            const char *msg = "failed to encode binary reply";
            zap_tlv_error(&out, msg, strlen(msg));
        }
        ValkeyModule_FreeCallReply(reply);
    }

    ValkeyModule_ThreadSafeContextUnlock(ctx);
    free(args);

    int ok = send_binary_response(ssl, status, out.data, (uint32_t)out.len);
    zap_buf_free(&out);
    return ok;
}

/* --------------------------------------------------------------------------
 * Per-connection worker thread (keep-alive Pure-PQ mTLS 1.3 + binary ZAP loop)
 * Heap-allocates frame scratch buffer so stack usage stays < 4 KiB on musl.
 * -------------------------------------------------------------------------- */

typedef struct {
    int fd;
} zap_conn_arg_t;

static void *zap_conn_thread(void *arg) {
    zap_conn_arg_t *carg = (zap_conn_arg_t *)arg;
    int client_fd = carg->fd;
    free(carg);

    int nodelay = 1;
    setsockopt(client_fd, IPPROTO_TCP, TCP_NODELAY, &nodelay, sizeof(nodelay));
    int keepalive = 1;
    setsockopt(client_fd, SOL_SOCKET, SO_KEEPALIVE, &keepalive, sizeof(keepalive));
#ifdef SO_NOSIGPIPE
    int nosigpipe = 1;
    setsockopt(client_fd, SOL_SOCKET, SO_NOSIGPIPE, &nosigpipe, sizeof(nosigpipe));
#endif

    /* Bound TLS handshake duration against slowloris / plaintext stalls. */
    struct timeval tv;
    tv.tv_sec = ZAP_HANDSHAKE_TIMEOUT_SEC;
    tv.tv_usec = 0;
    setsockopt(client_fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
    setsockopt(client_fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));

    SSL *ssl = SSL_new(zap_ssl_ctx);
    if (!ssl) {
        close(client_fd);
        goto done;
    }
    if (SSL_set_fd(ssl, client_fd) != 1) {
        SSL_free(ssl);
        close(client_fd);
        goto done;
    }

    /* Fail-closed Pure-PQ mTLS 1.3 handshake (rejects plaintext TCP, HTTP, RESP, classical TLS). */
    if (SSL_accept(ssl) != 1 || !verify_accepted_pq_mtls(ssl, zap_pure_pq)) {
        ERR_clear_error();
        SSL_shutdown(ssl);
        SSL_free(ssl);
        close(client_fd);
        goto done;
    }

    tv.tv_sec = ZAP_IDLE_TIMEOUT_SEC;
    tv.tv_usec = 0;
    setsockopt(client_fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
    setsockopt(client_fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));

    uint8_t *scratch = (uint8_t *)malloc(ZAP_CONN_SCRATCH_SIZE);
    if (!scratch) {
        SSL_shutdown(ssl);
        SSL_free(ssl);
        close(client_fd);
        goto done;
    }

    ValkeyModuleCtx *ctx = ValkeyModule_GetThreadSafeContext(NULL);

    while (zap_running) {
        uint8_t hdr_buf[ZAP_HEADER_SIZE];
        if (!ssl_read_exact(ssl, hdr_buf, ZAP_HEADER_SIZE)) {
            break;
        }
        ZapHeader hdr;
        if (!zap_parse_header_only(hdr_buf, ZAP_HEADER_SIZE, &hdr)) {
            /* Invalid magic (e.g. HTTP or JSON inside TLS) — fail closed immediately. */
            break;
        }

        uint8_t *frame = scratch;
        int heap_frame = 0;
        if (hdr.size > ZAP_CONN_SCRATCH_SIZE) {
            frame = (uint8_t *)malloc(hdr.size);
            if (!frame) break;
            heap_frame = 1;
        }
        memcpy(frame, hdr_buf, ZAP_HEADER_SIZE);

        size_t rem = hdr.size - ZAP_HEADER_SIZE;
        if (rem > 0 && !ssl_read_exact(ssl, frame + ZAP_HEADER_SIZE, rem)) {
            if (heap_frame) free(frame);
            break;
        }

        int cont = handle_binary_frame(ssl, ctx, frame, &hdr);
        if (heap_frame) free(frame);
        if (!cont) break;
    }

    ValkeyModule_FreeThreadSafeContext(ctx);
    free(scratch);
    SSL_shutdown(ssl);
    SSL_free(ssl);
    close(client_fd);

done:
    pthread_mutex_lock(&zap_conn_mu);
    zap_active_conns--;
    pthread_mutex_unlock(&zap_conn_mu);
    return NULL;
}

/* --------------------------------------------------------------------------
 * Accept loop thread
 * -------------------------------------------------------------------------- */

static void *zap_listener_thread(void *arg) {
    (void)arg;

    while (zap_running) {
        int client_fd = accept(zap_server_fd, NULL, NULL);
        if (client_fd < 0) {
            if (errno == EINTR) continue;
            if (!zap_running) break;
            continue;
        }

        pthread_mutex_lock(&zap_conn_mu);
        if (zap_active_conns >= ZAP_MAX_CONNS) {
            pthread_mutex_unlock(&zap_conn_mu);
            close(client_fd);
            continue;
        }
        zap_active_conns++;
        pthread_mutex_unlock(&zap_conn_mu);

        zap_conn_arg_t *carg = (zap_conn_arg_t *)malloc(sizeof(zap_conn_arg_t));
        if (!carg) {
            close(client_fd);
            pthread_mutex_lock(&zap_conn_mu);
            zap_active_conns--;
            pthread_mutex_unlock(&zap_conn_mu);
            continue;
        }
        carg->fd = client_fd;

        pthread_attr_t attr;
        pthread_attr_init(&attr);
        pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
        pthread_attr_setstacksize(&attr, ZAP_THREAD_STACK_SIZE);
        pthread_t tid;
        if (pthread_create(&tid, &attr, zap_conn_thread, carg) != 0) {
            free(carg);
            close(client_fd);
            pthread_mutex_lock(&zap_conn_mu);
            zap_active_conns--;
            pthread_mutex_unlock(&zap_conn_mu);
        }
        pthread_attr_destroy(&attr);
    }

    return NULL;
}

/* --------------------------------------------------------------------------
 * TLS path resolution & module lifecycle
 * -------------------------------------------------------------------------- */

static void resolve_tls_defaults(void) {
    const char *v;
    if (zap_tls_ca[0] == '\0' && (v = first_env("ZAP_TLS_CA", "KV_ZAP_TLS_CA", "HANZO_ZAP_TLS_CA"))) {
        snprintf(zap_tls_ca, sizeof(zap_tls_ca), "%s", v);
    }
    if (zap_tls_cert[0] == '\0' && (v = first_env("ZAP_TLS_CERT", "KV_ZAP_TLS_CERT", "HANZO_ZAP_TLS_CERT"))) {
        snprintf(zap_tls_cert, sizeof(zap_tls_cert), "%s", v);
    }
    if (zap_tls_key[0] == '\0' && (v = first_env("ZAP_TLS_KEY", "KV_ZAP_TLS_KEY", "HANZO_ZAP_TLS_KEY"))) {
        snprintf(zap_tls_key, sizeof(zap_tls_key), "%s", v);
    }

    const char *dir = getenv("HANZO_PQ_TLS_DIR");
    if (!dir || dir[0] == '\0') {
        dir = ZAP_DEFAULT_TLS_DIR;
    }

    char *cand = (char *)malloc(PATH_MAX);
    if (!cand) return;
    if (zap_tls_ca[0] == '\0') {
        snprintf(cand, PATH_MAX, "%s/ca.crt", dir);
        if (access(cand, R_OK) == 0) snprintf(zap_tls_ca, sizeof(zap_tls_ca), "%s", cand);
    }
    if (zap_tls_cert[0] == '\0') {
        snprintf(cand, PATH_MAX, "%s/tls.crt", dir);
        if (access(cand, R_OK) == 0) snprintf(zap_tls_cert, sizeof(zap_tls_cert), "%s", cand);
    }
    if (zap_tls_key[0] == '\0') {
        snprintf(cand, PATH_MAX, "%s/tls.key", dir);
        if (access(cand, R_OK) == 0) snprintf(zap_tls_key, sizeof(zap_tls_key), "%s", cand);
    }
    free(cand);
}

int ValkeyModule_OnLoad(ValkeyModuleCtx *ctx, ValkeyModuleString **argv, int argc) {
    if (ValkeyModule_Init(ctx, "zap", 2, VALKEYMODULE_APIVER_1) == VALKEYMODULE_ERR)
        return VALKEYMODULE_ERR;

    zap_port = ZAP_DEFAULT_PORT;
    snprintf(zap_bind, sizeof(zap_bind), "0.0.0.0");
    zap_tls_ca[0] = '\0';
    zap_tls_cert[0] = '\0';
    zap_tls_key[0] = '\0';
    zap_pure_pq = 1;
    zap_thread_started = 0;

    signal(SIGPIPE, SIG_IGN);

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

    const char *env_port = getenv("KV_ZAP_PORT");
    if (env_port && env_port[0] != '\0') {
        int parsed = 0;
        if (!parse_port(env_port, &parsed)) {
            ValkeyModule_Log(ctx, "warning", "zap: invalid KV_ZAP_PORT='%s' (fail-closed)", env_port);
            return VALKEYMODULE_ERR;
        }
        zap_port = parsed;
    }

    const char *env_req_pq = first_env("HANZO_ZAP_REQUIRE_PQ", "KV_ZAP_PURE_PQ", NULL);
    if (env_req_pq) {
        int parsed = 1;
        if (!parse_bool_str(env_req_pq, &parsed)) {
            ValkeyModule_Log(ctx, "warning", "zap: invalid HANZO_ZAP_REQUIRE_PQ/KV_ZAP_PURE_PQ='%s' (fail-closed)", env_req_pq);
            return VALKEYMODULE_ERR;
        }
        zap_pure_pq = parsed;
    }

    for (int i = 0; i < argc; i++) {
        const char *arg = ValkeyModule_StringPtrLen(argv[i], NULL);
        if ((strcasecmp(arg, "PORT") == 0 || strcmp(arg, "--port") == 0) && i + 1 < argc) {
            const char *val = ValkeyModule_StringPtrLen(argv[++i], NULL);
            if (!parse_port(val, &zap_port)) {
                ValkeyModule_Log(ctx, "warning", "zap: invalid port argument '%s' (fail-closed)", val);
                return VALKEYMODULE_ERR;
            }
        } else if (strncmp(arg, "--port=", 7) == 0) {
            if (!parse_port(arg + 7, &zap_port)) {
                ValkeyModule_Log(ctx, "warning", "zap: invalid port argument '%s' (fail-closed)", arg);
                return VALKEYMODULE_ERR;
            }
        } else if ((strcasecmp(arg, "BIND") == 0 || strcmp(arg, "--bind") == 0) && i + 1 < argc) {
            const char *val = ValkeyModule_StringPtrLen(argv[++i], NULL);
            struct in_addr parsed_addr;
            if (strlen(val) >= sizeof(zap_bind) || inet_pton(AF_INET, val, &parsed_addr) != 1) {
                ValkeyModule_Log(ctx, "warning", "zap: invalid bind argument '%s' (fail-closed)", val);
                return VALKEYMODULE_ERR;
            }
            snprintf(zap_bind, sizeof(zap_bind), "%s", val);
        } else if (strncmp(arg, "--bind=", 7) == 0) {
            const char *val = arg + 7;
            struct in_addr parsed_addr;
            if (strlen(val) >= sizeof(zap_bind) || inet_pton(AF_INET, val, &parsed_addr) != 1) {
                ValkeyModule_Log(ctx, "warning", "zap: invalid bind argument '%s' (fail-closed)", arg);
                return VALKEYMODULE_ERR;
            }
            snprintf(zap_bind, sizeof(zap_bind), "%s", val);
        } else if ((strcasecmp(arg, "TLS_CA") == 0 || strcmp(arg, "--tls-ca") == 0) && i + 1 < argc) {
            snprintf(zap_tls_ca, sizeof(zap_tls_ca), "%s", ValkeyModule_StringPtrLen(argv[++i], NULL));
        } else if (strncmp(arg, "--tls-ca=", 9) == 0) {
            snprintf(zap_tls_ca, sizeof(zap_tls_ca), "%s", arg + 9);
        } else if ((strcasecmp(arg, "TLS_CERT") == 0 || strcmp(arg, "--tls-cert") == 0) && i + 1 < argc) {
            snprintf(zap_tls_cert, sizeof(zap_tls_cert), "%s", ValkeyModule_StringPtrLen(argv[++i], NULL));
        } else if (strncmp(arg, "--tls-cert=", 11) == 0) {
            snprintf(zap_tls_cert, sizeof(zap_tls_cert), "%s", arg + 11);
        } else if ((strcasecmp(arg, "TLS_KEY") == 0 || strcmp(arg, "--tls-key") == 0) && i + 1 < argc) {
            snprintf(zap_tls_key, sizeof(zap_tls_key), "%s", ValkeyModule_StringPtrLen(argv[++i], NULL));
        } else if (strncmp(arg, "--tls-key=", 10) == 0) {
            snprintf(zap_tls_key, sizeof(zap_tls_key), "%s", arg + 10);
        } else if ((strcasecmp(arg, "REQUIRE_PQ") == 0 || strcmp(arg, "--require-pq") == 0) && i + 1 < argc) {
            const char *val = ValkeyModule_StringPtrLen(argv[++i], NULL);
            if (!parse_bool_str(val, &zap_pure_pq)) {
                ValkeyModule_Log(ctx, "warning", "zap: invalid require-pq argument '%s' (fail-closed)", val);
                return VALKEYMODULE_ERR;
            }
        } else if (strncmp(arg, "--require-pq=", 13) == 0) {
            if (!parse_bool_str(arg + 13, &zap_pure_pq)) {
                ValkeyModule_Log(ctx, "warning", "zap: invalid require-pq argument '%s' (fail-closed)", arg);
                return VALKEYMODULE_ERR;
            }
        }
    }

    resolve_tls_defaults();

    /* Fail-closed: NEVER open a plaintext ZAP listener on :9653. */
    if (zap_tls_ca[0] == '\0' || zap_tls_cert[0] == '\0' || zap_tls_key[0] == '\0') {
        ValkeyModule_Log(ctx, "warning",
            "zap: Pure-PQ mTLS 1.3 requires CA, cert, and key (set ZAP_TLS_{CA,CERT,KEY} "
            "or mount %s/{ca.crt,tls.crt,tls.key}); refusing plaintext ZAP listener (fail-closed)",
            ZAP_DEFAULT_TLS_DIR);
        return VALKEYMODULE_ERR;
    }

    zap_ssl_ctx = init_pq_ssl_ctx(ctx);
    if (!zap_ssl_ctx) {
        return VALKEYMODULE_ERR;
    }

    zap_server_fd = socket(AF_INET, SOCK_STREAM, 0);
    if (zap_server_fd < 0) {
        ValkeyModule_Log(ctx, "warning", "zap: socket() failed: %s", strerror(errno));
        SSL_CTX_free(zap_ssl_ctx);
        zap_ssl_ctx = NULL;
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
        SSL_CTX_free(zap_ssl_ctx);
        zap_ssl_ctx = NULL;
        return VALKEYMODULE_ERR;
    }
    addr.sin_port = htons((uint16_t)zap_port);

    if (bind(zap_server_fd, (struct sockaddr *)&addr, sizeof(addr)) < 0) {
        ValkeyModule_Log(ctx, "warning", "zap: bind(%s:%d) failed: %s", zap_bind, zap_port, strerror(errno));
        close(zap_server_fd);
        zap_server_fd = -1;
        SSL_CTX_free(zap_ssl_ctx);
        zap_ssl_ctx = NULL;
        return VALKEYMODULE_ERR;
    }
    if (listen(zap_server_fd, 128) < 0) {
        ValkeyModule_Log(ctx, "warning", "zap: listen(%s:%d) failed: %s", zap_bind, zap_port, strerror(errno));
        close(zap_server_fd);
        zap_server_fd = -1;
        SSL_CTX_free(zap_ssl_ctx);
        zap_ssl_ctx = NULL;
        return VALKEYMODULE_ERR;
    }

    zap_running = 1;
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setstacksize(&attr, ZAP_THREAD_STACK_SIZE);
    int rc = pthread_create(&zap_thread, &attr, zap_listener_thread, NULL);
    pthread_attr_destroy(&attr);
    if (rc != 0) {
        zap_running = 0;
        close(zap_server_fd);
        zap_server_fd = -1;
        SSL_CTX_free(zap_ssl_ctx);
        zap_ssl_ctx = NULL;
        ValkeyModule_Log(ctx, "warning", "zap: failed to start listener thread");
        return VALKEYMODULE_ERR;
    }
    zap_thread_started = 1;

    ValkeyModule_Log(ctx, "notice",
        "zap: listening on %s:%d (Pure-PQ mTLS 1.3 %s, binary ZAP_MSG_KV_BIN=302, fail-closed)",
        zap_bind, zap_port,
        zap_pure_pq ? "MLKEM1024+ML-DSA" : "MLKEM1024:X25519MLKEM768");
    return VALKEYMODULE_OK;
}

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
    if (zap_ssl_ctx) {
        SSL_CTX_free(zap_ssl_ctx);
        zap_ssl_ctx = NULL;
    }
    ValkeyModule_Log(ctx, "notice", "zap: Pure-PQ mTLS 1.3 listener stopped");
    return VALKEYMODULE_OK;
}
