// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"hanzo.ai/ha/lease"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if len(os.Args) > 1 && os.Args[1] == "--zap-gateway" {
		if err := runStandaloneZAPGateway(logger); err != nil {
			logger.Error("standalone PQ ZAP gateway error", "err", err)
			os.Exit(1)
		}
		return
	}

	cfg, err := LoadConfigFromEnv(os.Getenv, os.Environ())
	if err != nil {
		logger.Error("configuration error", "err", err)
		os.Exit(1)
	}

	var (
		store     lease.Store
		haReqPQ   bool
		haPurePQ  bool
		haBackend string
	)
	if len(cfg.QuasarKeeperEndpoints) > 0 {
		qkStore := NewQuasarKeeperStore(cfg.QuasarKeeperEndpoints, cfg.LeaseTTL)
		defer qkStore.Close()
		store = qkStore
		haBackend = "quasarkeeper"
	} else {
		zapCfg, err := BuildHanzodZAPStoreConfig(cfg)
		if err != nil {
			logger.Error("HA TLS configuration error", "err", err)
			os.Exit(1)
		}
		zapStore, err := NewHanzodZAPStore(zapCfg)
		if err != nil {
			logger.Error("HA ZAP store initialization error", "err", err)
			os.Exit(1)
		}
		defer zapStore.Close()
		store = zapStore
		haReqPQ = zapCfg.RequirePQ
		haPurePQ = zapCfg.PurePQ
		haBackend = "hanzod-zap"
	}

	logger.Info("starting hanzo-kv-ha supervisor (native Quasar HA + strict PQ ZAP)",
		"node", cfg.NodeID,
		"advertise", cfg.AdvertiseAddr,
		"local_addr", cfg.LocalAddr,
		"ha_backend", haBackend,
		"ha_endpoints", cfg.HAEndpoints,
		"quasarkeeper_endpoints", cfg.QuasarKeeperEndpoints,
		"lease_key", cfg.LeaseKey,
		"lease_ttl", cfg.LeaseTTL.String(),
		"renew_interval", cfg.RenewInterval.String(),
		"min_replicas_to_write", cfg.MinReplicasToWrite,
		"ha_require_pq", haReqPQ,
		"ha_pure_pq", haPurePQ,
		"pq_zap_listen", cfg.ZAPPQListen,
		"zap_pure_pq", cfg.ZAPPurePQ,
		"zap_fence_writes", cfg.ZAPFenceWrites,
		"managed_process", cfg.ManagedProcess,
	)

	kvClient := NewRESPClient(cfg.LocalAddr, cfg.Username, cfg.Password)
	if strings.HasPrefix(strings.TrimSpace(cfg.LocalAddr), "tls://") ||
		strings.HasPrefix(strings.TrimSpace(cfg.LocalAddr), "rediss://") ||
		(cfg.Port == 0 && cfg.TLSPort > 0) {
		kvTLS, err := LoadClientTLSConfig(cfg.TLSCA, cfg.TLSCert, cfg.TLSKey, cfg.TLSServerName, false)
		if err != nil {
			logger.Error("KV local TLS configuration error", "err", err)
			os.Exit(1)
		}
		kvClient.TLSConfig = kvTLS
	}

	var proc ProcessController
	if cfg.ManagedProcess {
		proc = newOSProcessController(cfg, kvClient, os.Args[1:], logger)
	}

	sup, err := NewSupervisor(cfg, store, kvClient, proc, SupervisorOptions{
		PQZAPEnabled: cfg.ZAPPQListen != "",
		Logger:       logger,
	})
	if err != nil {
		logger.Error("failed to initialize supervisor", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var zapGW *PQZAPGateway
	if cfg.ZAPPQListen != "" {
		zapTLS, _, err := LoadServerTLSConfigForConfig(cfg)
		if err != nil {
			logger.Error("PQ ZAP TLS configuration error", "err", err)
			os.Exit(1)
		}
		var backendTLS *tls.Config
		if cfg.ZAPTLSCA != "" && cfg.ZAPTLSCert != "" && cfg.ZAPTLSKey != "" {
			sn := cfg.TLSServerName
			if sn == "" {
				sn = "localhost"
			}
			backendTLS, err = LoadClientTLSConfig(cfg.ZAPTLSCA, cfg.ZAPTLSCert, cfg.ZAPTLSKey, sn, false)
			if err != nil {
				logger.Error("PQ ZAP backend TLS configuration error", "err", err)
				os.Exit(1)
			}
		}
		zapGW, err = NewPQZAPGateway(PQZAPConfig{
			ListenAddr:       cfg.ZAPPQListen,
			BackendAddr:      cfg.ZAPBackendAddr,
			TLSConfig:        zapTLS,
			BackendTLSConfig: backendTLS,
			FenceWrites:      cfg.ZAPFenceWrites,
			WriteAuthorized:  func() bool { return sup.Status().WriteAuthorized },
			Logger:           logger,
		})
		if err != nil {
			logger.Error("failed to start PQ ZAP gateway", "err", err)
			os.Exit(1)
		}
		go func() {
			if err := zapGW.Serve(ctx); err != nil {
				logger.Error("PQ ZAP gateway exited with error", "err", err)
			}
		}()
		defer func() { _ = zapGW.Close() }()
	}

	var httpSrv *http.Server
	if cfg.HealthAddr != "" {
		httpSrv = startHealthServer(cfg.HealthAddr, sup, logger)
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = httpSrv.Shutdown(shutCtx)
		}()
	}

	if err := sup.Run(ctx); err != nil {
		logger.Error("supervisor exited with error", "err", err)
		os.Exit(1)
	}
}

