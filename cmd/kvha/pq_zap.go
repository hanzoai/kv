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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"zap-proto.io/go/transport"
)

var (
	// ErrPQConfigRequired is returned fail-closed when Pure-PQ mTLS 1.3
	// configuration is required but TLS materials are missing.
	ErrPQConfigRequired = errors.New("kvha/zap: post-quantum TLS configuration is required (fail-closed)")

	// ErrNonPQCertificate is returned fail-closed when a certificate or CA is
	// not FIPS 204 ML-DSA-65 (or ML-DSA-65/87 CA).
	ErrNonPQCertificate = errors.New("kvha/zap: peer TLS certificate is not FIPS 204 ML-DSA")
)

const (
	defaultPQZAPDialTimeout      = 3 * time.Second
	defaultPQZAPHandshakeTimeout = 5 * time.Second
	pqZAPCopyBufSize             = 32 * 1024
)

var pqZAPCopyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, pqZAPCopyBufSize)
		return &b
	},
}

// ErrZAPWriteFenced is returned when a PQ ZAP connection is refused because
// write fencing is enabled and this node does not currently hold write authorization.
var ErrZAPWriteFenced = errors.New("kvha/pqzap: node not write-authorized (fail-closed)")

// PQZAPConfig configures the strict Pure-PQ mTLS 1.3 ZAP gateway listener.
// Pure-PQ mTLS 1.3 (MLKEM1024 + ML-DSA-65 leaf / ML-DSA-65/87 CA) is
// unconditional — classical curves, hybrid X25519MLKEM768, non-ML-DSA-65
// certs, one-way TLS, and plaintext are always rejected fail-closed.
type PQZAPConfig struct {
	ListenAddr       string
	BackendAddr      string
	TLSConfig        *tls.Config
	BackendTLSConfig *tls.Config
	FenceWrites      bool
	WriteAuthorized  func() bool
	DialTimeout      time.Duration
	HandshakeTimeout time.Duration
	Logger           *slog.Logger
}

// PQZAPGateway terminates unconditional strict Pure-PQ mTLS 1.3
// (MLKEM1024 + ML-DSA-65 via zap-proto.io/go/transport.WrapPurePQListener),
// verifies Pure-PQ mTLS state + optional write-fencing on every connection,
// and forwards the decrypted ZAP stream to BackendAddr (loopback kvd ZAP).
type PQZAPGateway struct {
	cfg    PQZAPConfig
	ln     net.Listener
	logger *slog.Logger

	life      context.Context
	cancel    context.CancelFunc
	admission sync.Mutex // serialize handler registration with shutdown
	fencedCnt atomic.Uint64
	wg        sync.WaitGroup
}

// NewPQZAPGateway binds ListenAddr and unconditionally wraps it in
// transport.WrapPurePQListener enforcing strict Pure-PQ mTLS 1.3
// (MLKEM1024 + ML-DSA-65 leaf / ML-DSA-65/87 CA + RequireAndVerifyClientCert).
func NewPQZAPGateway(cfg PQZAPConfig) (*PQZAPGateway, error) {
	if cfg.ListenAddr == "" {
		return nil, fmt.Errorf("%w: PQ ZAP listen address is required", ErrInvalidConfig)
	}
	if cfg.BackendAddr == "" {
		return nil, fmt.Errorf("%w: PQ ZAP backend address is required", ErrInvalidConfig)
	}
	if cfg.TLSConfig == nil || len(cfg.TLSConfig.Certificates) == 0 {
		return nil, fmt.Errorf("%w: PQ ZAP server ML-DSA-65 TLS certificate is required (fail-closed)", ErrInvalidConfig)
	}
	if cfg.TLSConfig.ClientCAs == nil {
		return nil, fmt.Errorf("%w: %w: PQ ZAP listener requires ClientCAs for mutual Pure-PQ TLS (one-way TLS forbidden)", ErrInvalidConfig, transport.ErrPurePQRequired)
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

	if err := verifyPurePQStaticCerts(cfg.TLSConfig); err != nil {
		return nil, fmt.Errorf("kvha/pqzap: %w", err)
	}

	baseCfg := cfg.TLSConfig.Clone()
	baseCfg.ClientAuth = tls.RequireAndVerifyClientCert
	hardened, err := fleetTLS(baseCfg, true)
	if err != nil {
		return nil, fmt.Errorf("kvha/pqzap: %w: %v", transport.ErrPurePQRequired, err)
	}

	rawLn, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("kvha/pqzap: listen %s: %w", cfg.ListenAddr, err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, hardened)

	life, cancel := context.WithCancel(context.Background())
	return &PQZAPGateway{
		life:   life,
		cancel: cancel,
		cfg:    cfg,
		ln:     pqLn,
		logger: logger,
	}, nil
}

// PurePQ reports whether the gateway enforces 100% pure post-quantum mTLS 1.3
// (MLKEM1024 + ML-DSA-65). Always true.
func (g *PQZAPGateway) PurePQ() bool {
	return true
}

// Addr returns the listener's bound network address.
func (g *PQZAPGateway) Addr() net.Addr {
	return g.ln.Addr()
}

// FencedCount returns the number of connections refused by the write-fencing gate.
func (g *PQZAPGateway) FencedCount() uint64 {
	return g.fencedCnt.Load()
}

// Serve accepts strict Pure-PQ mTLS 1.3 ZAP connections until ctx is canceled or Close is called.
func (g *PQZAPGateway) Serve(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { _ = g.Close() })
	defer stop()

	g.logger.Info("serving strict Pure-PQ mTLS 1.3 ZAP gateway",
		"mode", "Pure-PQ mTLS 1.3 + MLKEM1024 + ML-DSA-65",
		"listen", g.ln.Addr().String(),
		"backend", g.cfg.BackendAddr,
		"fence_writes", g.cfg.FenceWrites,
	)

	for {
		conn, err := g.ln.Accept()
		if err != nil {
			if g.life.Err() != nil || errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				_ = g.Close()
				return nil
			}
			g.logger.Warn("PQ ZAP accept error", "err", err)
			continue
		}

		// Accept can succeed concurrently with Close. Never start a handler
		// after shutdown has begun waiting for the last one.
		g.admission.Lock()
		if g.life.Err() != nil || ctx.Err() != nil {
			g.admission.Unlock()
			_ = conn.Close()
			_ = g.Close()
			return nil
		}
		g.wg.Go(func() { g.handleConn(g.life, conn) })
		g.admission.Unlock()
	}
}

