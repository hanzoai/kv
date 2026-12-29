// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kvha-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
		IsCA:                  true,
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

	pki := generateMLDSA65PKI(t)
	gw, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:  "127.0.0.1:0",
		BackendAddr: backendAddr,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{pki.serverCert},
			ClientCAs:    pki.caPool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
		},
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

	clientTLS := transport.PurePQTLSConfig(&tls.Config{
		RootCAs:      pki.caPool,
		Certificates: []tls.Certificate{pki.clientCert},
		ServerName:   "localhost",
	})
	conn, err := tls.Dial("tcp", gw.Addr().String(), clientTLS)
	if err != nil {
		t.Fatalf("Pure-PQ TLS dial failed: %v", err)
	}
	defer conn.Close()

	state := conn.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&state); err != nil {
		t.Fatalf("VerifyPurePQTLSState failed on Pure-PQ connection: %v", err)
	}
	if state.Version != tls.VersionTLS13 || state.CurveID != tls.MLKEM1024 {
		t.Fatalf("expected TLS 1.3 + MLKEM1024, got version=0x%x curve=%v", state.Version, state.CurveID)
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

	pki := generateMLDSA65PKI(t)
	gw, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:  "127.0.0.1:0",
		BackendAddr: backendAddr,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{pki.serverCert},
			ClientCAs:    pki.caPool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
		},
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
		{"X25519MLKEM768-hybrid", tls.X25519MLKEM768},
	}

	for _, tc := range curves {
		t.Run(tc.name, func(t *testing.T) {
			classicalCfg := &tls.Config{
				RootCAs:          pki.caPool,
				Certificates:     []tls.Certificate{pki.clientCert},
				ServerName:       "localhost",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tc.curve},
			}
			conn, err := tls.Dial("tcp", gw.Addr().String(), classicalCfg)
			if err == nil {
				_ = conn.SetReadDeadline(time.Now().Add(time.Second))
				buf := make([]byte, 16)
				_, readErr := conn.Read(buf)
				_ = conn.Close()
				if readErr == nil {
					t.Fatalf("non-MLKEM1024 %s client MUST be rejected by Pure-PQ ZAP listener", tc.name)
				}
			}
		})
	}

	// Plaintext TCP downgrade MUST also be rejected.
	raw, err := net.DialTimeout("tcp", gw.Addr().String(), 2*time.Second)
	if err == nil {
		_ = raw.SetDeadline(time.Now().Add(time.Second))
		_, _ = raw.Write([]byte("ZAP\x00/ping"))
		reply, _ := io.ReadAll(raw)
		_ = raw.Close()
		if bytes.Contains(reply, []byte("ZAP\x00OK:")) {
			t.Fatalf("plaintext client MUST never reach ZAP backend: %q", reply)
		}
	}

	// Missing client cert (one-way TLS) MUST be rejected.
	noCertCfg := transport.PurePQTLSConfig(&tls.Config{
		RootCAs:    pki.caPool,
		ServerName: "localhost",
	})
	if c, derr := tls.Dial("tcp", gw.Addr().String(), noCertCfg); derr == nil {
		_ = c.SetDeadline(time.Now().Add(time.Second))
		_, _ = c.Write([]byte("ZAP\x00/ping"))
		reply, _ := io.ReadAll(c)
		_ = c.Close()
		if len(reply) > 0 {
			t.Fatalf("client without mTLS cert MUST be rejected: %q", reply)
		}
	}

	if backendHits.Load() != 0 {
		t.Fatalf("rejected clients must never reach loopback ZAP backend; hits=%d", backendHits.Load())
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

	pki := generateMLDSA65PKI(t)
	gw, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:  "127.0.0.1:0",
		BackendAddr: backendAddr,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{pki.serverCert},
			ClientCAs:    pki.caPool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
		},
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

	clientTLS := transport.PurePQTLSConfig(&tls.Config{
		RootCAs:      pki.caPool,
		Certificates: []tls.Certificate{pki.clientCert},
		ServerName:   "localhost",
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

func TestHanzodZAPStoreRequirePQFailClosed(t *testing.T) {
	_, err := NewHanzodZAPStore(HanzodZAPStoreConfig{
		Endpoints: []string{"127.0.0.1:9182"},
		RequirePQ: true,
		PurePQ:    true,
	})
	if !errors.Is(err, ErrPQConfigRequired) {
		t.Fatalf("expected ErrPQConfigRequired when TLSConfig=nil, got %v", err)
	}

	pki := generateMLDSA65PKI(t)
	pqStore, err := NewHanzodZAPStore(HanzodZAPStoreConfig{
		Endpoints: []string{"127.0.0.1:9182"},
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{pki.clientCert},
			RootCAs:      pki.caPool,
			ServerName:   "localhost",
		},
		RequirePQ: true,
		PurePQ:    true,
	})
	if err != nil {
		t.Fatalf("NewHanzodZAPStore(ML-DSA-65): %v", err)
	}
	defer pqStore.Close()

	gotTLS := pqStore.TLSConfig()
	if gotTLS == nil || gotTLS.MinVersion != tls.VersionTLS13 ||
		len(gotTLS.CurvePreferences) != 1 ||
		gotTLS.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("expected Pure-PQ TLS 1.3 + [MLKEM1024] on HanzodZAPStore, got %+v", gotTLS)
	}
}

