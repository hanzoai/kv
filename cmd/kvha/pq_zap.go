// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/ha/kine"
	"zap-proto.io/go/transport"
)

const (
	defaultPQZAPDialTimeout      = 3 * time.Second
	defaultPQZAPHandshakeTimeout = 5 * time.Second
)

// ErrZAPWriteFenced is returned when a PQ ZAP connection is refused because
// write fencing is enabled and this node does not currently hold write authorization.
var ErrZAPWriteFenced = errors.New("kvha/pqzap: node not write-authorized (fail-closed)")

// PQZAPConfig configures the strict Post-Quantum TLS 1.3 ZAP gateway.
// When PurePQ is true (or all configured certificates are FIPS 204 ML-DSA),
// the gateway enforces 100% pure post-quantum TLS 1.3 (MLKEM1024 + ML-DSA,
// zero classical/hybrid curves or classical certs).
type PQZAPConfig struct {
	ListenAddr       string
	BackendAddr      string
	TLSConfig        *tls.Config
	PurePQ           bool
	FenceWrites      bool
	WriteAuthorized  func() bool
	DialTimeout      time.Duration
	HandshakeTimeout time.Duration
	Logger           *slog.Logger
}

// PQZAPGateway terminates strict Post-Quantum TLS 1.3 (MLKEM1024+ML-DSA in
// PurePQ mode via zap-proto.io/go/transport.WrapPurePQListener, or
// MLKEM1024/X25519MLKEM768 via transport.WrapPQListener), verifies PQ TLS
// state on every accepted connection, optionally enforces Quasar write
// fencing, and proxies ZAP frames to local loopback `kvd` (e.g. 127.0.0.1:9654).
type PQZAPGateway struct {
	cfg        PQZAPConfig
	ln         net.Listener
	purePQ     bool
	clientAuth tls.ClientAuthType
	logger     *slog.Logger

	closed    atomic.Bool
	fencedCnt atomic.Uint64
	wg        sync.WaitGroup
}

// NewPQZAPGateway binds ListenAddr and wraps it in transport.WrapPurePQListener
// (when PurePQ is enabled or ML-DSA certs are configured) or
// transport.WrapPQListener, enforcing post-quantum TLS 1.3 fail-closed.
func NewPQZAPGateway(cfg PQZAPConfig) (*PQZAPGateway, error) {
	if cfg.ListenAddr == "" {
		return nil, fmt.Errorf("%w: PQ ZAP listen address is required", ErrInvalidConfig)
	}
	if cfg.BackendAddr == "" {
		return nil, fmt.Errorf("%w: PQ ZAP backend address is required", ErrInvalidConfig)
	}
	if cfg.TLSConfig == nil || (len(cfg.TLSConfig.Certificates) == 0 && cfg.TLSConfig.GetCertificate == nil && cfg.TLSConfig.GetConfigForClient == nil) {
		return nil, fmt.Errorf("%w: PQ ZAP server TLS certificate is required (fail-closed)", ErrInvalidConfig)
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultPQZAPDialTimeout
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = defaultPQZAPHandshakeTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	purePQ := cfg.PurePQ
	if !purePQ {
		if (len(cfg.TLSConfig.CurvePreferences) == 1 && cfg.TLSConfig.CurvePreferences[0] == tls.MLKEM1024) ||
			(len(cfg.TLSConfig.CurvePreferences) == 0 && isMLDSATLSConfig(cfg.TLSConfig)) {
			purePQ = true
		}
	}
	if purePQ {
		if err := verifyPurePQStaticCerts(cfg.TLSConfig); err != nil {
			return nil, fmt.Errorf("kvha/pqzap: %w", err)
		}
	}

	rawLn, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("kvha/pqzap: listen %s: %w", cfg.ListenAddr, err)
	}
	var pqLn net.Listener
	if purePQ {
		pqLn = transport.WrapPurePQListener(rawLn, cfg.TLSConfig)
	} else {
		pqLn = transport.WrapPQListener(rawLn, cfg.TLSConfig)
	}

	return &PQZAPGateway{
		cfg:        cfg,
		ln:         pqLn,
		purePQ:     purePQ,
		clientAuth: cfg.TLSConfig.ClientAuth,
		logger:     logger,
	}, nil
}

// PurePQ reports whether the gateway enforces 100% pure post-quantum TLS 1.3
// (MLKEM1024 + ML-DSA certificates).
func (g *PQZAPGateway) PurePQ() bool {
	return g.purePQ
}

// Addr returns the listener's bound network address.
func (g *PQZAPGateway) Addr() net.Addr {
	return g.ln.Addr()
}

