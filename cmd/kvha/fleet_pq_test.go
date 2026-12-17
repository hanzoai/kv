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
	"testing"
)

func TestNativeFleetPQMutualAuthentication(t *testing.T) {
	pki := generateMLDSA65PKI(t)
	env := map[string]string{
		"KV_NODE_ID":               "kv",
		"KV_ADVERTISE_ADDR":        "127.0.0.1:6379",
		"HANZO_PQ_CRYPTO_SUITE":    "mlkem1024-mldsa65",
		"HANZO_HA_TLS_SERVER_NAME": "localhost",
		"HANZO_HA_TLS_CA":          pki.caCertPath,
		"HANZO_HA_TLS_CERT":        pki.clientCertPath,
		"HANZO_HA_TLS_KEY":         pki.clientKeyPath,
		"KV_ZAP_PQ_LISTEN":         "127.0.0.1:9653",
		"KV_ZAP_TLS_CA":            pki.caCertPath,
		"KV_ZAP_TLS_CERT":          pki.serverCertPath,
		"KV_ZAP_TLS_KEY":           pki.serverKeyPath,
		"KV_HA_PURE_PQ":            "true",
	}
	load := func() (Config, error) { return LoadConfigFromEnv(func(k string) string { return env[k] }, nil) }
	cfg, err := load()
	if err != nil {
		t.Fatal(err)
	}
	kc, err := BuildKineConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !kc.PurePQ || !kc.RequirePQ || kc.TLSConfig == nil || kc.TLSConfig.InsecureSkipVerify || kc.TLSConfig.RootCAs == nil || len(kc.TLSConfig.Certificates) == 0 {
		t.Fatal("missing verified native HA client configuration")
	}
	srv, pure, err := LoadServerTLSConfigForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !pure || srv.ClientAuth != tls.RequireAndVerifyClientCert || srv.ClientCAs == nil {
		t.Fatal("missing verified native ZAP client authentication")
	}
	for _, conf := range []*tls.Config{srv, kc.TLSConfig} {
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
		"HANZO_PQ_CRYPTO_SUITE":             "typo",
		"HANZO_HA_TLS_SERVER_NAME":          "",
		"HANZO_HA_ENDPOINTS":                "https://localhost:2379,http://localhost:2379",
		"KV_ZAP_BACKEND_ADDR":               "0.0.0.0:9654",
		"HANZO_HA_TLS_CA":                   "",
		"HANZO_HA_TLS_KEY":                  "",
		"HANZO_HA_TLS_CERT":                 " ",
		"KV_ZAP_TLS_CA":                     "",
		"KV_ZAP_TLS_KEY":                    "",
		"KV_ZAP_TLS_CERT":                   "",
		"KV_ZAP_PQ_LISTEN":                  "off",
		"HANZO_HA_TLS_INSECURE_SKIP_VERIFY": "yes",
		"HANZO_HA_REQUIRE_PQ":               "0",
		"KV_HA_PURE_PQ":                     "no",
		"HANZO_HA_PURE_PQ":                  "false",
		"KV_ZAP_PURE_PQ":                    "off",
		"HANZO_ZAP_REQUIRE_PQ":              "false",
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
	if _, err := BuildKineConfig(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatal("HA builder accepted skip verify")
	}
	cfg.HATLSInsecure = false
	cfg.ZAPTLSCA = ""
	if _, _, err := LoadServerTLSConfigForConfig(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatal("ZAP builder accepted missing client CA")
	}
	delete(env, "HANZO_PQ_CRYPTO_SUITE")
	delete(env, "KV_ZAP_TLS_CA")
	delete(env, "HANZO_HA_TLS_CERT")
	delete(env, "HANZO_HA_TLS_KEY")
	env["HANZO_HA_TLS_INSECURE_SKIP_VERIFY"] = "true"
	env["KV_ZAP_PURE_PQ"] = "false"
	standalone, err := load()
	if err != nil || standalone.ZAPPurePQ || !standalone.HATLSInsecure {
		t.Fatalf("standalone mode changed: %v", err)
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