type testMLDSA65PKI struct {
	caCertPath     string
	serverCertPath string
	serverKeyPath  string
	clientCertPath string
	clientKeyPath  string
	caPool         *x509.CertPool
	caCert         *x509.Certificate
	caKey          *mldsa.PrivateKey
	serverCert     tls.Certificate
	clientCert     tls.Certificate
}

func generateMLDSA65PKI(t *testing.T) testMLDSA65PKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kvha-pure-pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(ML-DSA-65 CA): %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(CA): %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	writeLeaf := func(name string, serial int64, usage x509.ExtKeyUsage) (string, string, tls.Certificate) {
		leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", name, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, leafKey.Public(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", name, err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey(%s): %v", name, err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		cp := filepath.Join(dir, name+".crt")
		kp := filepath.Join(dir, name+".key")
		if err := os.WriteFile(cp, certPEM, 0o600); err != nil {
			t.Fatalf("write %s.crt: %v", name, err)
		}
		if err := os.WriteFile(kp, keyPEM, 0o600); err != nil {
			t.Fatalf("write %s.key: %v", name, err)
		}
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatalf("tls.X509KeyPair(%s): %v", name, err)
		}
		return cp, kp, pair
	}

	srvCertPath, srvKeyPath, srvCert := writeLeaf("server", 2, x509.ExtKeyUsageServerAuth)
	cliCertPath, cliKeyPath, cliCert := writeLeaf("client", 3, x509.ExtKeyUsageClientAuth)

	return testMLDSA65PKI{
		caCertPath:     caPath,
		serverCertPath: srvCertPath,
		serverKeyPath:  srvKeyPath,
		clientCertPath: cliCertPath,
		clientKeyPath:  cliKeyPath,
		caPool:         pool,
		caCert:         caCert,
		caKey:          caKey,
		serverCert:     srvCert,
		clientCert:     cliCert,
	}
}

func writeECDSAP256Files(t *testing.T) (caPath, certPath, keyPath string, cert tls.Certificate, pool *x509.CertPool) {
	t.Helper()
	dir := t.TempDir()
	cert, pool = generateTestCert(t)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey(ECDSA): %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	caPath = filepath.Join(dir, "ecdsa-ca.crt")
	certPath = filepath.Join(dir, "ecdsa.crt")
	keyPath = filepath.Join(dir, "ecdsa.key")
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatalf("write ecdsa-ca.crt: %v", err)
	}
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write ecdsa.crt: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write ecdsa.key: %v", err)
	}
	return caPath, certPath, keyPath, cert, pool
}