func newHealthHandler(sup *Supervisor) http.Handler {
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, code int, st SupervisorStatus) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(st)
	}

	mux.HandleFunc("/primary", func(w http.ResponseWriter, _ *http.Request) {
		st := sup.Status()
		if st.Role == RolePrimary && st.WriteAuthorized {
			writeJSON(w, http.StatusOK, st)
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, st)
	})
	mux.HandleFunc("/replica", func(w http.ResponseWriter, _ *http.Request) {
		st := sup.Status()
		if st.Role == RoleReplica {
			writeJSON(w, http.StatusOK, st)
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, st)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		st := sup.Status()
		if st.Role == RolePrimary || st.Role == RoleReplica {
			writeJSON(w, http.StatusOK, st)
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, st)
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, sup.Status())
	})
	return mux
}

func startHealthServer(addr string, sup *Supervisor, logger *slog.Logger) *http.Server {
	srv := &http.Server{
		Addr:              addr,
		Handler:           newHealthHandler(sup),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		logger.Info("serving KV HA probe endpoints", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("KV HA probe HTTP server failed", "err", err)
		}
	}()
	return srv
}

// osProcessController manages the local `kvd` daemon process.
type osProcessController struct {
	cfg       Config
	kv        KVAdminClient
	extraArgs []string
	logger    *slog.Logger

	mu   sync.Mutex
	cmd  *exec.Cmd
	done chan struct{}
}

func newOSProcessController(cfg Config, kv KVAdminClient, extraArgs []string, logger *slog.Logger) *osProcessController {
	return &osProcessController{
		cfg:       cfg,
		kv:        kv,
		extraArgs: append([]string(nil), extraArgs...),
		logger:    logger,
	}
}

func (p *osProcessController) IsRunning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd == nil || p.cmd.Process == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *osProcessController) Start(ctx context.Context) error {
	p.mu.Lock()
	if p.cmd != nil {
		select {
		case <-p.done:
			p.cmd = nil
		default:
			p.mu.Unlock()
			return nil
		}
	}
	p.mu.Unlock()

	if err := os.MkdirAll(p.cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("create KV data dir %s: %w", p.cfg.DataDir, err)
	}

	kvBin := resolveKVBin("kvd", "kv-server", "valkey-server")
	args := buildKVArgs(p.cfg, p.extraArgs, func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	})

	cmd := exec.Command(kvBin, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if p.cfg.ZAPPQListen != "" {
		// Pin raw C ZAP socket strictly to loopback behind PQ ZAP gateway.
		backendHost, backendPort := splitHostPort(p.cfg.ZAPBackendAddr, 9654)
		if backendHost == "" {
			backendHost = "127.0.0.1"
		}
		cmd.Env = append(cmd.Env,
			"KV_ZAP_BIND="+backendHost,
			"KV_ZAP_PORT="+strconv.Itoa(backendPort),
		)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", kvBin, err)
	}

	done := make(chan struct{})
	p.mu.Lock()
	p.cmd = cmd
	p.done = done
	p.mu.Unlock()

	go func() {
		if err := cmd.Wait(); err != nil {
			p.logger.Warn("kvd process exited", "err", err)
		}
		close(done)
	}()

	return p.waitReady(ctx, done)
}

func (p *osProcessController) Stop(ctx context.Context) error {
	p.mu.Lock()
	cmd := p.cmd
	done := p.done
	p.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Signal(syscall.SIGKILL)
			}
		case <-time.After(15 * time.Second):
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Signal(syscall.SIGKILL)
			}
		}
	}

	p.mu.Lock()
	p.cmd = nil
	p.done = nil
	p.mu.Unlock()
	return nil
}

func (p *osProcessController) waitReady(ctx context.Context, done <-chan struct{}) error {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return errors.New("kvd exited before becoming ready")
		default:
		}
		pingCtx, cancel := context.WithTimeout(ctx, time.Second)
		err := p.kv.Ping(pingCtx)
		cancel()
		if err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errors.New("timed out waiting for kvd to become ready")
}