// FencedCount returns the number of connections refused by the write-fencing gate.
func (g *PQZAPGateway) FencedCount() uint64 {
	return g.fencedCnt.Load()
}

// Serve accepts strict PQ TLS ZAP connections until ctx is canceled or Close is called.
func (g *PQZAPGateway) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		_ = g.Close()
	}()

	mode := "TLS 1.3 + MLKEM1024/X25519MLKEM768"
	if g.purePQ {
		mode = "Pure-PQ TLS 1.3 + MLKEM1024 + ML-DSA"
	}
	g.logger.Info("serving strict PQ ZAP gateway",
		"mode", mode,
		"pure_pq", g.purePQ,
		"listen", g.ln.Addr().String(),
		"backend", g.cfg.BackendAddr,
		"fence_writes", g.cfg.FenceWrites,
	)

	for {
		conn, err := g.ln.Accept()
		if err != nil {
			if g.closed.Load() || errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				g.wg.Wait()
				return nil
			}
			g.logger.Warn("PQ ZAP accept error", "err", err)
			continue
		}

		g.wg.Add(1)
		go func(c net.Conn) {
			defer g.wg.Done()
			g.handleConn(ctx, c)
		}(conn)
	}
}

// Close shuts down the PQ ZAP listener and waits for active proxy handlers to exit.
func (g *PQZAPGateway) Close() error {
	if g.closed.Swap(true) {
		return nil
	}
	return g.ln.Close()
}

func (g *PQZAPGateway) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()

	tc, ok := conn.(*tls.Conn)
	if !ok {
		g.logger.Warn("PQ ZAP rejected non-TLS connection (fail-closed)")
		return
	}

	hsCtx, cancel := context.WithTimeout(ctx, g.cfg.HandshakeTimeout)
	defer cancel()
	_ = tc.SetDeadline(time.Now().Add(g.cfg.HandshakeTimeout))
	if err := tc.HandshakeContext(hsCtx); err != nil {
		g.logger.Warn("PQ ZAP TLS handshake rejected", "remote", conn.RemoteAddr().String(), "err", err)
		return
	}
	_ = tc.SetDeadline(time.Time{})

	state := tc.ConnectionState()
	if err := verifyGatewayTLSState(&state, g.purePQ, g.clientAuth); err != nil {
		g.logger.Warn("PQ ZAP connection failed strict PQ verification (fail-closed)",
			"remote", conn.RemoteAddr().String(),
			"pure_pq", g.purePQ,
			"err", err,
		)
		return
	}

	if g.cfg.FenceWrites {
		authorized := g.cfg.WriteAuthorized != nil && g.cfg.WriteAuthorized()
		if !authorized {
			g.fencedCnt.Add(1)
			g.logger.Warn("PQ ZAP connection refused by write fence (node not write-authorized)",
				"remote", conn.RemoteAddr().String(),
			)
			return
		}
	}

	dialer := net.Dialer{Timeout: g.cfg.DialTimeout}
	backend, err := dialer.DialContext(ctx, "tcp", g.cfg.BackendAddr)
	if err != nil {
		g.logger.Warn("PQ ZAP backend dial failed",
			"backend", g.cfg.BackendAddr,
			"err", err,
		)
		return
	}
	defer backend.Close()

	var proxyWG sync.WaitGroup
	proxyWG.Add(1)
	go func() {
		defer proxyWG.Done()
		_, _ = io.Copy(backend, tc)
		if tcpConn, ok := backend.(*net.TCPConn); ok {
			_ = tcpConn.CloseWrite()
		}
	}()

	_, _ = io.Copy(tc, backend)
	_ = tc.Close()
	_ = backend.Close()
	proxyWG.Wait()
}

func verifyGatewayTLSState(state *tls.ConnectionState, purePQ bool, clientAuth tls.ClientAuthType) error {
	if !purePQ {
		return transport.VerifyPQTLSState(state)
	}
	if clientAuth >= tls.RequireAnyClientCert || len(state.PeerCertificates) > 0 {
		return transport.VerifyPurePQTLSState(state)
	}
	if state.Version != tls.VersionTLS13 {
		return fmt.Errorf("%w: negotiated TLS version 0x%04x, want TLS 1.3", transport.ErrPurePQRequired, state.Version)
	}
	if state.CurveID != tls.MLKEM1024 {
		return fmt.Errorf("%w: negotiated curve %v, want MLKEM1024", transport.ErrPurePQRequired, state.CurveID)
	}
	return nil
}

