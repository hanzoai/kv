// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"hanzo.ai/ha/lease"
)

type mockQKNode struct {
	data    []byte
	version int32
}

type mockQuasarKeeper struct {
	ln    net.Listener
	mu    sync.Mutex
	nodes map[string]*mockQKNode
	zxid  int64
}

func startMockQuasarKeeper(t *testing.T) *mockQuasarKeeper {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock quasarkeeper: %v", err)
	}
	m := &mockQuasarKeeper{
		ln: ln,
		nodes: map[string]*mockQKNode{
			"/": {version: 0},
		},
	}
	go m.acceptLoop()
	t.Cleanup(func() { _ = ln.Close() })
	return m
}

func (m *mockQuasarKeeper) addr() string { return m.ln.Addr().String() }

func (m *mockQuasarKeeper) acceptLoop() {
	for {
		c, err := m.ln.Accept()
		if err != nil {
			return
		}
		go m.serveConn(c)
	}
}

func (m *mockQuasarKeeper) serveConn(c net.Conn) {
	defer c.Close()
	// Handshake
	if _, err := readFrame(c); err != nil {
		return
	}
	var hs bytes.Buffer
	writeInt32(&hs, 36)
	writeInt32(&hs, 0)
	writeInt32(&hs, 15000)
	writeInt64(&hs, 1)
	writeInt32(&hs, 16)
	hs.Write(make([]byte, 16))
	if _, err := c.Write(hs.Bytes()); err != nil {
		return
	}

	for {
		frame, err := readFrame(c)
		if err != nil {
			return
		}
		if len(frame) < 8 {
			return
		}
		xid := int32(binary.BigEndian.Uint32(frame[0:4]))
		op := int32(binary.BigEndian.Uint32(frame[4:8]))
		body := frame[8:]

		var reply bytes.Buffer
		var errCode int32

		m.mu.Lock()
		m.zxid++
		zxid := m.zxid

		switch op {
		case qkOpClose:
			m.mu.Unlock()
			return
		case qkOpGet:
			pBytes, _, err := readBytes(body)
			if err != nil {
				errCode = -8
			} else if n, ok := m.nodes[string(pBytes)]; !ok {
				errCode = qkErrNoNode
			} else {
				writeBytes(&reply, n.data)
				writeMockStat(&reply, n.version)
			}
		case qkOpCreate:
			pBytes, rest, err := readBytes(body)
			if err != nil {
				errCode = -8
			} else {
				data, _, err := readBytes(rest)
				if err != nil {
					errCode = -8
				} else {
					path := string(pBytes)
					if _, exists := m.nodes[path]; exists {
						errCode = qkErrNodeExists
					} else {
						cp := make([]byte, len(data))
						copy(cp, data)
						m.nodes[path] = &mockQKNode{data: cp, version: 0}
						writeString(&reply, path)
					}
				}
			}
		case qkOpSet:
			pBytes, rest, err := readBytes(body)
			if err != nil {
				errCode = -8
			} else {
				data, rest2, err := readBytes(rest)
				if err != nil || len(rest2) < 4 {
					errCode = -8
				} else {
					wantVer := int32(binary.BigEndian.Uint32(rest2[0:4]))
					path := string(pBytes)
					n, ok := m.nodes[path]
					if !ok {
						errCode = qkErrNoNode
					} else if wantVer != -1 && n.version != wantVer {
						errCode = qkErrBadVersion
					} else {
						cp := make([]byte, len(data))
						copy(cp, data)
						n.data = cp
						n.version++
						writeMockStat(&reply, n.version)
					}
				}
			}
		case qkOpRemove:
			pBytes, rest, err := readBytes(body)
			if err != nil || len(rest) < 4 {
				errCode = -8
			} else {
				path := string(pBytes)
				if _, ok := m.nodes[path]; !ok {
					errCode = qkErrNoNode
				} else {
					delete(m.nodes, path)
				}
			}
		default:
			errCode = -6
		}
		m.mu.Unlock()

		var out bytes.Buffer
		writeInt32(&out, int32(16+reply.Len()))
		writeInt32(&out, xid)
		writeInt64(&out, zxid)
		writeInt32(&out, errCode)
		out.Write(reply.Bytes())
		if _, err := c.Write(out.Bytes()); err != nil && err != io.EOF {
			return
		}
	}
}

func writeMockStat(b *bytes.Buffer, version int32) {
	var stat [qkStatWireBytes]byte
	binary.BigEndian.PutUint32(stat[32:36], uint32(version))
	b.Write(stat[:])
}