func buildKVArgs(cfg Config, extraArgs []string, fileExists func(string) bool) []string {
	args := []string{
		"--bind", "0.0.0.0",
		"--port", strconv.Itoa(cfg.Port),
		"--dir", cfg.DataDir,
		"--protected-mode", "no",
		// Start fail-closed against writes until Quasar lease is won.
		"--min-replicas-to-write", strconv.Itoa(fencedMinReplicasToWrite),
		"--replica-read-only", "yes",
	}
	if cfg.TLSPort > 0 {
		args = append(args,
			"--tls-port", strconv.Itoa(cfg.TLSPort),
			"--tls-cert-file", cfg.TLSCert,
			"--tls-key-file", cfg.TLSKey,
			"--tls-ca-cert-file", cfg.TLSCA,
			"--tls-protocols", "TLSv1.3",
			"--tls-groups", cfg.TLSGroups,
			"--tls-auth-clients", cfg.TLSAuthClients,
		)
	}
	if cfg.TLSReplication {
		args = append(args, "--tls-replication", "yes")
	}
	if host, advPort := splitHostPort(cfg.AdvertiseAddr, cfg.Port); host != "" {
		args = append(args, "--replica-announce-ip", host)
		if advPort > 0 {
			args = append(args, "--replica-announce-port", strconv.Itoa(advPort))
		}
	}
	if cfg.ACLFile != "" {
		args = append(args, "--aclfile", cfg.ACLFile)
	}
	if cfg.IncludeFile != "" {
		args = append(args, "--include", cfg.IncludeFile)
	}
	if cfg.Password != "" {
		args = append(args, "--requirepass", cfg.Password, "--masterauth", cfg.Password)
	}
	if cfg.ZAPModulePath != "" && (fileExists == nil || fileExists(cfg.ZAPModulePath)) {
		args = append(args, "--loadmodule", cfg.ZAPModulePath)
	}
	args = append(args, extraArgs...)
	return args
}

func resolveKVBin(names ...string) string {
	for _, name := range names {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return names[0]
}

func firstEnvValue(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// runStandaloneZAPGateway runs a Pure-PQ mTLS 1.3 gateway (:9653) fronting
// local kvd's native OpenSSL Pure-PQ mTLS 1.3 zap.so (127.0.0.1:9654).
// Both hops enforce Pure-PQ mTLS 1.3 (MLKEM1024 + ML-DSA-65, zero plaintext).
// Using Go 1.27's TLS 1.3 listener on :9653 guarantees seamless interop with
// Go 1.27 clients running default tlsauth=all (Go issue #84037) as well as
// OpenSSL 3.5+/4.x and Rust Pure-PQ clients.
func runStandaloneZAPGateway(logger *slog.Logger) error {
	listenAddr := firstEnvValue("KV_ZAP_PQ_LISTEN")
	if listenAddr == "" {
		port := firstEnvValue("KV_ZAP_PORT")
		if port == "" {
			port = "9653"
		}
		bind := firstEnvValue("KV_ZAP_BIND")
		listenAddr = bind + ":" + port
	}
	backendAddr := firstEnvValue("KV_ZAP_BACKEND_ADDR")
	if backendAddr == "" {
		backendAddr = "127.0.0.1:9654"
	}

	tlsDir := firstEnvValue("HANZO_PQ_TLS_DIR")
	if tlsDir == "" {
		tlsDir = "/etc/hanzo/pq-zap-tls"
	}
	caFile := firstEnvValue("ZAP_TLS_CA", "KV_ZAP_TLS_CA", "HANZO_ZAP_TLS_CA")
	if caFile == "" {
		caFile = tlsDir + "/ca.crt"
	}
	certFile := firstEnvValue("ZAP_TLS_CERT", "KV_ZAP_TLS_CERT", "HANZO_ZAP_TLS_CERT")
	if certFile == "" {
		certFile = tlsDir + "/tls.crt"
	}
	keyFile := firstEnvValue("ZAP_TLS_KEY", "KV_ZAP_TLS_KEY", "HANZO_ZAP_TLS_KEY")
	if keyFile == "" {
		keyFile = tlsDir + "/tls.key"
	}
	backendServerName := firstEnvValue("KV_ZAP_BACKEND_SERVER_NAME", "HANZO_ZAP_TLS_SERVER_NAME")
	if backendServerName == "" {
		backendServerName = "localhost"
	}

	srvTLS, _, err := loadServerTLSConfig(certFile, keyFile, caFile)
	if err != nil {
		return fmt.Errorf("server TLS: %w", err)
	}
	backendTLS, err := LoadClientTLSConfig(caFile, certFile, keyFile, backendServerName, false)
	if err != nil {
		return fmt.Errorf("backend TLS: %w", err)
	}

	gw, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:       listenAddr,
		BackendAddr:      backendAddr,
		TLSConfig:        srvTLS,
		BackendTLSConfig: backendTLS,
		Logger:           logger,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	defer func() { _ = gw.Close() }()
	return gw.Serve(ctx)
}