func certChainIsMLDSA(cert *tls.Certificate) (bool, error) {
	if cert == nil {
		return false, fmt.Errorf("%w: nil certificate", transport.ErrPurePQRequired)
	}
	if len(cert.Certificate) > 0 {
		for i, der := range cert.Certificate {
			parsed, err := x509.ParseCertificate(der)
			if err != nil {
				return false, fmt.Errorf("%w: parse certificate[%d]: %v", transport.ErrPurePQRequired, i, err)
			}
			if !transport.IsPQCert(parsed) {
				return false, nil
			}
		}
		return true, nil
	}
	if cert.Leaf != nil {
		return transport.IsPQCert(cert.Leaf), nil
	}
	return false, fmt.Errorf("%w: empty certificate", transport.ErrPurePQRequired)
}

func isMLDSATLSConfig(cfg *tls.Config) bool {
	if cfg == nil || len(cfg.Certificates) == 0 {
		return false
	}
	for i := range cfg.Certificates {
		ok, err := certChainIsMLDSA(&cfg.Certificates[i])
		if err != nil || !ok {
			return false
		}
	}
	return true
}

func verifyPurePQStaticCerts(cfg *tls.Config) error {
	if cfg == nil {
		return nil
	}
	for i := range cfg.Certificates {
		ok, err := certChainIsMLDSA(&cfg.Certificates[i])
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: configured certificate[%d] is not FIPS 204 ML-DSA", transport.ErrPurePQRequired, i)
		}
	}
	return nil
}

func parseMLDSACAPEM(pemBytes []byte, fleet bool) (allMLDSA bool, count int, err error) {
	allMLDSA = true
	rest := pemBytes
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		parsed, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return false, count, err
		}
		count++
		if fleet && !fleetCert(parsed, true) {
			return false, count, fmt.Errorf("%w: native trust anchors require ML-DSA-65 or ML-DSA-87", ErrInvalidConfig)
		}
		if !transport.IsPQCert(parsed) {
			allMLDSA = false
		}
	}
	if count == 0 {
		return false, 0, nil
	}
	return allMLDSA, count, nil
}

// LoadServerTLSConfig loads a PEM certificate/key pair (and optional client CA for mTLS)
// for the strict PQ ZAP listener. Automatically enables Pure-PQ (MLKEM1024 + ML-DSA)
// when all loaded certificates are ML-DSA.
func LoadServerTLSConfig(certFile, keyFile, caFile string) (*tls.Config, error) {
	tlsCfg, _, err := loadServerTLSConfig(certFile, keyFile, caFile, false, false, false)
	return tlsCfg, err
}

// LoadServerTLSConfigForConfig loads the ZAP server TLS config honoring explicit
// KV_ZAP_PURE_PQ or auto-enabling Pure-PQ when the configured certificates are ML-DSA.
func LoadServerTLSConfigForConfig(cfg Config) (*tls.Config, bool, error) {
	if err := cfg.validateFleetPQ(); err != nil {
		return nil, false, err
	}
	return loadServerTLSConfig(cfg.ZAPTLSCert, cfg.ZAPTLSKey, cfg.ZAPTLSCA, cfg.ZAPPurePQ, cfg.zapPurePQSet, cfg.fleetPQ)
}

func loadServerTLSConfig(certFile, keyFile, caFile string, explicitPurePQ, purePQSet, fleet bool) (*tls.Config, bool, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, false, fmt.Errorf("load ZAP TLS keypair: %w", err)
	}
	certMLDSA, err := certChainIsMLDSA(&cert)
	if err != nil {
		return nil, false, fmt.Errorf("inspect ZAP TLS certificate: %w", err)
	}
	cfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
	}
	caMLDSA := true
	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, false, fmt.Errorf("read ZAP client CA %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, false, fmt.Errorf("parse ZAP client CA %s: no valid PEM certificates", caFile)
		}
		var caCount int
		caMLDSA, caCount, err = parseMLDSACAPEM(pemBytes, fleet)
		if err != nil || caCount == 0 {
			return nil, false, fmt.Errorf("parse ZAP client CA %s: %w", caFile, err)
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}

	purePQ := certMLDSA && caMLDSA
	if purePQSet {
		purePQ = explicitPurePQ
	}
	if purePQ {
		if !certMLDSA {
			return nil, false, fmt.Errorf("%w: ZAP server certificate is not FIPS 204 ML-DSA", transport.ErrPurePQRequired)
		}
		if caFile != "" && !caMLDSA {
			return nil, false, fmt.Errorf("%w: ZAP client CA contains non-ML-DSA certificate", transport.ErrPurePQRequired)
		}
		cfg = transport.PurePQTLSConfig(cfg)
		if fleet {
			strict, err := fleetTLS(cfg, true)
			if err != nil {
				return nil, false, err
			}
			cfg = strict
		}
		return cfg, true, nil
	}
	return transport.PQTLSConfig(cfg), false, nil
}