// Close shuts down the PQ ZAP listener and waits for active proxy handlers to exit.
func (g *PQZAPGateway) Close() error {
	var err error
	g.admission.Lock()
	if g.life.Err() == nil {
		g.cancel()
		err = g.ln.Close()
	}
	g.admission.Unlock()
	g.wg.Wait()
	return err
}

func (g *PQZAPGateway) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()

	tc, ok := conn.(*tls.Conn)
	if !ok {
		g.logger.Warn("PQ ZAP rejected non-TLS connection (fail-closed)")
		return
	}

	hsCtx, cancel := context.WithTimeout(ctx, g.cfg.HandshakeTimeout)
	_ = tc.SetDeadline(time.Now().Add(g.cfg.HandshakeTimeout))
	hsErr := tc.HandshakeContext(hsCtx)
	cancel()
	if hsErr != nil {
		g.logger.Warn("PQ ZAP TLS handshake rejected", "remote", conn.RemoteAddr().String(), "err", hsErr)
		return
	}
	_ = tc.SetDeadline(time.Time{})

	state := tc.ConnectionState()
	if err := verifyGatewayTLSState(&state); err != nil {
		g.logger.Warn("PQ ZAP connection failed strict Pure-PQ mTLS verification (fail-closed)",
			"remote", conn.RemoteAddr().String(),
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
	var (
		backend net.Conn
		err     error
	)
	if g.cfg.BackendTLSConfig != nil {
		tlsDialer := &tls.Dialer{NetDialer: &dialer, Config: g.cfg.BackendTLSConfig}
		backend, err = tlsDialer.DialContext(ctx, "tcp", g.cfg.BackendAddr)
	} else {
		backend, err = dialer.DialContext(ctx, "tcp", g.cfg.BackendAddr)
	}
	if err != nil {
		g.logger.Warn("PQ ZAP backend dial failed",
			"backend", g.cfg.BackendAddr,
			"err", err,
		)
		return
	}
	if tcpConn, ok := backend.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}
	defer backend.Close()

	// DialContext stops watching ctx once it returns. Interrupt both copy
	// directions on shutdown, even when a TLS writer is waiting on its peer.
	// Ordinary client EOF still takes the half-close path below.
	stop := context.AfterFunc(ctx, func() {
		_ = tc.NetConn().Close()
		if bc, ok := backend.(*tls.Conn); ok {
			_ = bc.NetConn().Close()
		} else {
			_ = backend.Close()
		}
	})
	defer stop()

	var proxyWG sync.WaitGroup
	proxyWG.Add(1)
	go func() {
		defer proxyWG.Done()
		bufPtr := pqZAPCopyBufPool.Get().(*[]byte)
		defer pqZAPCopyBufPool.Put(bufPtr)
		_, _ = io.CopyBuffer(backend, tc, *bufPtr)
		// Propagate client EOF through both TLS and TCP. The native module
		// retains a worker until it sees EOF. Preserve the response direction
		// for clients that half-close after their final request.
		if writer, ok := backend.(interface{ CloseWrite() error }); ok {
			if writer.CloseWrite() == nil {
				return
			}
		}
		_ = backend.Close()
	}()

	bufPtr := pqZAPCopyBufPool.Get().(*[]byte)
	_, _ = io.CopyBuffer(tc, backend, *bufPtr)
	pqZAPCopyBufPool.Put(bufPtr)
	_ = tc.Close()
	_ = backend.Close()
	proxyWG.Wait()
}

