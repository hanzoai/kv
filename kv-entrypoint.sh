#!/bin/sh
# kv-entrypoint.sh — Hanzo KV entrypoint with native Pure-PQ mTLS 1.3 ZAP (:9653).
#
# Environment knobs:
#   KV_ZAP_ONLY=true            Disable plaintext RESP listener (--port 0); serve
#                               Pure-PQ mTLS 1.3 binary ZAP on :9653 exclusively.
#   HANZO_ZAP_REQUIRE_PQ=true   Require Pure-PQ mTLS 1.3 (MLKEM1024 + ML-DSA) on :9653
#                               and ensure zap.so is loaded (fail-closed if certs absent).
#   KV_ZAP_GO127_COMPAT=true    Front kvd's OpenSSL zap.so (127.0.0.1:9654) with
#                               hanzo-kv-ha --zap-gateway on :9653 (Pure-PQ mTLS 1.3 on
#                               both hops, zero plaintext) so Go 1.27 clients running
#                               default tlsauth=all interoperate cleanly (Go #84037).
#   KV_ZAP_MODULE_PATH          Override zap.so path (default: /usr/lib/kv/modules/zap.so).
#   ZAP_TLS_{CA,CERT,KEY}       Override Pure-PQ mTLS 1.3 cert paths (default directory:
#                               /etc/hanzo/pq-zap-tls/{ca.crt,tls.crt,tls.key}).
#
# During rolling upgrade, leave KV_ZAP_ONLY unset so kvd dual-listens on RESP (:6380/:6379)
# and Pure-PQ mTLS 1.3 ZAP (:9653). Once clients cut over to :9653, set KV_ZAP_ONLY=true
# (or pass --port 0) to eliminate plaintext RESP completely.
set -eu

ZAP_MOD="${KV_ZAP_MODULE_PATH:-/usr/lib/kv/modules/zap.so}"
TLS_DIR="${HANZO_PQ_TLS_DIR:-/etc/hanzo/pq-zap-tls}"

is_true() {
    case "$(printf '%s' "${1:-}" | tr '[:upper:]' '[:lower:]')" in
        1|true|yes|on) return 0 ;;
        *) return 1 ;;
    esac
}

has_flag() {
    flag="$1"
    shift
    for a in "$@"; do
        if [ "$a" = "$flag" ]; then
            return 0
        fi
    done
    return 1
}

# Allow invoking non-kvd utility commands directly (e.g. kv, kv-cli, kvha, sh).
if [ "$#" -gt 0 ]; then
    case "$1" in
        -*) ;;
        kvd|kv-server|hanzo-kv)
            shift
            ;;
        *)
            if command -v "$1" >/dev/null 2>&1; then
                exec "$@"
            fi
            ;;
    esac
fi

zap_requested=0
if is_true "${KV_ZAP_ONLY:-}" || is_true "${HANZO_ZAP_REQUIRE_PQ:-}" ||
   is_true "${KV_ZAP_GO127_COMPAT:-}" ||
   [ -n "${ZAP_TLS_CERT:-}" ] || [ -n "${KV_ZAP_TLS_CERT:-}" ] || [ -n "${HANZO_ZAP_TLS_CERT:-}" ] ||
   [ -r "${TLS_DIR}/tls.crt" ]; then
    zap_requested=1
fi

if [ "$zap_requested" -eq 1 ] && ! has_flag "--loadmodule" "$@"; then
    set -- "$@" --loadmodule "$ZAP_MOD"
fi
if is_true "${KV_ZAP_ONLY:-}"; then
    set -- "$@" --port 0
fi

# Optional Go 1.27 compatibility front-end (Pure-PQ mTLS 1.3 on BOTH :9653 and
# loopback 127.0.0.1:9654 — zero plaintext anywhere).
if [ "$zap_requested" -eq 1 ] && is_true "${KV_ZAP_GO127_COMPAT:-}" && [ -x /usr/local/bin/hanzo-kv-ha ]; then
    ZAP_EXT_PORT="${KV_ZAP_PORT:-9653}"
    ZAP_INT_PORT="${KV_ZAP_BACKEND_PORT:-9654}"
    export KV_ZAP_PQ_LISTEN="${KV_ZAP_BIND:-}:${ZAP_EXT_PORT}"
    export KV_ZAP_BACKEND_ADDR="127.0.0.1:${ZAP_INT_PORT}"
    export KV_ZAP_BIND="127.0.0.1"
    export KV_ZAP_PORT="${ZAP_INT_PORT}"

    /usr/local/bin/kvd "$@" &
    KVD_PID=$!
    GODEBUG=tlsauth=pq /usr/local/bin/hanzo-kv-ha --zap-gateway &
    GW_PID=$!
    trap 'kill -TERM "$GW_PID" "$KVD_PID" 2>/dev/null || true' INT TERM
    wait "$KVD_PID"
    rc=$?
    kill -TERM "$GW_PID" 2>/dev/null || true
    wait "$GW_PID" 2>/dev/null || true
    exit "$rc"
fi

exec /usr/local/bin/kvd "$@"
