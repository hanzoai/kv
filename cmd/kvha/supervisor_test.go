// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/ha/adapters"
	"hanzo.ai/ha/lease"
)

type fakeKVAdmin struct {
	mu           sync.Mutex
	pingErr      error
	role         RoleInfo
	replicaOfs   []string
	configSets   []string
	configValues map[string]string
}

func newFakeKVAdmin() *fakeKVAdmin {
	return &fakeKVAdmin{
		role:         RoleInfo{Role: "master"},
		configValues: make(map[string]string),
	}
}

func (f *fakeKVAdmin) Ping(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pingErr
}

func (f *fakeKVAdmin) Role(_ context.Context) (RoleInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pingErr != nil {
		return RoleInfo{}, f.pingErr
	}
	return f.role, nil
}

func (f *fakeKVAdmin) ReplicaOf(_ context.Context, host string, port int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if host == "" || strings.EqualFold(host, "NO") || port <= 0 {
		f.replicaOfs = append(f.replicaOfs, "NO ONE")
		f.role = RoleInfo{Role: "master"}
		return nil
	}
	f.replicaOfs = append(f.replicaOfs, fmt.Sprintf("%s:%d", host, port))
	f.role = RoleInfo{Role: "slave", MasterHost: host, MasterPort: port, ReplState: "connected"}
	return nil
}

func (f *fakeKVAdmin) ConfigSet(_ context.Context, param, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.configSets = append(f.configSets, param+"="+value)
	f.configValues[param] = value
	return nil
}

func (f *fakeKVAdmin) configVal(param string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.configValues[param]
}

func (f *fakeKVAdmin) lastReplicaOf() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.replicaOfs) == 0 {
		return ""
	}
	return f.replicaOfs[len(f.replicaOfs)-1]
}

func testConfig(nodeID, advertiseAddr string) Config {
	return Config{
		NodeID:             nodeID,
		AdvertiseAddr:      advertiseAddr,
		LocalAddr:          "127.0.0.1:6379",
		Port:               6379,
		DataDir:            "/data",
		MasterName:         "hanzo-kv",
		MinReplicasToWrite: 1,
		ManagedProcess:     false,
		HAEndpoints:        []string{"127.0.0.1:9182"},
		LeaseKey:           CanonicalKVLeaseKey(),
		LeaseTTL:           15 * time.Second,
		RenewInterval:      5 * time.Second,
		HealthAddr:         ":8008",
	}
}

func TestCanonicalKVLeaseKey(t *testing.T) {
	dp, ok := adapters.DataPlaneByName("kv")
	if !ok {
		t.Fatal("expected canonical data plane 'kv' to exist")
	}
	if dp.LeaseKey != "/hanzo/ha/kv/master" {
		t.Fatalf("expected /hanzo/ha/kv/master, got %q", dp.LeaseKey)
	}
	if CanonicalKVLeaseKey() != dp.LeaseKey {
		t.Fatalf("CanonicalKVLeaseKey()=%q != DataPlaneByName('kv').LeaseKey=%q", CanonicalKVLeaseKey(), dp.LeaseKey)
	}
}

