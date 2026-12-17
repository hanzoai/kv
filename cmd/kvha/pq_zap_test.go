// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/ha/kine"
	"hanzo.ai/ha/lease"
	"zap-proto.io/go/transport"
)

func generateTestCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "kvha-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		IsCA:         true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)

	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        parsed,
	}, pool
}

func startMockZAPBackend(t *testing.T) (addr string, hits *atomic.Int64, cleanup func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock ZAP backend: %v", err)
	}
	var count atomic.Int64
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			count.Add(1)
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				n, err := c.Read(buf)
				if err != nil && n == 0 {
					return
				}
				resp := append([]byte("ZAP\x00OK:"), buf[:n]...)
				_, _ = c.Write(resp)
			}(conn)
		}
	}()
	return ln.Addr().String(), &count, func() { _ = ln.Close() }
}

func TestPQZAPGatewayPositiveEndToEnd(t *testing.T) {
	backendAddr, backendHits, stopBackend := startMockZAPBackend(t)
	defer stopBackend()

	cert, pool := generateTestCert(t)
	gw, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:      "127.0.0.1:0",
		BackendAddr:     backendAddr,
		TLSConfig:       &tls.Config{Certificates: []tls.Certificate{cert}},
		FenceWrites:     true,
		WriteAuthorized: func() bool { return true },
	})
	if err != nil {
		t.Fatalf("NewPQZAPGateway: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() { serveDone <- gw.Serve(ctx) }()
	defer func() {
		cancel()
		_ = gw.Close()
		<-serveDone
	}()

	clientTLS := transport.PQTLSConfig(&tls.Config{
		RootCAs:    pool,
		ServerName: "localhost",
	})
	conn, err := tls.Dial("tcp", gw.Addr().String(), clientTLS)
	if err != nil {
		t.Fatalf("PQ TLS dial failed: %v", err)
	}
	defer conn.Close()

	state := conn.ConnectionState()
	if err := transport.VerifyPQTLSState(&state); err != nil {
		t.Fatalf("VerifyPQTLSState failed on PQ connection: %v", err)
	}
	if state.Version != tls.VersionTLS13 || state.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("expected TLS 1.3 + X25519MLKEM768, got version=0x%x curve=%v", state.Version, state.CurveID)
	}

	reqFrame := []byte("ZAP\x00/set {\"key\":\"k\",\"value\":\"v\"}")
	if _, err := conn.Write(reqFrame); err != nil {
		t.Fatalf("write ZAP frame: %v", err)
	}
	reply, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read ZAP response: %v", err)
	}
	want := append([]byte("ZAP\x00OK:"), reqFrame...)
	if !bytes.Equal(reply, want) {
		t.Fatalf("unexpected proxied ZAP response: got %q, want %q", reply, want)
	}
	if backendHits.Load() != 1 {
		t.Fatalf("expected 1 backend hit, got %d", backendHits.Load())
	}
}

func TestPQZAPGatewayRejectsClassicalOnlyClients(t *testing.T) {
	backendAddr, backendHits, stopBackend := startMockZAPBackend(t)
	defer stopBackend()

	cert, pool := generateTestCert(t)
	gw, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:  "127.0.0.1:0",
		BackendAddr: backendAddr,
		TLSConfig:   &tls.Config{Certificates: []tls.Certificate{cert}},
	})
	if err != nil {
		t.Fatalf("NewPQZAPGateway: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() { serveDone <- gw.Serve(ctx) }()
	defer func() {
		cancel()
		_ = gw.Close()
		<-serveDone
	}()

	curves := []struct {
		name  string
		curve tls.CurveID
	}{
		{"X25519-classical", tls.X25519},
		{"CurveP256-classical", tls.CurveP256},
	}

	for _, tc := range curves {
		t.Run(tc.name, func(t *testing.T) {
			classicalCfg := &tls.Config{
				RootCAs:          pool,
				ServerName:       "localhost",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tc.curve},
			}
			conn, err := tls.Dial("tcp", gw.Addr().String(), classicalCfg)
			if err == nil {
				// Even if Dial appeared to succeed before reading server alert,
				// VerifyPQTLSState or Read MUST fail.
				_ = conn.SetReadDeadline(time.Now().Add(time.Second))
				buf := make([]byte, 16)
				_, readErr := conn.Read(buf)
				_ = conn.Close()
				if readErr == nil {
					t.Fatalf("classical-only %s client MUST be rejected by PQ ZAP listener", tc.name)
				}
			}
		})
	}

	if backendHits.Load() != 0 {
		t.Fatalf("classical-only clients must never reach loopback ZAP backend; hits=%d", backendHits.Load())
	}
}