func TestPurePQ_MLKEM1024_MLDSA65_mTLS_GatewayAndKine(t *testing.T) {
	pki := generateMLDSA65PKI(t)
	backendAddr, backendHits, stopBackend := startMockZAPBackend(t)
	defer stopBackend()

	// 1. Auto-detect Pure-PQ when ML-DSA-65 certs are configured (even without KV_ZAP_PURE_PQ set).
	env := map[string]string{
		"KV_NODE_ID":          "kv-pure-0",
		"KV_ADVERTISE_ADDR":   "127.0.0.1:6379",
		"KV_ZAP_PQ_LISTEN":    "127.0.0.1:0",
		"KV_ZAP_BACKEND_ADDR": backendAddr,
		"KV_ZAP_TLS_CERT":     pki.serverCertPath,
		"KV_ZAP_TLS_KEY":      pki.serverKeyPath,
		"KV_ZAP_TLS_CA":       pki.caCertPath,
		"HANZO_HA_TLS_CA":     pki.caCertPath,
		"HANZO_HA_TLS_CERT":   pki.clientCertPath,
		"HANZO_HA_TLS_KEY":    pki.clientKeyPath,
	}
	cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] }, nil)
	if err != nil {
		t.Fatalf("LoadConfigFromEnv(ML-DSA auto): %v", err)
	}
	zapTLS, zapPurePQ, err := LoadServerTLSConfigForConfig(cfg)
	if err != nil {
		t.Fatalf("LoadServerTLSConfigForConfig(ML-DSA auto): %v", err)
	}
	if !zapPurePQ {
		t.Fatal("expected Pure-PQ auto-enabled for ML-DSA-65 ZAP certs")
	}

	gw, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:      "127.0.0.1:0",
		BackendAddr:     backendAddr,
		TLSConfig:       zapTLS,
		FenceWrites:     true,
		WriteAuthorized: func() bool { return true },
	})
	if err != nil {
		t.Fatalf("NewPQZAPGateway(PurePQ): %v", err)
	}
	if !gw.PurePQ() {
		t.Fatal("expected gw.PurePQ() == true")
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

	// 2. POSITIVE: Pure-PQ mTLS (TLS 1.3 + MLKEM1024 + ML-DSA-65) succeeds end-to-end (concurrently for -race).
	clientPureTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{pki.clientCert},
		RootCAs:      pki.caPool,
		ServerName:   "localhost",
	})
	const concurrency = 4
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for i := range concurrency {
		go func(idx int) {
			defer wg.Done()
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", gw.Addr().String(), clientPureTLS)
			if err != nil {
				t.Errorf("worker %d: Pure-PQ mTLS dial failed: %v", idx, err)
				return
			}
			defer conn.Close()
			st := conn.ConnectionState()
			if err := transport.VerifyPurePQTLSState(&st); err != nil {
				t.Errorf("worker %d: VerifyPurePQTLSState failed: %v", idx, err)
				return
			}
			if st.Version != tls.VersionTLS13 || st.CurveID != tls.MLKEM1024 {
				t.Errorf("worker %d: got TLS 0x%x / %v, want TLS 1.3 + MLKEM1024", idx, st.Version, st.CurveID)
				return
			}
			if len(st.PeerCertificates) == 0 || st.PeerCertificates[0].PublicKeyAlgorithm != x509.MLDSA {
				t.Errorf("worker %d: expected x509.MLDSA peer cert", idx)
				return
			}
			frame := []byte("ZAP\x00/pure-pq-mlkem1024-mldsa65")
			if _, err := conn.Write(frame); err != nil {
				t.Errorf("worker %d: write failed: %v", idx, err)
				return
			}
			reply, err := io.ReadAll(conn)
			if err != nil {
				t.Errorf("worker %d: read failed: %v", idx, err)
				return
			}
			want := append([]byte("ZAP\x00OK:"), frame...)
			if !bytes.Equal(reply, want) {
				t.Errorf("worker %d: reply=%q, want %q", idx, reply, want)
			}
		}(i)
	}
	wg.Wait()
	if backendHits.Load() != concurrency {
		t.Fatalf("expected %d backend hits for Pure-PQ mTLS, got %d", concurrency, backendHits.Load())
	}

	// 3. NEGATIVE: Pure-PQ gateway MUST REJECT P-256, X25519, and hybrid X25519MLKEM768 KEMs.
	for _, tc := range []struct {
		name  string
		curve tls.CurveID
	}{
		{"CurveP256", tls.CurveP256},
		{"X25519", tls.X25519},
		{"X25519MLKEM768", tls.X25519MLKEM768},
	} {
		t.Run("RejectKEM_"+tc.name, func(t *testing.T) {
			badKEM := &tls.Config{
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tc.curve},
				Certificates:     []tls.Certificate{pki.clientCert},
				RootCAs:          pki.caPool,
				ServerName:       "localhost",
			}
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", gw.Addr().String(), badKEM)
			if err == nil {
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				_, _ = conn.Write([]byte("ZAP\x00/should-fail"))
				reply, readErr := io.ReadAll(conn)
				_ = conn.Close()
				if readErr == nil && len(reply) > 0 {
					t.Fatalf("Pure-PQ gateway accepted disallowed KEM %s", tc.name)
				}
			}
		})
	}

	// 4. NEGATIVE: Pure-PQ mTLS gateway MUST REJECT ECDSA P-256 client cert even over MLKEM1024!
	ecdsaCliKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA client key: %v", err)
	}
	ecdsaCliTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(99),
		Subject:      pkix.Name{CommonName: "kvha-p256-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	ecdsaCliDER, err := x509.CreateCertificate(rand.Reader, ecdsaCliTmpl, pki.caCert, &ecdsaCliKey.PublicKey, pki.caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(ECDSA client signed by ML-DSA CA): %v", err)
	}
	ecdsaCliCert := tls.Certificate{Certificate: [][]byte{ecdsaCliDER}, PrivateKey: ecdsaCliKey}
	ecdsaCliTLS := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		Certificates:     []tls.Certificate{ecdsaCliCert},
		RootCAs:          pki.caPool,
		ServerName:       "localhost",
	}
	if conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", gw.Addr().String(), ecdsaCliTLS); err == nil {
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		_, _ = conn.Write([]byte("ZAP\x00/ecdsa-client"))
		reply, readErr := io.ReadAll(conn)
		_ = conn.Close()
		if readErr == nil && len(reply) > 0 {
			t.Fatalf("SECURITY VIOLATION: Pure-PQ mTLS gateway accepted ECDSA P-256 client cert: %q", reply)
		}
	}
	if backendHits.Load() != concurrency {
		t.Fatalf("rejected clients must never reach backend: hits=%d want %d", backendHits.Load(), concurrency)
	}

	// 5. NEGATIVE: Unconditional Pure-PQ rejects ECDSA P-256, Ed25519, and one-way TLS (missing ClientCAs) fail-closed.
	ecdsaCA, ecdsaCertPath, ecdsaKeyPath, ecdsaCert, ecdsaPool := writeECDSAP256Files(t)
	if _, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:  "127.0.0.1:0",
		BackendAddr: backendAddr,
		TLSConfig:   &tls.Config{Certificates: []tls.Certificate{ecdsaCert}, ClientCAs: ecdsaPool},
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("NewPQZAPGateway(ECDSA P-256) = %v, want transport.ErrPurePQRequired", err)
	}
	if _, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:  "127.0.0.1:0",
		BackendAddr: backendAddr,
		TLSConfig:   &tls.Config{Certificates: []tls.Certificate{pki.serverCert}}, // missing ClientCAs
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("NewPQZAPGateway(missing ClientCAs) = %v, want transport.ErrPurePQRequired", err)
	}

	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	edDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(100),
		Subject:      pkix.Name{CommonName: "ed25519-server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, &x509.Certificate{
		SerialNumber: big.NewInt(100),
		Subject:      pkix.Name{CommonName: "ed25519-server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}, edPub, edPriv)
	if err != nil {
		t.Fatalf("CreateCertificate(Ed25519): %v", err)
	}
	if _, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:  "127.0.0.1:0",
		BackendAddr: backendAddr,
		TLSConfig:   &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{edDER}, PrivateKey: edPriv}}, ClientCAs: pki.caPool},
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("NewPQZAPGateway(Ed25519) = %v, want transport.ErrPurePQRequired", err)
	}

	envBadZAP := map[string]string{
		"KV_NODE_ID":        "kv-bad",
		"KV_ADVERTISE_ADDR": "127.0.0.1:6379",
		"KV_ZAP_PQ_LISTEN":  "127.0.0.1:0",
		"KV_ZAP_TLS_CERT":   ecdsaCertPath,
		"KV_ZAP_TLS_KEY":    ecdsaKeyPath,
		"KV_ZAP_TLS_CA":     ecdsaCA,
	}
	badZAPCfg, err := LoadConfigFromEnv(func(k string) string { return envBadZAP[k] }, nil)
	if err != nil {
		t.Fatalf("LoadConfigFromEnv(bad ZAP): %v", err)
	}
	if _, _, err := LoadServerTLSConfigForConfig(badZAPCfg); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("LoadServerTLSConfigForConfig(ECDSA) = %v, want ErrPurePQRequired", err)
	}

	// 6. Native Pure-PQ binary ZAP lease store: unconditional on ML-DSA-65 certs; missing TLS or ECDSA fail closed without env flags.
	zapCfg, err := BuildHanzodZAPStoreConfig(cfg)
	if err != nil {
		t.Fatalf("BuildHanzodZAPStoreConfig(ML-DSA): %v", err)
	}
	if !zapCfg.PurePQ || !zapCfg.RequirePQ {
		t.Fatalf("expected zapCfg PurePQ=true RequirePQ=true, got %+v", zapCfg)
	}
	zapStore, err := NewHanzodZAPStore(zapCfg)
	if err != nil {
		t.Fatalf("NewHanzodZAPStore: %v", err)
	}
	defer zapStore.Close()
	gotZAPTLS := zapStore.TLSConfig()
	if gotZAPTLS == nil || gotZAPTLS.MinVersion != tls.VersionTLS13 ||
		len(gotZAPTLS.CurvePreferences) != 1 || gotZAPTLS.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("expected Pure-PQ HanzodZAPStore TLSConfig [MLKEM1024], got %+v", gotZAPTLS)
	}

	// Missing HA TLS MUST fail closed unconditionally with ErrPQConfigRequired.
	noTLSCfg, err := LoadConfigFromEnv(func(k string) string {
		m := map[string]string{
			"KV_NODE_ID":        "kv-pure-notls",
			"KV_ADVERTISE_ADDR": "127.0.0.1:6379",
		}
		return m[k]
	}, nil)
	if err != nil {
		t.Fatalf("LoadConfigFromEnv(no TLS): %v", err)
	}
	if _, err := BuildHanzodZAPStoreConfig(noTLSCfg); !errors.Is(err, ErrPQConfigRequired) {
		t.Fatalf("BuildHanzodZAPStoreConfig(no TLS) = %v, want ErrPQConfigRequired", err)
	}

	// ECDSA P-256 HA certs MUST fail closed unconditionally!
	ecdsaHACfg, err := LoadConfigFromEnv(func(k string) string {
		m := map[string]string{
			"KV_NODE_ID":        "kv-pure-ecdsa",
			"KV_ADVERTISE_ADDR": "127.0.0.1:6379",
			"HANZO_HA_TLS_CA":   ecdsaCA,
			"HANZO_HA_TLS_CERT": ecdsaCertPath,
			"HANZO_HA_TLS_KEY":  ecdsaKeyPath,
		}
		return m[k]
	}, nil)
	if err != nil {
		t.Fatalf("LoadConfigFromEnv(ECDSA): %v", err)
	}
	if _, err := BuildHanzodZAPStoreConfig(ecdsaHACfg); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("BuildHanzodZAPStoreConfig(ECDSA) = %v, want transport.ErrPurePQRequired", err)
	}
}

func gatewayTestTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	pki := generateMLDSA65PKI(t)
	srv := &tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientCAs:    pki.caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	cli := transport.PurePQTLSConfig(&tls.Config{
		RootCAs:      pki.caPool,
		Certificates: []tls.Certificate{pki.clientCert},
		ServerName:   "localhost",
	})
	return srv, cli
}

// The native module keeps a worker per TLS connection until the gateway
// forwards the client EOF. Also preserve the last response on a half-close.
func TestPQZAPGatewayForwardsTLSClientEOF(t *testing.T) {
	srv, cli := gatewayTestTLS(t)
	backend, err := tls.Listen("tcp", "127.0.0.1:0", transport.PurePQTLSConfig(srv))
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	gw, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:       "127.0.0.1:0",
		BackendAddr:      backend.Addr().String(),
		TLSConfig:        srv,
		BackendTLSConfig: cli,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- gw.Serve(ctx) }()
	defer func() { cancel(); _ = gw.Close(); <-done }()
	conn, err := tls.Dial("tcp", gw.Addr().String(), cli)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	deadline := time.Now().Add(3 * time.Second)
	_ = conn.SetDeadline(deadline)
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	timer := time.AfterFunc(time.Until(deadline), func() { _ = backend.Close() })
	defer timer.Stop()
	peer, err := backend.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	_ = peer.SetDeadline(deadline)
	got, err := io.ReadAll(peer)
	if err != nil || string(got) != "ping" {
		t.Fatalf("backend waiting for TLS EOF: got %q, err %v", got, err)
	}
	if _, err := peer.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	var reply [4]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil || string(reply[:]) != "pong" {
		t.Fatalf("reply after half-close: got %q, err %v", reply, err)
	}
}