func TestLoadConfigRejectsSentinelEnvAndEnforcesStrictQuasar(t *testing.T) {
	env := map[string]string{
		"KV_NODE_ID":        "kv-0",
		"KV_ADVERTISE_ADDR": "kv-0.kv:6379",
		"SENTINEL_MASTER":   "mymaster",
	}
	rawEnv := []string{
		"KV_NODE_ID=kv-0",
		"KV_ADVERTISE_ADDR=kv-0.kv:6379",
		"SENTINEL_MASTER=mymaster",
	}
	_, err := LoadConfigFromEnv(func(k string) string { return env[k] }, rawEnv)
	if !errors.Is(err, ErrSentinelRejected) {
		t.Fatalf("expected ErrSentinelRejected, got %v", err)
	}

	// Clean config must construct StrictQuasar KVCoordinator (zero Sentinel).
	cleanEnv := map[string]string{
		"KV_NODE_ID":               "kv-0",
		"KV_ADVERTISE_ADDR":        "kv-0.kv:6379",
		"KV_MIN_REPLICAS_TO_WRITE": "2",
	}
	cfg, err := LoadConfigFromEnv(
		func(k string) string { return cleanEnv[k] },
		[]string{"KV_NODE_ID=kv-0", "KV_ADVERTISE_ADDR=kv-0.kv:6379", "KV_MIN_REPLICAS_TO_WRITE=2"},
	)
	if err != nil {
		t.Fatalf("LoadConfigFromEnv failed: %v", err)
	}
	if cfg.LeaseKey != "/hanzo/ha/kv/master" {
		t.Fatalf("expected canonical lease key /hanzo/ha/kv/master, got %q", cfg.LeaseKey)
	}
	if cfg.MinReplicasToWrite != 2 {
		t.Fatalf("expected MinReplicasToWrite=2, got %d", cfg.MinReplicasToWrite)
	}

	// Kubernetes service-link KV_PORT="tcp://..." must not override or fail startup.
	cleanEnv["KV_PORT"] = "tcp://10.43.253.192:6380"
	cfgLink, err := LoadConfigFromEnv(
		func(k string) string { return cleanEnv[k] },
		[]string{"KV_NODE_ID=kv-0", "KV_ADVERTISE_ADDR=kv-0.kv:6379"},
	)
	if err != nil {
		t.Fatalf("expected K8s service-link KV_PORT to be ignored, got %v", err)
	}
	if cfgLink.Port != defaultKVPort {
		t.Fatalf("expected default Port=%d when KV_PORT is K8s service link, got %d", defaultKVPort, cfgLink.Port)
	}
	cleanEnv["KV_PORT"] = "not-a-port"
	if _, err := LoadConfigFromEnv(func(k string) string { return cleanEnv[k] }, []string{"KV_NODE_ID=kv-0", "KV_ADVERTISE_ADDR=kv-0.kv:6379"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected invalid non-K8s KV_PORT to fail with ErrInvalidConfig, got %v", err)
	}
	delete(cleanEnv, "KV_PORT")

	store := lease.NewMemoryStore("quasar-test")
	sup, err := NewSupervisor(cfg, store, newFakeKVAdmin(), nil, SupervisorOptions{})
	if err != nil {
		t.Fatalf("NewSupervisor failed: %v", err)
	}
	if !sup.Coordinator().IsStrictQuasar() || !sup.Coordinator().IsNativeQuasar() {
		t.Fatal("expected KVCoordinator to run in StrictQuasar + NativeQuasar mode")
	}
	if _, _, err := sup.Coordinator().DiscoverSentinelMaster(); !errors.Is(err, adapters.ErrLegacyConsensusForbidden) {
		t.Fatalf("expected ErrLegacyConsensusForbidden from DiscoverSentinelMaster, got %v", err)
	}
}

func TestQuasarElectionPromotionAndRenewal(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	store := lease.NewMemoryStore("quasar-1")
	kv := newFakeKVAdmin()
	cfg := testConfig("kv-0", "kv-0.kv:6379")
	cfg.MinReplicasToWrite = 1

	sup, err := NewSupervisor(cfg, store, kv, nil, SupervisorOptions{Now: clock})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	if err := sup.ReconcileOnce(ctx); err != nil {
		t.Fatalf("initial ReconcileOnce: %v", err)
	}

	st := sup.Status()
	if st.Role != RolePrimary || !st.WriteAuthorized {
		t.Fatalf("expected RolePrimary & WriteAuthorized=true, got %+v", st)
	}
	if st.Epoch != 1 {
		t.Fatalf("expected Epoch=1, got %d", st.Epoch)
	}
	if st.Leader != "kv-0" {
		t.Fatalf("expected Leader=kv-0, got %q", st.Leader)
	}
	if kv.lastReplicaOf() != "NO ONE" {
		t.Fatalf("expected REPLICAOF NO ONE, got %q", kv.lastReplicaOf())
	}
	if got := kv.configVal("min-replicas-to-write"); got != "1" {
		t.Fatalf("expected min-replicas-to-write=1, got %q", got)
	}
	if got := kv.configVal("replica-read-only"); got != "yes" {
		t.Fatalf("expected replica-read-only=yes, got %q", got)
	}

	// Renew before TTL expiry keeps Epoch=1 and extends ExpiresAt.
	now = now.Add(5 * time.Second)
	if err := sup.ReconcileOnce(ctx); err != nil {
		t.Fatalf("renewal ReconcileOnce: %v", err)
	}
	st = sup.Status()
	if st.Role != RolePrimary || !st.WriteAuthorized || st.Epoch != 1 {
		t.Fatalf("unexpected status after renewal: %+v", st)
	}
	rec, err := store.Get(ctx, cfg.LeaseKey)
	if err != nil || !rec.Exists {
		t.Fatalf("expected lease in store, err=%v", err)
	}
	if !rec.Lease.ExpiresAt.Equal(now.Add(cfg.LeaseTTL)) {
		t.Fatalf("expected extended expiry %v, got %v", now.Add(cfg.LeaseTTL), rec.Lease.ExpiresAt)
	}
}

func TestQuorumLossFailClosedDemotion(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	store := lease.NewMemoryStore("quasar-1")
	kv := newFakeKVAdmin()
	sup, err := NewSupervisor(testConfig("kv-0", "kv-0.kv:6379"), store, kv, nil, SupervisorOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	if err := sup.ReconcileOnce(ctx); err != nil {
		t.Fatalf("initial election failed: %v", err)
	}
	if !sup.Status().WriteAuthorized {
		t.Fatal("expected WriteAuthorized=true after winning Quasar lease")
	}

	// Simulate Quasar consensus quorum loss.
	store.SetAvailable(false)
	err = sup.ReconcileOnce(ctx)
	if !errors.Is(err, lease.ErrQuorumLost) {
		t.Fatalf("expected ErrQuorumLost on unavailable store, got %v", err)
	}

	st := sup.Status()
	if st.WriteAuthorized {
		t.Fatal("stale leader MUST revoke WriteAuthorized on quorum loss (fail-closed)")
	}
	if st.Role != RoleDemoted {
		t.Fatalf("expected RoleDemoted on quorum loss, got %s", st.Role)
	}
	if got := kv.configVal("min-replicas-to-write"); got != strconv.Itoa(fencedMinReplicasToWrite) {
		t.Fatalf("expected fail-closed fence min-replicas-to-write=%d, got %q", fencedMinReplicasToWrite, got)
	}
	if got := kv.configVal("replica-read-only"); got != "yes" {
		t.Fatalf("expected replica-read-only=yes on fail-closed demotion, got %q", got)
	}
}

func TestFailoverMonotonicEpochAndStaleMasterDemotion(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	store := lease.NewMemoryStore("quasar-cluster")
	kv0 := newFakeKVAdmin()
	kv1 := newFakeKVAdmin()

	sup0, err := NewSupervisor(testConfig("kv-0", "kv-0.kv:6379"), store, kv0, nil, SupervisorOptions{Now: clock})
	if err != nil {
		t.Fatalf("NewSupervisor kv-0: %v", err)
	}
	sup1, err := NewSupervisor(testConfig("kv-1", "kv-1.kv:6379"), store, kv1, nil, SupervisorOptions{Now: clock})
	if err != nil {
		t.Fatalf("NewSupervisor kv-1: %v", err)
	}

	// kv-0 wins epoch 1; kv-1 becomes replica following kv-0.
	if err := sup0.ReconcileOnce(ctx); err != nil {
		t.Fatalf("sup0 bootstrap: %v", err)
	}
	if err := sup1.ReconcileOnce(ctx); err != nil {
		t.Fatalf("sup1 follow: %v", err)
	}
	if sup0.Status().Role != RolePrimary || sup0.Status().Epoch != 1 {
		t.Fatalf("expected kv-0 primary epoch 1, got %+v", sup0.Status())
	}
	if sup1.Status().Role != RoleReplica || sup1.Status().WriteAuthorized {
		t.Fatalf("expected kv-1 replica writeAuthorized=false, got %+v", sup1.Status())
	}
	if kv1.lastReplicaOf() != "kv-0.kv:6379" {
		t.Fatalf("expected kv-1 REPLICAOF kv-0.kv:6379, got %q", kv1.lastReplicaOf())
	}

	// Advance clock past TTL (simulating kv-0 freeze/partition); kv-1 wins epoch 2!
	now = now.Add(20 * time.Second)
	if err := sup1.ReconcileOnce(ctx); err != nil {
		t.Fatalf("sup1 failover: %v", err)
	}
	st1 := sup1.Status()
	if st1.Role != RolePrimary || !st1.WriteAuthorized || st1.Epoch != 2 {
		t.Fatalf("expected kv-1 promoted to primary epoch 2, got %+v", st1)
	}
	if kv1.lastReplicaOf() != "NO ONE" {
		t.Fatalf("expected kv-1 REPLICAOF NO ONE after promotion, got %q", kv1.lastReplicaOf())
	}

	// Former master kv-0 wakes up -> sees kv-1 at epoch 2 -> fail-closed demote + follow kv-1.
	if err := sup0.ReconcileOnce(ctx); err != nil {
		t.Fatalf("sup0 rejoin: %v", err)
	}
	st0 := sup0.Status()
	if st0.WriteAuthorized || st0.Role != RoleReplica || st0.Epoch != 2 || st0.Leader != "kv-1" {
		t.Fatalf("expected former master kv-0 demoted to replica of kv-1 at epoch 2, got %+v", st0)
	}
	if kv0.lastReplicaOf() != "kv-1.kv:6379" {
		t.Fatalf("expected kv-0 REPLICAOF kv-1.kv:6379, got %q", kv0.lastReplicaOf())
	}
}

type staleReadStore struct {
	rec lease.Record
}

func (s staleReadStore) Get(_ context.Context, _ string) (lease.Record, error) {
	return s.rec, nil
}
func (s staleReadStore) Create(_ context.Context, _ string, _ lease.WriterLease) (bool, lease.Record, error) {
	return false, s.rec, nil
}
func (s staleReadStore) CompareAndSwap(_ context.Context, _ string, _ int64, _ lease.WriterLease) (bool, lease.Record, error) {
	return false, s.rec, nil
}

func TestStaleEpochReadFailsClosed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	stale := staleReadStore{
		rec: lease.Record{
			Exists: true,
			ModRev: 1,
			Lease: lease.WriterLease{
				Key:       CanonicalKVLeaseKey(),
				Node:      "kv-0",
				Addr:      "kv-0.kv:6379",
				Epoch:     1,
				ExpiresAt: now.Add(30 * time.Second),
			},
		},
	}
	kv := newFakeKVAdmin()
	sup, err := NewSupervisor(testConfig("kv-0", "kv-0.kv:6379"), stale, kv, nil, SupervisorOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	// Simulate supervisor previously observing epoch 3.
	sup.mu.Lock()
	sup.role = RolePrimary
	sup.writeAuthorized = true
	sup.highWaterEpoch = 3
	sup.mu.Unlock()

	err = sup.ReconcileOnce(ctx)
	if !errors.Is(err, lease.ErrStaleEpoch) {
		t.Fatalf("expected ErrStaleEpoch on regressive epoch read, got %v", err)
	}
	if sup.Status().WriteAuthorized || sup.Status().Role != RoleDemoted {
		t.Fatalf("expected fail-closed demotion on stale epoch, got %+v", sup.Status())
	}
}

func TestHealthHTTPServerEndpoints(t *testing.T) {
	ctx := context.Background()
	store := lease.NewMemoryStore("quasar-http")
	sup, err := NewSupervisor(testConfig("kv-0", "kv-0.kv:6379"), store, newFakeKVAdmin(), nil, SupervisorOptions{
		PQZAPEnabled: true,
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	handler := newHealthHandler(sup)

	// Before election: all probes 503.
	for _, path := range []string{"/primary", "/replica", "/healthz"} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("before election %s expected 503, got %d", path, rr.Code)
		}
	}

	// After winning election: /primary=200, /healthz=200 JSON, /replica=503.
	if err := sup.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/primary", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("/primary expected 200, got %d", rr.Code)
	}

	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/replica", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("/replica expected 503 on primary, got %d", rr.Code)
	}

	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("/healthz expected 200, got %d", rr.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /healthz JSON: %v", err)
	}
	if payload["node"] != "kv-0" || payload["role"] != "primary" || payload["leader"] != "kv-0" || payload["pq_zap_enabled"] != true {
		t.Fatalf("unexpected /healthz JSON payload: %v", payload)
	}
	if payload["epoch"] != float64(1) {
		t.Fatalf("expected epoch=1 in /healthz JSON, got %v", payload["epoch"])
	}
}