func TestPQZAPGatewayWriteFencingRejectsDemotedNode(t *testing.T) {
	backendAddr, backendHits, stopBackend := startMockZAPBackend(t)
	defer stopBackend()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store := lease.NewMemoryStore("quasar-fence")
	sup, err := NewSupervisor(testConfig("kv-0", "kv-0.kv:6379"), store, newFakeKVAdmin(), nil, SupervisorOptions{
		PQZAPEnabled: true,
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}

	cert, pool := generateTestCert(t)
	gw, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:      "127.0.0.1:0",
		BackendAddr:     backendAddr,
		TLSConfig:       &tls.Config{Certificates: []tls.Certificate{cert}},
		FenceWrites:     true,
		WriteAuthorized: func() bool { return sup.Status().WriteAuthorized },
	})
	if err != nil {
		t.Fatalf("NewPQZAPGateway: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- gw.Serve(ctx) }()
	defer func() {
		cancel()
		_ = gw.Close()
		<-serveDone
	}()

	clientTLS := transport.PQTLSConfig(&tls.Config{
		RootCAs:    pool,
		ServerName: "localhost",
	})

	// 1. Before election (WriteAuthorized=false): fenced PQ ZAP rejects connection.
	conn, err := tls.Dial("tcp", gw.Addr().String(), clientTLS)
	if err == nil {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = conn.Write([]byte("ZAP\x00/set"))
		reply, readErr := io.ReadAll(conn)
		_ = conn.Close()
		if len(reply) > 0 || (readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, net.ErrClosed)) {
			// Either empty EOF or connection reset is valid refusal; receiving backend data is forbidden.
			if len(reply) > 0 {
				t.Fatalf("fenced gateway must not proxy data before election; got %q", reply)
			}
		}
	}
	if backendHits.Load() != 0 {
		t.Fatalf("backend must receive 0 hits while node is fenced before election, got %d", backendHits.Load())
	}

	// 2. Win Quasar lease (WriteAuthorized=true): PQ ZAP proxies cleanly.
	if err := sup.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce win lease: %v", err)
	}
	conn, err = tls.Dial("tcp", gw.Addr().String(), clientTLS)
	if err != nil {
		t.Fatalf("PQ TLS dial as primary: %v", err)
	}
	_, _ = conn.Write([]byte("ZAP\x00ping"))
	reply, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil || string(reply) != "ZAP\x00OK:ZAP\x00ping" {
		t.Fatalf("expected proxied reply as primary, got reply=%q err=%v", reply, err)
	}
	if backendHits.Load() != 1 {
		t.Fatalf("expected 1 backend hit while primary, got %d", backendHits.Load())
	}

	// 3. Lose Quasar quorum -> supervisor demotes fail-closed (WriteAuthorized=false).
	store.SetAvailable(false)
	if err := sup.ReconcileOnce(ctx); !errors.Is(err, lease.ErrQuorumLost) {
		t.Fatalf("expected ErrQuorumLost, got %v", err)
	}
	if sup.Status().WriteAuthorized {
		t.Fatal("expected WriteAuthorized=false after quorum loss")
	}

	// Subsequent PQ ZAP connection must be refused and never reach backend!
	conn, err = tls.Dial("tcp", gw.Addr().String(), clientTLS)
	if err == nil {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = conn.Write([]byte("ZAP\x00/set-stale"))
		reply, _ = io.ReadAll(conn)
		_ = conn.Close()
		if len(reply) > 0 {
			t.Fatalf("demoted node must refuse fenced PQ ZAP writes; got %q", reply)
		}
	}
	if backendHits.Load() != 1 {
		t.Fatalf("demoted node must not forward to backend; hits=%d want 1", backendHits.Load())
	}
	if gw.FencedCount() < 2 {
		t.Fatalf("expected at least 2 fenced rejections recorded, got %d", gw.FencedCount())
	}
}

func TestKineStoreRequirePQFailClosed(t *testing.T) {
	store := kine.NewStore(kine.Config{
		Endpoints: []string{"127.0.0.1:2379"},
		RequirePQ: true,
	})
	defer store.Close()

	_, err := store.Get(context.Background(), CanonicalKVLeaseKey())
	if !errors.Is(err, kine.ErrPQConfigRequired) {
		t.Fatalf("expected ErrPQConfigRequired when RequirePQ=true and TLSConfig=nil, got %v", err)
	}

	_, pool := generateTestCert(t)
	pqStore := kine.NewStore(kine.Config{
		Endpoints: []string{"127.0.0.1:2379"},
		TLSConfig: &tls.Config{RootCAs: pool},
		RequirePQ: true,
	})
	defer pqStore.Close()

	gotTLS := pqStore.TLSConfig()
	if gotTLS == nil || gotTLS.MinVersion != tls.VersionTLS13 ||
		len(gotTLS.CurvePreferences) != 1 || gotTLS.CurvePreferences[0] != tls.X25519MLKEM768 {
		t.Fatalf("expected PQ TLS 1.3 + X25519MLKEM768 on kine.Store, got %+v", gotTLS)
	}
}