// Keep both peers open until Serve and Close have returned. A listener-only
// shutdown would hang on the idle stream or on the pending backend handshake.
func TestPQZAPGatewayShutdown(t *testing.T) {
	srv, cli := gatewayTestTLS(t)
	for _, test := range []struct {
		name                   string
		cancel, plain, stalled bool
	}{
		{name: "close-active-tls"},
		{name: "cancel-active-tcp", cancel: true, plain: true},
		{name: "close-during-backend-handshake", stalled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			cfg := PQZAPConfig{
				ListenAddr:  "127.0.0.1:0",
				BackendAddr: backend.Addr().String(),
				TLSConfig:   srv,
				DialTimeout: time.Minute,
			}
			if !test.plain {
				cfg.BackendTLSConfig = cli
			}
			gw, err := NewPQZAPGateway(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- gw.Serve(ctx) }()
			deadline := time.Now().Add(5 * time.Second)
			// The next successful TLS connection proves Serve has accepted
			// this first socket, which never sends its ClientHello.
			idle, err := net.DialTimeout("tcp", gw.Addr().String(), time.Until(deadline))
			if err != nil {
				t.Fatal(err)
			}
			defer idle.Close()
			conn, err := tls.DialWithDialer(&net.Dialer{Deadline: deadline}, "tcp", gw.Addr().String(), cli)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(deadline)
			if _, err := conn.Write([]byte("ping")); err != nil {
				t.Fatal(err)
			}
			_ = backend.SetDeadline(deadline)
			peer, err := backend.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			_ = peer.SetDeadline(deadline)
			if test.stalled {
				// See the start of ClientHello, then withhold ServerHello.
				if _, err := io.ReadFull(peer, make([]byte, 1)); err != nil {
					t.Fatal(err)
				}
			} else {
				if !test.plain {
					peer = tls.Server(peer, transport.PurePQTLSConfig(srv))
				}
				var got [4]byte
				if _, err := io.ReadFull(peer, got[:]); err != nil || string(got[:]) != "ping" {
					t.Fatalf("backend got %q, err %v", got, err)
				}
			}

			wait := func(ch <-chan error) {
				t.Helper()
				select {
				case err := <-ch:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("gateway shutdown blocked on active connection")
				}
			}
			if test.cancel {
				cancel()
			} else {
				closed := make(chan error, 2)
				for range 2 {
					go func() { closed <- gw.Close() }()
				}
				wait(closed)
				wait(closed)
			}
			wait(done)
			for _, c := range []net.Conn{idle, conn, peer} {
				_ = c.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := io.Copy(io.Discard, c); errors.Is(err, os.ErrDeadlineExceeded) {
					t.Errorf("connection to %v remained open", c.RemoteAddr())
				}
			}
		})
	}
}
