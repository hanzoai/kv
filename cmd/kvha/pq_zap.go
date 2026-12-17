// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"zap-proto.io/go/transport"
)

const (
	defaultPQZAPDialTimeout      = 3 * time.Second
	defaultPQZAPHandshakeTimeout = 5 * time.Second
)

// ErrZAPWriteFenced is returned when a PQ ZAP connection is refused because
// write fencing is enabled and this node does not currently hold write authorization.
var ErrZAPWriteFenced = errors.New("kvha/pqzap: node not write-authorized (fail-closed)")

// PQZAPConfig configures the strict Post-Quantum TLS 1.3 (X25519MLKEM768) ZAP gateway.
type PQZAPConfig struct {
	ListenAddr       string
	BackendAddr      string
	TLSConfig        *tls.Config
	FenceWrites      bool
	WriteAuthorized  func() bool
	DialTimeout      time.Duration
	HandshakeTimeout time.Duration
	Logger           *slog.Logger
}

// PQZAPGateway terminates strict Post-Quantum TLS 1.3 (X25519MLKEM768) via
// zap-proto.io/go/transport.WrapPQListener, verifies transport.VerifyPQTLSState
// on every accepted connection, optionally enforces Quasar write fencing, and
// proxies ZAP frames to local loopback `kvd` (e.g. 127.0.0.1:9654).
type PQZAPGateway struct {
	cfg    PQZAPConfig
	ln     net.Listener
	logger *slog.Logger

	closed    atomic.Bool
	fencedCnt atomic.Uint64
	wg        sync.WaitGroup
}

// NewPQZAPGateway binds ListenAddr and wraps it in transport.WrapPQListener
// enforcing TLS 1.3 + X25519MLKEM768 fail-closed.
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

	rawLn, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("kvha/pqzap: listen %s: %w", cfg.ListenAddr, err)
	}
	pqLn := transport.WrapPQListener(rawLn, cfg.TLSConfig)

	return &PQZAPGateway{
		cfg:    cfg,
		ln:     pqLn,
		logger: logger,
	}, nil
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

	g.logger.Info("serving strict PQ ZAP gateway (TLS 1.3 + X25519MLKEM768)",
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
	if err := transport.VerifyPQTLSState(&state); err != nil {
		g.logger.Warn("PQ ZAP connection failed strict PQ verification (fail-closed)",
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

// LoadServerTLSConfig loads a PEM certificate/key pair (and optional client CA for mTLS)
// for the strict PQ ZAP listener.
func LoadServerTLSConfig(certFile, keyFile, caFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load ZAP TLS keypair: %w", err)
	}
	cfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
	}
	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read ZAP client CA %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("parse ZAP client CA %s: no valid PEM certificates", caFile)
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return transport.PQTLSConfig(cfg), nil
}

// LoadClientTLSConfig builds a PQ-pinned client *tls.Config for connecting to
// hanzod Quasar (:2379) when TLS material is configured.
func LoadClientTLSConfig(caFile, certFile, keyFile, serverName string, insecureSkipVerify bool) (*tls.Config, error) {
	if caFile == "" && certFile == "" && keyFile == "" && !insecureSkipVerify {
		return nil, nil
	}
	cfg := &tls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: insecureSkipVerify,
	}
	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read HA TLS CA %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("parse HA TLS CA %s: no valid PEM certificates", caFile)
		}
		cfg.RootCAs = pool
	}
	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return nil, fmt.Errorf("%w: both HANZO_HA_TLS_CERT and HANZO_HA_TLS_KEY must be set", ErrInvalidConfig)
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("load HA client TLS keypair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return transport.PQTLSConfig(cfg), nil
}
