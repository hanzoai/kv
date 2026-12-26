// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zap-proto.io/go/transport"
)

func TestLoadConfigFromEnvPurePQTLSReplication(t *testing.T) {
	pki := generateMLDSA65PKI(t)
	tlsDir := t.TempDir()
	copyFile := func(src, dst string) {
		t.Helper()
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		if err := os.WriteFile(dst, b, 0o600); err != nil {
			t.Fatalf("write %s: %v", dst, err)
		}
	}
	copyFile(pki.caCertPath, filepath.Join(tlsDir, "ca.crt"))
	copyFile(pki.serverCertPath, filepath.Join(tlsDir, "tls.crt"))
	copyFile(pki.serverKeyPath, filepath.Join(tlsDir, "tls.key"))

	env := map[string]string{
		"KV_NODE_ID":         "kv-0",
		"KV_ADVERTISE_ADDR":  "kv-0.kv-headless.hanzo.svc.cluster.local:6380",
		"KV_PORT":            "0",
		"KV_TLS_PORT":        "6380",
		"KV_TLS_REPLICATION": "true",
		"KV_ACL_FILE":        "/acl/users.acl",
		"KV_INCLUDE":         "/acl/kv.conf",
		"KV_ZAP_PQ_LISTEN":   ":9653",
		"HANZO_PQ_TLS_DIR":   tlsDir,
		"HANZO_HA_ENDPOINTS": "10.0.0.19:9182",
	}
	cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] }, nil)
	if err != nil {
		t.Fatalf("LoadConfigFromEnv failed: %v", err)
	}
	if cfg.Port != 0 || cfg.TLSPort != 6380 || !cfg.TLSReplication {
		t.Fatalf("unexpected TLS config: port=%d tls_port=%d tls_repl=%v", cfg.Port, cfg.TLSPort, cfg.TLSReplication)
	}
	if cfg.LocalAddr != "tls://127.0.0.1:6380" {
		t.Fatalf("expected tls://127.0.0.1:6380 default LocalAddr for TLS-only mode, got %q", cfg.LocalAddr)
	}
	if cfg.TLSGroups != "MLKEM1024" || cfg.TLSAuthClients != "yes" {
		t.Fatalf("unexpected TLS defaults: groups=%q auth_clients=%q", cfg.TLSGroups, cfg.TLSAuthClients)
	}
	if cfg.TLSCert != filepath.Join(tlsDir, "tls.crt") || cfg.TLSCA != filepath.Join(tlsDir, "ca.crt") {
		t.Fatalf("expected auto-loaded PQ TLS bundle from %s, got cert=%q ca=%q", tlsDir, cfg.TLSCert, cfg.TLSCA)
	}

	args := buildKVArgs(cfg, []string{"--appendonly", "yes"}, func(string) bool { return true })
	for _, want := range []string{
		"--port", "0",
		"--tls-port", "6380",
		"--tls-replication", "yes",
		"--tls-protocols", "TLSv1.3",
		"--tls-groups", "MLKEM1024",
		"--tls-auth-clients", "yes",
		"--replica-announce-ip", "kv-0.kv-headless.hanzo.svc.cluster.local",
		"--replica-announce-port", "6380",
		"--aclfile", "/acl/users.acl",
		"--include", "/acl/kv.conf",
		"--loadmodule", "/usr/lib/kv/modules/zap.so",
		"--appendonly", "yes",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("buildKVArgs missing %q in %v", want, args)
		}
	}
}

func TestConfigValidateRejectsInsecureKVTLSSettings(t *testing.T) {
	base := func() Config {
		return Config{
			NodeID:             "kv-0",
			AdvertiseAddr:      "kv-0.kv-headless:6380",
			LocalAddr:          "tls://127.0.0.1:6380",
			Port:               0,
			TLSPort:            6380,
			TLSReplication:     true,
			TLSCert:            "/etc/hanzo/pq-zap-tls/tls.crt",
			TLSKey:             "/etc/hanzo/pq-zap-tls/tls.key",
			TLSCA:              "/etc/hanzo/pq-zap-tls/ca.crt",
			TLSGroups:          "MLKEM1024",
			TLSAuthClients:     "yes",
			MinReplicasToWrite: 1,
			HAEndpoints:        []string{"10.0.0.19:9182"},
			LeaseKey:           "/hanzo/ha/kv/master",
			LeaseTTL:           15 * time.Second,
			RenewInterval:      5 * time.Second,
		}
	}

	t.Run("rejects zero plaintext and zero TLS port", func(t *testing.T) {
		c := base()
		c.Port = 0
		c.TLSPort = 0
		c.TLSReplication = false
		if err := c.Validate(); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig, got %v", err)
		}
	})

	t.Run("rejects TLS replication without TLS port", func(t *testing.T) {
		c := base()
		c.Port = 6380
		c.TLSPort = 0
		c.TLSReplication = true
		if err := c.Validate(); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig, got %v", err)
		}
	})

	t.Run("rejects classical-only TLS groups fail-closed", func(t *testing.T) {
		for _, bad := range []string{"P-256", "X25519", "MLKEM1024:X25519", "secp384r1", ""} {
			c := base()
			c.TLSGroups = bad
			if err := c.Validate(); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("group %q: expected ErrInvalidConfig, got %v", bad, err)
			}
		}
	})

	t.Run("rejects missing TLS certs", func(t *testing.T) {
		c := base()
		c.TLSCert = ""
		if err := c.Validate(); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig, got %v", err)
		}
	})
}

func TestRESPClientPurePQMTLS(t *testing.T) {
	pki := generateMLDSA65PKI(t)

	srvTLS, err := LoadServerTLSConfig(pki.serverCertPath, pki.serverKeyPath, pki.caCertPath)
	if err != nil {
		t.Fatalf("LoadServerTLSConfig: %v", err)
	}
	cliTLS, err := LoadClientTLSConfig(pki.caCertPath, pki.clientCertPath, pki.clientKeyPath, "localhost", false)
	if err != nil {
		t.Fatalf("LoadClientTLSConfig: %v", err)
	}

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, srvTLS)
	defer pqLn.Close()

	go func() {
		for {
			conn, err := pqLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				tc := c.(*tls.Conn)
				if err := tc.Handshake(); err != nil {
					return
				}
				r := bufio.NewReader(tc)
				for {
					val, err := readRESPValue(r)
					if err != nil || val.kind != '*' || len(val.arr) == 0 {
						return
					}
					cmd := strings.ToUpper(val.arr[0].str)
					switch cmd {
					case "PING":
						_, _ = fmt.Fprint(tc, "+PONG\r\n")
					case "ROLE":
						_, _ = fmt.Fprint(tc, "*3\r\n$6\r\nmaster\r\n:42\r\n*0\r\n")
					default:
						_, _ = fmt.Fprint(tc, "+OK\r\n")
					}
				}
			}(conn)
		}
	}()

	client := NewRESPClient("tls://"+pqLn.Addr().String(), "", "")
	client.TLSConfig = cliTLS

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := client.Ping(ctx); err != nil {
		t.Fatalf("Pure-PQ mTLS PING failed: %v", err)
	}
	role, err := client.Role(ctx)
	if err != nil {
		t.Fatalf("Pure-PQ mTLS ROLE failed: %v", err)
	}
	if role.Role != "master" || role.ReplOffset != 42 {
		t.Fatalf("unexpected ROLE over Pure-PQ mTLS: %+v", role)
	}
}