func verifyGatewayTLSState(state *tls.ConnectionState) error {
	if err := transport.VerifyPurePQTLSState(state); err != nil {
		return err
	}
	if state.DidResume || len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
		return fmt.Errorf("%w: fresh verified ML-DSA-65 mTLS client identity required", transport.ErrPurePQRequired)
	}
	for i, cert := range state.PeerCertificates {
		if !fleetCert(cert, i > 0) {
			return fmt.Errorf("%w: peer certificate[%d] must be ML-DSA-65 leaf / ML-DSA-65/87 issuer", transport.ErrPurePQRequired, i)
		}
	}
	for ci, chain := range state.VerifiedChains {
		for i, cert := range chain {
			if !fleetCert(cert, i > 0) {
				return fmt.Errorf("%w: verified chain[%d][%d] must be ML-DSA-65 leaf / ML-DSA-65/87 issuer", transport.ErrPurePQRequired, ci, i)
			}
		}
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
			if !fleetCert(parsed, i > 0) {
				return false, nil
			}
		}
		return true, nil
	}
	if cert.Leaf != nil {
		return fleetCert(cert.Leaf, false), nil
	}
	return false, fmt.Errorf("%w: empty certificate", transport.ErrPurePQRequired)
}

func verifyPurePQStaticCerts(cfg *tls.Config) error {
	if cfg == nil {
		return fmt.Errorf("%w: nil TLS config", transport.ErrPurePQRequired)
	}
	for i := range cfg.Certificates {
		ok, err := certChainIsMLDSA(&cfg.Certificates[i])
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: configured certificate[%d] is not FIPS 204 ML-DSA-65 (or ML-DSA-65/87 CA)", transport.ErrPurePQRequired, i)
		}
	}
	return nil
}

func parseMLDSACAPEM(pemBytes []byte) (allMLDSA bool, count int, err error) {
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
		if !fleetCert(parsed, true) {
			allMLDSA = false
		}
	}
	if count == 0 {
		return false, 0, nil
	}
	return allMLDSA, count, nil
}

// LoadServerTLSConfig loads a strict Pure-PQ mTLS 1.3 PEM certificate/key pair
// and client CA bundle (MLKEM1024 + ML-DSA-65 leaf / ML-DSA-65/87 CA).
func LoadServerTLSConfig(certFile, keyFile, caFile string) (*tls.Config, error) {
	tlsCfg, _, err := loadServerTLSConfig(certFile, keyFile, caFile)
	return tlsCfg, err
}

// LoadServerTLSConfigForConfig unconditionally loads a strict Pure-PQ mTLS 1.3
// ZAP server TLS config (MLKEM1024 + ML-DSA-65 leaf / ML-DSA-65/87 CA).
func LoadServerTLSConfigForConfig(cfg Config) (*tls.Config, bool, error) {
	if err := cfg.validateFleetPQ(); err != nil {
		return nil, false, err
	}
	return loadServerTLSConfig(cfg.ZAPTLSCert, cfg.ZAPTLSKey, cfg.ZAPTLSCA)
}

func loadServerTLSConfig(certFile, keyFile, caFile string) (*tls.Config, bool, error) {
	if strings.TrimSpace(certFile) == "" || strings.TrimSpace(keyFile) == "" {
		return nil, false, fmt.Errorf("%w: %w: ZAP server cert and key are required", ErrInvalidConfig, transport.ErrPurePQRequired)
	}
	if strings.TrimSpace(caFile) == "" {
		return nil, false, fmt.Errorf("%w: %w: ZAP client CA is required for Pure-PQ mTLS (one-way TLS forbidden)", ErrInvalidConfig, transport.ErrPurePQRequired)
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, false, fmt.Errorf("load ZAP TLS keypair: %w", err)
	}
	certMLDSA, err := certChainIsMLDSA(&cert)
	if err != nil {
		return nil, false, fmt.Errorf("inspect ZAP TLS certificate: %w", err)
	}
	if !certMLDSA {
		return nil, false, fmt.Errorf("%w: %w: ZAP server certificate must be FIPS 204 ML-DSA-65 leaf / ML-DSA-65/87 issuer", ErrInvalidConfig, transport.ErrPurePQRequired)
	}
	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		return nil, false, fmt.Errorf("read ZAP client CA %s: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, false, fmt.Errorf("parse ZAP client CA %s: no valid PEM certificates", caFile)
	}
	caMLDSA, caCount, err := parseMLDSACAPEM(pemBytes)
	if err != nil || caCount == 0 {
		return nil, false, fmt.Errorf("parse ZAP client CA %s: %w", caFile, err)
	}
	if !caMLDSA {
		return nil, false, fmt.Errorf("%w: %w: ZAP client CA must use FIPS 204 ML-DSA-65/87 certificates", ErrInvalidConfig, transport.ErrPurePQRequired)
	}

	base := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	strict, err := fleetTLS(base, true)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", transport.ErrPurePQRequired, err)
	}
	return transport.PurePQTLSConfig(strict), true, nil
}

