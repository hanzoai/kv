#!/bin/sh
# kvha — Hanzo KV native Quasar HA + strict Post-Quantum ZAP supervisor entrypoint.
#
# Runs local Hanzo KV (`kvd`) under `hanzo-kv-ha`, backed directly by
# `hanzoai/ha` Quasar consensus (`hanzod` Pure-PQ binary ZAP on 127.0.0.1:9182 by default):
#   - Unified Quasar master lease (/hanzo/ha/kv/master, StrictQuasar=true, zero Sentinel, zero gRPC)
#   - Monotonic epoch fencing + fail-closed demotion (REPLICAOF / min-replicas-to-write=999)
#   - Strict Pure-PQ ZAP gateway (TLS 1.3 + ML-KEM-1024 + ML-DSA-65) fronting loopback kvd ZAP
#   - HTTP role/health probes on KV_HA_HEALTH_ADDR (default :8008): /primary, /replica, /healthz
#
# Only canonical KV_* and HANZO_HA_* environment variables are accepted.
# Legacy SENTINEL_* environment variables are rejected fail-closed by hanzo-kv-ha.
set -eu

: "${KV_NODE_ID:?KV_NODE_ID is required}"
: "${KV_ADVERTISE_ADDR:?KV_ADVERTISE_ADDR is required}"

export KV_DATA_DIR="${KV_DATA_DIR:-/data}"
export KV_PORT="${KV_PORT:-6379}"
if [ -z "${KV_LOCAL_ADDR:-}" ]; then
    if [ "${KV_PORT}" = "0" ] && [ -n "${KV_TLS_PORT:-}" ] && [ "${KV_TLS_PORT}" != "0" ]; then
        export KV_LOCAL_ADDR="tls://127.0.0.1:${KV_TLS_PORT}"
    else
        export KV_LOCAL_ADDR="127.0.0.1:${KV_PORT}"
    fi
fi
export KV_MIN_REPLICAS_TO_WRITE="${KV_MIN_REPLICAS_TO_WRITE:-1}"
export HANZO_HA_ENDPOINTS="${HANZO_HA_ENDPOINTS:-127.0.0.1:9182}"
export HANZO_HA_LEASE_KEY="${HANZO_HA_LEASE_KEY:-/hanzo/ha/kv/master}"
export HANZO_HA_LEASE_TTL="${HANZO_HA_LEASE_TTL:-15s}"
export HANZO_HA_RENEW_INTERVAL="${HANZO_HA_RENEW_INTERVAL:-5s}"
export KV_HA_HEALTH_ADDR="${KV_HA_HEALTH_ADDR:-:8008}"
export KV_ZAP_BACKEND_ADDR="${KV_ZAP_BACKEND_ADDR:-127.0.0.1:9654}"

if [ -n "${KV_ZAP_PQ_LISTEN:-}" ] && [ "${KV_ZAP_PQ_LISTEN}" != "off" ] && [ "${KV_ZAP_PQ_LISTEN}" != "none" ]; then
    export KV_ZAP_BIND="${KV_ZAP_BIND:-127.0.0.1}"
fi

mkdir -p "$KV_DATA_DIR"

exec /usr/local/bin/hanzo-kv-ha "$@"