func TestRESPClientWireProtocol(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var (
		mu       sync.Mutex
		seenCmds [][]string
	)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				w := bufio.NewWriter(c)
				for {
					val, err := readRESPValue(r)
					if err != nil {
						return
					}
					args := make([]string, len(val.arr))
					for i, a := range val.arr {
						args[i] = a.str
					}
					mu.Lock()
					seenCmds = append(seenCmds, args)
					mu.Unlock()

					switch strings.ToUpper(args[0]) {
					case "AUTH":
						_, _ = w.WriteString("+OK\r\n")
					case "PING":
						_, _ = w.WriteString("+PONG\r\n")
					case "ROLE":
						_, _ = w.WriteString("*3\r\n$6\r\nmaster\r\n:42\r\n*2\r\n*3\r\n$9\r\n10.0.0.11\r\n$4\r\n6379\r\n$2\r\n42\r\n*3\r\n$9\r\n10.0.0.12\r\n$4\r\n6379\r\n$2\r\n42\r\n")
					case "REPLICAOF", "CONFIG":
						_, _ = w.WriteString("+OK\r\n")
					default:
						_, _ = w.WriteString("-ERR unknown\r\n")
					}
					_ = w.Flush()
				}
			}(conn)
		}
	}()

	ctx := context.Background()
	// Test 1-arg AUTH + PING + ROLE.
	c1 := NewRESPClient(ln.Addr().String(), "", "secret-pass")
	if err := c1.Ping(ctx); err != nil {
		t.Fatalf("1-arg AUTH Ping: %v", err)
	}
	info, err := c1.Role(ctx)
	if err != nil {
		t.Fatalf("Role: %v", err)
	}
	if info.Role != "master" || info.ConnectedReplicas != 2 || info.ReplOffset != 42 {
		t.Fatalf("unexpected RoleInfo: %+v", info)
	}

	// Test 2-arg AUTH + REPLICAOF + CONFIG SET.
	c2 := NewRESPClient(ln.Addr().String(), "admin", "secret-pass")
	if err := c2.ReplicaOf(ctx, "NO", 0); err != nil {
		t.Fatalf("ReplicaOf NO ONE: %v", err)
	}
	if err := c2.ReplicaOf(ctx, "kv-1.kv", 6379); err != nil {
		t.Fatalf("ReplicaOf host port: %v", err)
	}
	if err := c2.ConfigSet(ctx, "min-replicas-to-write", "1"); err != nil {
		t.Fatalf("ConfigSet: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawAuth1, sawAuth2 bool
	for _, cmd := range seenCmds {
		if len(cmd) == 2 && cmd[0] == "AUTH" && cmd[1] == "secret-pass" {
			sawAuth1 = true
		}
		if len(cmd) == 3 && cmd[0] == "AUTH" && cmd[1] == "admin" && cmd[2] == "secret-pass" {
			sawAuth2 = true
		}
	}
	if !sawAuth1 || !sawAuth2 {
		t.Fatalf("expected both 1-arg and 2-arg AUTH commands, saw=%v", seenCmds)
	}
	_ = c1.Close()
	_ = c2.Close()
}

func TestRESPClientPersistentPoolReconnectAndEdgeValues(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var (
		mu          sync.Mutex
		accepts     int
		activeConns []net.Conn
		largeVal    = strings.Repeat("Z", 8192)
	)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepts++
			activeConns = append(activeConns, conn)
			mu.Unlock()
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				w := bufio.NewWriter(c)
				for {
					val, err := readRESPValue(r)
					if err != nil || val.kind != '*' || len(val.arr) == 0 {
						return
					}
					switch strings.ToUpper(val.arr[0].str) {
					case "PING":
						_, _ = w.WriteString("+PONG\r\n")
					case "BIG":
						_, _ = fmt.Fprintf(w, "$%d\r\n%s\r\n", len(largeVal), largeVal)
					case "EMPTY":
						_, _ = w.WriteString("$0\r\n\r\n")
					case "NULL":
						_, _ = w.WriteString("$-1\r\n")
					case "NEG":
						_, _ = w.WriteString(":-42\r\n")
					case "ERRCMD":
						_, _ = w.WriteString("-ERR synthetic\r\n")
					default:
						_, _ = w.WriteString("+OK\r\n")
					}
					if err := w.Flush(); err != nil {
						return
					}
				}
			}(conn)
		}
	}()

	ctx := context.Background()
	c := NewRESPClient(ln.Addr().String(), "", "")
	defer c.Close()

	// Multiple commands must reuse ONE persistent connection.
	for i := 0; i < 5; i++ {
		if err := c.Ping(ctx); err != nil {
			t.Fatalf("Ping %d: %v", i, err)
		}
	}
	if v, err := c.Do(ctx, "BIG"); err != nil || v.str != largeVal {
		t.Fatalf("BIG reply mismatch: len=%d err=%v", len(v.str), err)
	}
	if v, err := c.Do(ctx, "EMPTY"); err != nil || v.str != "" || v.isNull {
		t.Fatalf("EMPTY reply mismatch: %+v err=%v", v, err)
	}
	if v, err := c.Do(ctx, "NULL"); err != nil || !v.isNull {
		t.Fatalf("NULL reply mismatch: %+v err=%v", v, err)
	}
	if v, err := c.Do(ctx, "NEG"); err != nil || v.num != -42 {
		t.Fatalf("NEG reply mismatch: %+v err=%v", v, err)
	}
	if _, err := c.Do(ctx, "ERRCMD"); err == nil || !strings.Contains(err.Error(), "synthetic") {
		t.Fatalf("expected synthetic error, got %v", err)
	}
	// Connection should remain usable after a protocol error without redialing.
	if err := c.Ping(ctx); err != nil {
		t.Fatalf("Ping after protocol error: %v", err)
	}

	mu.Lock()
	gotAccepts := accepts
	conns := append([]net.Conn(nil), activeConns...)
	mu.Unlock()
	if gotAccepts != 1 {
		t.Fatalf("expected exactly 1 persistent connection, got %d accepts", gotAccepts)
	}

	// Drop server side -> next Ping must transparently reconnect once.
	for _, conn := range conns {
		_ = conn.Close()
	}
	time.Sleep(15 * time.Millisecond)

	if err := c.Ping(ctx); err != nil {
		t.Fatalf("Ping after peer disconnect failed: %v", err)
	}
	mu.Lock()
	gotAccepts = accepts
	mu.Unlock()
	if gotAccepts != 2 {
		t.Fatalf("expected 2 accepts after single transparent reconnect, got %d", gotAccepts)
	}
}