// LoadClientTLSConfig builds an unconditional Pure-PQ mTLS 1.3 client *tls.Config
// (MLKEM1024 + ML-DSA-65 leaf / ML-DSA-65/87 CA) for connecting to hanzod Quasar ZAP (:9182).
func LoadClientTLSConfig(caFile, certFile, keyFile, serverName string, insecureSkipVerify bool) (*tls.Config, error) {
	tlsCfg, _, err := loadClientTLSConfig(caFile, certFile, keyFile, serverName, insecureSkipVerify)
	return tlsCfg, err
}

// BuildHanzodZAPStoreConfig builds a strict Pure-PQ mTLS 1.3 HanzodZAPStoreConfig
// for hanzod Quasar binary ZAP (:9182), failing closed if TLS materials are
// missing, insecure, or non-ML-DSA-65.
func BuildHanzodZAPStoreConfig(cfg Config) (HanzodZAPStoreConfig, error) {
	if err := cfg.validateFleetPQ(); err != nil {
		return HanzodZAPStoreConfig{}, err
	}
	haTLS, _, err := loadClientTLSConfig(
		cfg.HATLSCA, cfg.HATLSCert, cfg.HATLSKey, cfg.HATLSServer, cfg.HATLSInsecure,
	)
	if err != nil {
		return HanzodZAPStoreConfig{}, err
	}
	return HanzodZAPStoreConfig{
		Endpoints: cfg.HAEndpoints,
		Service:   defaultZAPService,
		NodeID:    cfg.NodeID,
		TLSConfig: haTLS,
		RequirePQ: true,
		PurePQ:    true,
	}, nil
}

func loadClientTLSConfig(caFile, certFile, keyFile, serverName string, insecureSkipVerify bool) (*tls.Config, bool, error) {
	if insecureSkipVerify {
		return nil, false, fmt.Errorf("%w: HANZO_HA_TLS_INSECURE_SKIP_VERIFY is forbidden under Pure-PQ mTLS 1.3", ErrInvalidConfig)
	}
	if strings.TrimSpace(caFile) == "" || strings.TrimSpace(certFile) == "" || strings.TrimSpace(keyFile) == "" {
		return nil, false, fmt.Errorf("%w: %w: HANZO_HA_TLS_CA, HANZO_HA_TLS_CERT, and HANZO_HA_TLS_KEY are required for Pure-PQ mTLS 1.3", ErrInvalidConfig, ErrPQConfigRequired)
	}
	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		return nil, false, fmt.Errorf("read HA TLS CA %s: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, false, fmt.Errorf("parse HA TLS CA %s: no valid PEM certificates", caFile)
	}
	caMLDSA, caCount, err := parseMLDSACAPEM(pemBytes)
	if err != nil || caCount == 0 {
		return nil, false, fmt.Errorf("parse HA TLS CA %s: %w", caFile, err)
	}
	if !caMLDSA {
		return nil, false, fmt.Errorf("%w: %w: %w: HA TLS CA must use FIPS 204 ML-DSA-65/87 certificates", ErrInvalidConfig, transport.ErrPurePQRequired, ErrNonPQCertificate)
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, false, fmt.Errorf("load HA client TLS keypair: %w", err)
	}
	certMLDSA, err := certChainIsMLDSA(&cert)
	if err != nil {
		return nil, false, fmt.Errorf("inspect HA client TLS certificate: %w", err)
	}
	if !certMLDSA {
		return nil, false, fmt.Errorf("%w: %w: %w: HA client certificate must be FIPS 204 ML-DSA-65 leaf / ML-DSA-65/87 issuer", ErrInvalidConfig, transport.ErrPurePQRequired, ErrNonPQCertificate)
	}
	base := &tls.Config{
		ServerName:   serverName,
		RootCAs:      pool,
		Certificates: []tls.Certificate{cert},
	}
	strict, err := fleetTLS(base, false)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w: %w", transport.ErrPurePQRequired, ErrNonPQCertificate, err)
	}
	return transport.PurePQTLSConfig(strict), true, nil
}