func TestQuasarKeeperStore_CRUDAndCAS(t *testing.T) {
	srv := startMockQuasarKeeper(t)
	store := NewQuasarKeeperStore([]string{"127.0.0.1:1", srv.addr()}, 10*time.Second)
	store.dialTimeout = 2 * time.Second
	defer store.Close()

	ctx := context.Background()
	key := "/hanzo/ha/kv/master"

	// 1. Missing key
	rec, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get missing: %v", err)
	}
	if rec.Exists {
		t.Fatalf("expected Exists=false for missing key")
	}

	// 2. Create atomically (auto-creates parent dirs)
	l1 := lease.WriterLease{
		Key:       key,
		Node:      "kv-0",
		Addr:      "kv-0.kv-headless.hanzo.svc.cluster.local:6380",
		Epoch:     1,
		TTLSec:    15,
		ExpiresAt: time.Now().Add(15 * time.Second).UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	ok, rec1, err := store.Create(ctx, key, l1)
	if err != nil || !ok || !rec1.Exists || rec1.ModRev != 0 {
		t.Fatalf("Create l1 failed: ok=%v rec=%+v err=%v", ok, rec1, err)
	}

	// 3. Duplicate Create loses cleanly and returns current record
	lDup := l1
	lDup.Node = "kv-1"
	ok, cur, err := store.Create(ctx, key, lDup)
	if err != nil || ok || !cur.Exists || cur.Lease.Node != "kv-0" {
		t.Fatalf("duplicate Create expected false/kv-0: ok=%v cur=%+v err=%v", ok, cur, err)
	}

	// 4. CompareAndSwap with wrong ModRev fails cleanly
	l2 := l1
	l2.Node = "kv-1"
	l2.Epoch = 2
	ok, cur, err = store.CompareAndSwap(ctx, key, 99, l2)
	if err != nil || ok || cur.ModRev != 0 || cur.Lease.Node != "kv-0" {
		t.Fatalf("stale CAS expected false/rev=0: ok=%v cur=%+v err=%v", ok, cur, err)
	}

	// 5. CompareAndSwap with matching ModRev succeeds and advances version
	ok, rec2, err := store.CompareAndSwap(ctx, key, rec1.ModRev, l2)
	if err != nil || !ok || rec2.ModRev != 1 || rec2.Lease.Epoch != 2 {
		t.Fatalf("valid CAS failed: ok=%v rec=%+v err=%v", ok, rec2, err)
	}

	// 6. Get reads back updated lease
	got, err := store.Get(ctx, key)
	if err != nil || !got.Exists || got.ModRev != 1 || got.Lease.Node != "kv-1" || got.Lease.Epoch != 2 {
		t.Fatalf("Get after CAS mismatch: got=%+v err=%v", got, err)
	}

	// 7. Delete cleans up
	if err := store.Delete(ctx, key, -1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	gone, err := store.Get(ctx, key)
	if err != nil || gone.Exists {
		t.Fatalf("expected deleted key gone: %+v err=%v", gone, err)
	}
}

func TestLoadConfigFromEnv_QuasarKeeperEndpoints(t *testing.T) {
	env := map[string]string{
		"KV_NODE_ID":                    "kv-0",
		"KV_ADVERTISE_ADDR":             "kv-0.kv-headless.hanzo.svc.cluster.local:6380",
		"HANZO_QUASAR_KEEPER_ENDPOINTS": "quasarkeeper-0.quasarkeeper-headless.hanzo.svc.cluster.local:9181,quasarkeeper-1.quasarkeeper-headless.hanzo.svc.cluster.local:9181",
	}
	cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] }, nil)
	if err != nil {
		t.Fatalf("LoadConfigFromEnv: %v", err)
	}
	if len(cfg.QuasarKeeperEndpoints) != 2 {
		t.Fatalf("expected 2 quasarkeeper endpoints, got %v", cfg.QuasarKeeperEndpoints)
	}
}

func TestQuasarKeeperStore_LiveCluster(t *testing.T) {
	addr := os.Getenv("QUASARKEEPER_LIVE_ADDR")
	if addr == "" {
		t.Skip("set QUASARKEEPER_LIVE_ADDR to run live cluster QuasarKeeper wire test")
	}
	store := NewQuasarKeeperStore([]string{addr}, 10*time.Second)
	defer store.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	key := fmt.Sprintf("/hanzo/ha/kv-selftest-%d", time.Now().UnixNano())
	defer func() { _ = store.Delete(context.Background(), key, -1) }()

	l1 := lease.WriterLease{
		Key:       key,
		Node:      "kv-selftest-0",
		Addr:      "127.0.0.1:6380",
		Epoch:     1,
		TTLSec:    15,
		ExpiresAt: time.Now().Add(15 * time.Second).UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	ok, rec1, err := store.Create(ctx, key, l1)
	if err != nil || !ok || !rec1.Exists {
		t.Fatalf("live Create failed: ok=%v rec=%+v err=%v", ok, rec1, err)
	}
	l2 := l1
	l2.Node = "kv-selftest-1"
	l2.Epoch = 2
	ok, rec2, err := store.CompareAndSwap(ctx, key, rec1.ModRev, l2)
	if err != nil || !ok || rec2.ModRev != rec1.ModRev+1 {
		t.Fatalf("live CAS failed: ok=%v rec=%+v err=%v", ok, rec2, err)
	}
	ok, _, err = store.CompareAndSwap(ctx, key, rec1.ModRev, l2)
	if err != nil || ok {
		t.Fatalf("live stale CAS should fail: ok=%v err=%v", ok, err)
	}
	if err := store.Delete(ctx, key, -1); err != nil {
		t.Fatalf("live Delete failed: %v", err)
	}
	t.Logf("LIVE QUASARKEEPER OK: Create(rev=%d) -> CAS(rev=%d) -> StaleRejected -> Delete", rec1.ModRev, rec2.ModRev)
}
