// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

func (c Config) validateFleetPQ() error {
	if !c.fleetPQ {
		return nil
	}
	switch {
	case !c.HARequirePQ || !c.HAPurePQ || !c.haPurePQSet || !c.ZAPPurePQ || !c.zapPurePQSet:
		return fmt.Errorf("%w: native fleet requires pure PQ on HA and ZAP", ErrInvalidConfig)
	case c.HATLSInsecure:
		return fmt.Errorf("%w: native fleet forbids HANZO_HA_TLS_INSECURE_SKIP_VERIFY", ErrInvalidConfig)
	case len(c.QuasarKeeperEndpoints) == 0 && (c.HATLSServer == "" || c.HATLSCA == "" || c.HATLSCert == "" || c.HATLSKey == ""):
		return fmt.Errorf("%w: native fleet requires HANZO_HA_TLS_SERVER_NAME, HANZO_HA_TLS_CA, HANZO_HA_TLS_CERT and HANZO_HA_TLS_KEY", ErrInvalidConfig)
	case c.ZAPPQListen == "" || c.ZAPTLSCA == "" || c.ZAPTLSCert == "" || c.ZAPTLSKey == "":
		return fmt.Errorf("%w: native fleet requires KV_ZAP_PQ_LISTEN, KV_ZAP_TLS_CA, KV_ZAP_TLS_CERT and KV_ZAP_TLS_KEY", ErrInvalidConfig)
	}
	for _, ep := range c.HAEndpoints {
		// Explicit insecure schemes can override client TLS in the etcd resolver.
		host, port, err := net.SplitHostPort(strings.TrimPrefix(ep, "https://"))
		p, e := strconv.ParseUint(port, 10, 16)
		if err != nil || e != nil || p == 0 || host == "" || strings.ContainsAny(host, "/@?#") {
			return fmt.Errorf("%w: native HA endpoints require host:port or HTTPS", ErrInvalidConfig)
		}
	}
	// The gateway terminates TLS. Keep the plaintext hop inside this host.
	addr, err := netip.ParseAddrPort(c.ZAPBackendAddr)
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 {
		return fmt.Errorf("%w: native ZAP backend must be a loopback IP and port", ErrInvalidConfig)
	}
	return nil
}

// Check subject key parameters independently from the issuer's signature.
func fleetCert(cert *x509.Certificate, ca bool) bool {
	if cert == nil || cert.IsCA != ca || (cert.SignatureAlgorithm != x509.MLDSA65 && cert.SignatureAlgorithm != x509.MLDSA87) {
		return false
	}
	pub, ok := cert.PublicKey.(*mldsa.PublicKey)
	return ok && pub != nil && (pub.Parameters() == mldsa.MLDSA65() || ca && pub.Parameters() == mldsa.MLDSA87())
}

func fleetTLS(base *tls.Config, server bool) (*tls.Config, error) {
	if base == nil || (server && (base.ClientAuth != tls.RequireAndVerifyClientCert || base.ClientCAs == nil)) || (!server && base.RootCAs == nil) {
		return nil, fmt.Errorf("%w: fleet TLS requires verified peer trust", ErrInvalidConfig)
	}
	if base.InsecureSkipVerify || base.KeyLogWriter != nil || len(base.Certificates) == 0 || base.GetConfigForClient != nil || base.GetCertificate != nil || base.GetClientCertificate != nil || len(base.NameToCertificate) > 0 {
		return nil, fmt.Errorf("%w: native PQ requires verified TLS and static identities", ErrInvalidConfig)
	}
	for _, id := range base.Certificates {
		key, ok := id.PrivateKey.(*mldsa.PrivateKey)
		if !ok || key == nil || len(id.Certificate) == 0 {
			return nil, fmt.Errorf("%w: native identity missing", ErrInvalidConfig)
		}
		for i, der := range id.Certificate {
			cert, err := x509.ParseCertificate(der)
			if err != nil || !fleetCert(cert, i > 0) || (i == 0 && !key.PublicKey().Equal(cert.PublicKey)) {
				return nil, fmt.Errorf("%w: invalid native identity chain", ErrInvalidConfig)
			}
		}
	}
	out := base.Clone()
	out.MinVersion, out.MaxVersion = tls.VersionTLS13, tls.VersionTLS13
	out.CurvePreferences = []tls.CurveID{tls.MLKEM1024}
	out.SessionTicketsDisabled = true
	out.ClientSessionCache = nil
	previous := out.VerifyConnection
	out.VerifyConnection = func(st tls.ConnectionState) error {
		if st.Version != tls.VersionTLS13 || st.CurveID != tls.MLKEM1024 || st.DidResume || len(st.VerifiedChains) == 0 || len(st.PeerCertificates) == 0 {
			return fmt.Errorf("%w: fresh verified ML-KEM-1024 peer required", ErrInvalidConfig)
		}
		for i, cert := range st.PeerCertificates {
			if !fleetCert(cert, i > 0) {
				return fmt.Errorf("%w: invalid native peer identity", ErrInvalidConfig)
			}
		}
		for _, chain := range st.VerifiedChains {
			if len(chain) == 0 || chain[0] == nil || !chain[0].Equal(st.PeerCertificates[0]) {
				return fmt.Errorf("%w: missing verified leaf", ErrInvalidConfig)
			}
			for i, cert := range chain {
				if !fleetCert(cert, i > 0) {
					return fmt.Errorf("%w: invalid native peer chain", ErrInvalidConfig)
				}
			}
		}
		if previous != nil {
			return previous(st)
		}
		return nil
	}
	return out, nil
}