// LoadClientTLSConfig builds a PQ-pinned client *tls.Config for connecting to
// hanzod Quasar (:2379) when TLS material is configured. Automatically pins
// Pure-PQ (MLKEM1024 + ML-DSA) when loaded certificates are ML-DSA.
func LoadClientTLSConfig(caFile, certFile, keyFile, serverName string, insecureSkipVerify bool) (*tls.Config, error) {
	tlsCfg, _, err := loadClientTLSConfig(caFile, certFile, keyFile, serverName, insecureSkipVerify, false, false, false)
	return tlsCfg, err
}

// BuildKineConfig builds a kine.Config for hanzod Quasar (:2379) honoring
// KV_HA_PURE_PQ / HANZO_HA_PURE_PQ (or auto-enabling Pure-PQ when HA TLS certs
// are ML-DSA) and failing closed if PurePQ/RequirePQ is requested without TLS.
func BuildKineConfig(cfg Config) (kine.Config, error) {
	if err := cfg.validateFleetPQ(); err != nil {
		return kine.Config{}, err
	}
	haTLS, purePQ, err := loadClientTLSConfig(
		cfg.HATLSCA, cfg.HATLSCert, cfg.HATLSKey, cfg.HATLSServer, cfg.HATLSInsecure,
		cfg.HAPurePQ, cfg.haPurePQSet, cfg.fleetPQ,
	)
	if err != nil {
		return kine.Config{}, err
	}
	if (cfg.HARequirePQ || purePQ) && haTLS == nil {
		return kine.Config{}, kine.ErrPQConfigRequired
	}
	return kine.Config{
		Endpoints: cfg.HAEndpoints,
		TLSConfig: haTLS,
		RequirePQ: cfg.HARequirePQ || purePQ,
		PurePQ:    purePQ,
	}, nil
}

func loadClientTLSConfig(caFile, certFile, keyFile, serverName string, insecureSkipVerify, explicitPurePQ, purePQSet, fleet bool) (*tls.Config, bool, error) {
	if caFile == "" && certFile == "" && keyFile == "" && !insecureSkipVerify {
		if purePQSet && explicitPurePQ {
			return nil, true, kine.ErrPQConfigRequired
		}
		return nil, false, nil
	}
	cfg := &tls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: insecureSkipVerify,
	}
	hasCertOrCA := false
	allMLDSA := true
	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, false, fmt.Errorf("read HA TLS CA %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, false, fmt.Errorf("parse HA TLS CA %s: no valid PEM certificates", caFile)
		}
		caMLDSA, caCount, err := parseMLDSACAPEM(pemBytes, fleet)
		if err != nil || caCount == 0 {
			return nil, false, fmt.Errorf("parse HA TLS CA %s: %w", caFile, err)
		}
		hasCertOrCA = true
		if !caMLDSA {
			allMLDSA = false
		}
		cfg.RootCAs = pool
	}
	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return nil, false, fmt.Errorf("%w: both HANZO_HA_TLS_CERT and HANZO_HA_TLS_KEY must be set", ErrInvalidConfig)
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, false, fmt.Errorf("load HA client TLS keypair: %w", err)
		}
		certMLDSA, err := certChainIsMLDSA(&cert)
		if err != nil {
			return nil, false, fmt.Errorf("inspect HA client TLS certificate: %w", err)
		}
		hasCertOrCA = true
		if !certMLDSA {
			allMLDSA = false
		}
		cfg.Certificates = []tls.Certificate{cert}
	}

	purePQ := hasCertOrCA && allMLDSA
	if purePQSet {
		purePQ = explicitPurePQ
	}
	if purePQ {
		if hasCertOrCA && !allMLDSA {
			return nil, false, fmt.Errorf("%w: %w: HA TLS configuration contains non-ML-DSA certificate", transport.ErrPurePQRequired, kine.ErrNonPQCertificate)
		}
		cfg = kine.PurePQTLSConfig(cfg)
		if fleet {
			strict, err := fleetTLS(cfg, false)
			if err != nil {
				return nil, false, err
			}
			cfg = strict
		}
		return cfg, true, nil
	}
	return kine.PQTLSConfig(cfg), false, nil
}
