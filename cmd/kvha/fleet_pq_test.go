// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNativeFleetPQMutualAuthentication(t *testing.T) {
	pki := generateMLDSA65PKI(t)
	env := map[string]string{
		"KV_NODE_ID":               "kv",
		"KV_ADVERTISE_ADDR":        "127.0.0.1:6379",
		"HANZO_HA_TLS_SERVER_NAME": "localhost",
		"HANZO_HA_TLS_CA":          pki.caCertPath,
		"HANZO_HA_TLS_CERT":        pki.clientCertPath,
		"HANZO_HA_TLS_KEY":         pki.clientKeyPath,
		"KV_ZAP_PQ_LISTEN":         "127.0.0.1:9653",
		"KV_ZAP_TLS_CA":            pki.caCertPath,
		"KV_ZAP_TLS_CERT":          pki.serverCertPath,
		"KV_ZAP_TLS_KEY":           pki.serverKeyPath,
	}
	load := func() (Config, error) { return LoadConfigFromEnv(func(k string) string { return env[k] }, nil) }
	cfg, err := load()
	if err != nil {
		t.Fatal(err)
	}
	hc, err := BuildHanzodZAPStoreConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !hc.PurePQ || !hc.RequirePQ || hc.TLSConfig == nil || hc.TLSConfig.InsecureSkipVerify || hc.TLSConfig.RootCAs == nil || len(hc.TLSConfig.Certificates) == 0 {
		t.Fatal("missing verified native HA client configuration")
	}
	srv, pure, err := LoadServerTLSConfigForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !pure || srv.ClientAuth != tls.RequireAndVerifyClientCert || srv.ClientCAs == nil {
		t.Fatal("missing verified native ZAP client authentication")
	}
	for _, conf := range []*tls.Config{srv, hc.TLSConfig} {
		if conf.VerifyConnection == nil || conf.MinVersion != tls.VersionTLS13 || conf.MaxVersion != tls.VersionTLS13 || !conf.SessionTicketsDisabled || len(conf.CurvePreferences) != 1 || conf.CurvePreferences[0] != tls.MLKEM1024 {
			t.Fatal("fleet TLS pinning lost")
		}
		if conf.VerifyConnection(tls.ConnectionState{Version: tls.VersionTLS13, CurveID: tls.MLKEM1024}) == nil {
			t.Fatal("unverified peer accepted")
		}
	}
	badCA := cfg
	badCA.ZAPTLSCA = pki.serverCertPath
	if _, _, err := LoadServerTLSConfigForConfig(badCA); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("leaf accepted as CA: %v", err)
	}
	for name, val := range map[string]string{
		"KV_ZAP_BACKEND_ADDR": "0.0.0.0:9654",
		"KV_ZAP_TLS_CA":       "",
		"KV_ZAP_TLS_KEY":      "",
		"KV_ZAP_TLS_CERT":     "",
	} {
		t.Run(name, func(t *testing.T) {
			old := env[name]
			defer func() { env[name] = old }()
			env[name] = val
			if _, err := load(); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("expected invalid config, got %v", err)
			}
		})
	}
	cfg.HATLSInsecure = true
	if _, err := BuildHanzodZAPStoreConfig(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatal("HA builder accepted skip verify")
	}
	cfg.HATLSInsecure = false
	cfg.ZAPTLSCA = ""
	if _, _, err := LoadServerTLSConfigForConfig(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatal("ZAP builder accepted missing client CA")
	}
	// Legacy PQ-toggle env vars are ignored: Pure-PQ mTLS 1.3 remains unconditionally enabled.
	for _, tc := range []struct {
		k, v string
	}{
		{"HANZO_PQ_CRYPTO_SUITE", "legacy"},
		{"HANZO_HA_TLS_INSECURE_SKIP_VERIFY", "true"},
		{"KV_ZAP_PURE_PQ", "false"},
		{"KV_HA_PURE_PQ", "false"},
		{"HANZO_HA_PURE_PQ", "false"},
		{"HANZO_HA_REQUIRE_PQ", "false"},
		{"HANZO_ZAP_REQUIRE_PQ", "false"},
	} {
		old := env[tc.k]
		env[tc.k] = tc.v
		gotCfg, err := load()
		if err != nil {
			t.Fatalf("leftover %s=%q must not crash startup: %v", tc.k, tc.v, err)
		}
		if !gotCfg.HARequirePQ || !gotCfg.HAPurePQ || !gotCfg.ZAPPurePQ || gotCfg.HATLSInsecure {
			t.Fatalf("leftover %s=%q weakened unconditional Pure-PQ config: %+v", tc.k, tc.v, gotCfg)
		}
		env[tc.k] = old
	}
}

func TestZeroConfigDefaultPQTLSDir(t *testing.T) {
	pki := generateMLDSA65PKI(t)
	dir := t.TempDir()
	copyFile := func(src, dst string) {
		t.Helper()
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(pki.caCertPath, filepath.Join(dir, "ca.crt"))
	copyFile(pki.serverCertPath, filepath.Join(dir, "tls.crt"))
	copyFile(pki.serverKeyPath, filepath.Join(dir, "tls.key"))

	env := map[string]string{
		"KV_NODE_ID":        "kv-0",
		"KV_ADVERTISE_ADDR": "127.0.0.1:6379",
		"KV_ZAP_PQ_LISTEN":  "127.0.0.1:9653",
		"HANZO_PQ_TLS_DIR":  dir,
	}
	cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] }, nil)
	if err != nil {
		t.Fatalf("LoadConfigFromEnv(zero-config TLS dir): %v", err)
	}
	if cfg.HATLSCA != filepath.Join(dir, "ca.crt") ||
		cfg.HATLSCert != filepath.Join(dir, "tls.crt") ||
		cfg.HATLSKey != filepath.Join(dir, "tls.key") ||
		cfg.HATLSServer != defaultPQTLSServerName ||
		cfg.ZAPTLSCA != filepath.Join(dir, "ca.crt") ||
		cfg.ZAPTLSCert != filepath.Join(dir, "tls.crt") ||
		cfg.ZAPTLSKey != filepath.Join(dir, "tls.key") {
		t.Fatalf("unexpected auto-loaded TLS paths: %+v", cfg)
	}
	if _, err := BuildHanzodZAPStoreConfig(cfg); err != nil {
		t.Fatalf("BuildHanzodZAPStoreConfig(auto-loaded): %v", err)
	}
	if _, pure, err := LoadServerTLSConfigForConfig(cfg); err != nil || !pure {
		t.Fatalf("LoadServerTLSConfigForConfig(auto-loaded): pure=%v err=%v", pure, err)
	}
}

func TestFleetCertRoles(t *testing.T) {
	for _, tt := range []struct {
		p    mldsa.Parameters
		ca   bool
		sig  x509.SignatureAlgorithm
		want bool
	}{
		{mldsa.MLDSA65(), false, x509.MLDSA87, true},
		{mldsa.MLDSA87(), false, x509.MLDSA65, false},
		{mldsa.MLDSA87(), true, x509.MLDSA87, true},
		{mldsa.MLDSA44(), true, x509.MLDSA65, false},
		{mldsa.MLDSA65(), false, x509.MLDSA44, false},
	} {
		key, err := mldsa.GenerateKey(tt.p)
		if err != nil {
			t.Fatal(err)
		}
		c := &x509.Certificate{IsCA: tt.ca, PublicKey: key.Public(), SignatureAlgorithm: tt.sig}
		if fleetCert(c, tt.ca) != tt.want || fleetCert(c, !tt.ca) {
			t.Errorf("unexpected role decision for %+v", tt)
		}
	}
}
