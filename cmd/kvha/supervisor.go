// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/ha"
	"hanzo.ai/ha/adapters"
	"hanzo.ai/ha/lease"
)

const (
	defaultKVPort            = 6379
	defaultKVLocalAddr       = "127.0.0.1:6379"
	defaultKVDataDir         = "/data"
	defaultKVMasterName      = "hanzo-kv"
	defaultKVMinReplicas     = 1
	defaultKVZAPModulePath   = "/usr/lib/kv/modules/zap.so"
	defaultKVZAPBackendAddr  = "127.0.0.1:9654"
	defaultHAEndpoints       = "127.0.0.1:9182"
	defaultHALeaseTTL        = 15 * time.Second
	defaultHARenewInterval   = 5 * time.Second
	defaultHAHealthAddr      = ":8008"
	defaultPQTLSPath         = "/etc/hanzo/pq-zap-tls"
	defaultPQTLSServerName   = "hanzo-pq-zap.internal"
	defaultKVTLSGroups       = "MLKEM1024"
	defaultKVTLSAuthClients  = "yes"
	fencedMinReplicasToWrite = 999
)

var (
	// ErrSentinelRejected is returned fail-closed whenever any legacy Sentinel
	// environment variable is present; Hanzo KV uses native Quasar HA exclusively.
	ErrSentinelRejected = errors.New("kvha: legacy SENTINEL_* environment variables are forbidden; Hanzo KV uses native hanzoai/ha Quasar consensus (KV_* and HANZO_HA_*)")
	// ErrInvalidConfig is returned when required KV_* or HANZO_HA_* configuration is missing or invalid.
	ErrInvalidConfig = errors.New("kvha: invalid configuration")
)

// Role represents the current HA role of the supervised local `kvd` instance.
type Role string

const (
	RoleUnknown Role = "unknown"
	RolePrimary Role = "primary"
	RoleReplica Role = "replica"
	RoleDemoted Role = "demoted"
)

// Config holds the KV HA and native fleet settings loaded from the environment.
type Config struct {
	NodeID             string
	AdvertiseAddr      string
	LocalAddr          string
	Port               int
	DataDir            string
	Username           string
	Password           string
	MasterName         string
	MinReplicasToWrite int
	ManagedProcess     bool
	ZAPModulePath      string
	ACLFile            string
	IncludeFile        string

	// Native Pure-PQ TLS 1.3 listener & replica-to-primary replication on `kvd`
	// (OpenSSL 3.5+ MLKEM1024 + FIPS 204 ML-DSA-65).
	TLSPort        int
	TLSReplication bool
	TLSCert        string
	TLSKey         string
	TLSCA          string
	TLSGroups      string
	TLSAuthClients string
	TLSServerName  string

	HAEndpoints           []string
	QuasarKeeperEndpoints []string
	LeaseKey              string
	LeaseTTL              time.Duration
	RenewInterval         time.Duration
	HARequirePQ           bool
	HAPurePQ              bool
	HATLSCA               string
	HATLSCert             string
	HATLSKey              string
	HATLSServer           string
	HATLSInsecure         bool

	HealthAddr     string
	ZAPPQListen    string
	ZAPBackendAddr string
	ZAPTLSCert     string
	ZAPTLSKey      string
	ZAPTLSCA       string
	ZAPPurePQ      bool
	ZAPFenceWrites bool
}

// CanonicalKVLeaseKey returns the canonical Quasar lease key for Hanzo KV
// from adapters.DataPlaneByName("kv") ("/hanzo/ha/kv/master").
func CanonicalKVLeaseKey() string {
	if dp, ok := adapters.DataPlaneByName("kv"); ok && dp.LeaseKey != "" {
		return dp.LeaseKey
	}
	return "/hanzo/ha/kv/master"
}

// RejectSentinelEnv scans raw KEY=VALUE environment entries and fails closed if
// any legacy Redis/Valkey Sentinel environment variable is present.
func RejectSentinelEnv(environ []string) error {
	var rejected []string
	for _, entry := range environ {
		k, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(strings.TrimSpace(k))
		if strings.HasPrefix(upper, "SENTINEL_") ||
			strings.HasPrefix(upper, "KV_SENTINEL_") ||
			strings.HasPrefix(upper, "REDIS_SENTINEL_") ||
			strings.HasPrefix(upper, "VALKEY_SENTINEL_") {
			rejected = append(rejected, k)
		}
	}
	if len(rejected) > 0 {
		return fmt.Errorf("%w: found %s", ErrSentinelRejected, strings.Join(rejected, ", "))
	}
	return nil
}

// LoadConfigFromEnv parses and validates Config from canonical KV_* and HANZO_HA_* env vars.
func LoadConfigFromEnv(lookup func(string) string, environ []string) (Config, error) {
	if err := RejectSentinelEnv(environ); err != nil {
		return Config{}, err
	}
	get := func(k string) string {
		if lookup == nil {
			return ""
		}
		return strings.TrimSpace(lookup(k))
	}

	healthAddr := get("KV_HA_HEALTH_ADDR")
	if healthAddr == "" {
		healthAddr = get("HANZO_HA_HEALTH_ADDR")
	}
	healthAddr = defaultIfEmpty(healthAddr, defaultHAHealthAddr)

	cfg := Config{
		NodeID:             get("KV_NODE_ID"),
		AdvertiseAddr:      get("KV_ADVERTISE_ADDR"),
		LocalAddr:          defaultIfEmpty(get("KV_LOCAL_ADDR"), defaultKVLocalAddr),
		Port:               defaultKVPort,
		DataDir:            defaultIfEmpty(get("KV_DATA_DIR"), defaultKVDataDir),
		Username:           get("KV_USER"),
		Password:           get("KV_PASSWORD"),
		MasterName:         defaultIfEmpty(get("KV_MASTER_NAME"), defaultKVMasterName),
		MinReplicasToWrite: defaultKVMinReplicas,
		ManagedProcess:     true,
		ZAPModulePath:      defaultIfEmpty(get("KV_ZAP_MODULE_PATH"), defaultKVZAPModulePath),
		ACLFile:            get("KV_ACL_FILE"),
		IncludeFile:        get("KV_INCLUDE"),

		TLSCert:        get("KV_TLS_CERT"),
		TLSKey:         get("KV_TLS_KEY"),
		TLSCA:          get("KV_TLS_CA"),
		TLSGroups:      defaultIfEmpty(get("KV_TLS_GROUPS"), defaultKVTLSGroups),
		TLSAuthClients: defaultIfEmpty(get("KV_TLS_AUTH_CLIENTS"), defaultKVTLSAuthClients),
		TLSServerName:  defaultIfEmpty(get("KV_TLS_SERVER_NAME"), defaultPQTLSServerName),

		HAEndpoints:           splitCSV(defaultIfEmpty(get("HANZO_HA_ENDPOINTS"), defaultHAEndpoints)),
		QuasarKeeperEndpoints: splitCSV(defaultIfEmpty(get("HANZO_QUASAR_KEEPER_ENDPOINTS"), get("QUASAR_KEEPER_ENDPOINTS"))),
		LeaseKey:              defaultIfEmpty(get("HANZO_HA_LEASE_KEY"), CanonicalKVLeaseKey()),
		LeaseTTL:              defaultHALeaseTTL,
		RenewInterval:         defaultHARenewInterval,
		HARequirePQ:           true,
		HAPurePQ:              true,
		HATLSCA:               get("HANZO_HA_TLS_CA"),
		HATLSCert:             get("HANZO_HA_TLS_CERT"),
		HATLSKey:              get("HANZO_HA_TLS_KEY"),
		HATLSServer:           get("HANZO_HA_TLS_SERVER_NAME"),

		HealthAddr:     healthAddr,
		ZAPPQListen:    get("KV_ZAP_PQ_LISTEN"),
		ZAPBackendAddr: defaultIfEmpty(get("KV_ZAP_BACKEND_ADDR"), defaultKVZAPBackendAddr),
		ZAPTLSCert:     get("KV_ZAP_TLS_CERT"),
		ZAPTLSKey:      get("KV_ZAP_TLS_KEY"),
		ZAPTLSCA:       get("KV_ZAP_TLS_CA"),
		ZAPPurePQ:      true,
	}

	if rawTLSPort := get("KV_TLS_PORT"); rawTLSPort != "" {
		p, err := strconv.Atoi(rawTLSPort)
		if err != nil || p < 0 || p > 65535 {
			return Config{}, fmt.Errorf("%w: invalid KV_TLS_PORT %q", ErrInvalidConfig, rawTLSPort)
		}
		cfg.TLSPort = p
	}
	if rawTLSRepl := get("KV_TLS_REPLICATION"); rawTLSRepl != "" {
		b, err := parseBool(rawTLSRepl)
		if err != nil {
			return Config{}, fmt.Errorf("%w: invalid KV_TLS_REPLICATION %q", ErrInvalidConfig, rawTLSRepl)
		}
		cfg.TLSReplication = b
	}

	// Canonical zero-config PQ-TLS bundle auto-load from /etc/hanzo/pq-zap-tls
	// (overridable via HANZO_PQ_TLS_DIR or explicit per-file env vars).
	explicitTLSDir := get("HANZO_PQ_TLS_DIR")
	tlsDir := defaultIfEmpty(explicitTLSDir, defaultPQTLSPath)
	if explicitTLSDir != "" || tlsBundleExists(tlsDir) {
		if cfg.HATLSCA == "" && cfg.HATLSCert == "" && cfg.HATLSKey == "" {
			cfg.HATLSCA = filepath.Join(tlsDir, "ca.crt")
			cfg.HATLSCert = filepath.Join(tlsDir, "tls.crt")
			cfg.HATLSKey = filepath.Join(tlsDir, "tls.key")
			if cfg.HATLSServer == "" {
				cfg.HATLSServer = defaultPQTLSServerName
			}
		}
		if cfg.ZAPTLSCA == "" && cfg.ZAPTLSCert == "" && cfg.ZAPTLSKey == "" {
			cfg.ZAPTLSCA = filepath.Join(tlsDir, "ca.crt")
			cfg.ZAPTLSCert = filepath.Join(tlsDir, "tls.crt")
			cfg.ZAPTLSKey = filepath.Join(tlsDir, "tls.key")
		}
		if (cfg.TLSPort > 0 || cfg.TLSReplication) &&
			cfg.TLSCA == "" && cfg.TLSCert == "" && cfg.TLSKey == "" {
			cfg.TLSCA = filepath.Join(tlsDir, "ca.crt")
			cfg.TLSCert = filepath.Join(tlsDir, "tls.crt")
			cfg.TLSKey = filepath.Join(tlsDir, "tls.key")
		}
	}

	// Ignore Kubernetes service-link URLs (e.g. tcp://10.43.x.x:6380) injected when enableServiceLinks=true.
	if rawPort := get("KV_PORT"); rawPort != "" && !isKubernetesServiceLink(rawPort) {
		p, err := strconv.Atoi(rawPort)
		if err != nil || p < 0 || p > 65535 {
			return Config{}, fmt.Errorf("%w: invalid KV_PORT %q", ErrInvalidConfig, rawPort)
		}
		cfg.Port = p
		if get("KV_LOCAL_ADDR") == "" {
			if p > 0 {
				cfg.LocalAddr = fmt.Sprintf("127.0.0.1:%d", p)
			} else if cfg.TLSPort > 0 {
				cfg.LocalAddr = fmt.Sprintf("tls://127.0.0.1:%d", cfg.TLSPort)
			}
		}
	}
	if rawMinRep := get("KV_MIN_REPLICAS_TO_WRITE"); rawMinRep != "" {
		n, err := strconv.Atoi(rawMinRep)
		if err != nil || n < 0 {
			return Config{}, fmt.Errorf("%w: invalid KV_MIN_REPLICAS_TO_WRITE %q", ErrInvalidConfig, rawMinRep)
		}
		cfg.MinReplicasToWrite = n
	}
	if rawManaged := get("KV_MANAGED_PROCESS"); rawManaged != "" {
		b, err := parseBool(rawManaged)
		if err != nil {
			return Config{}, fmt.Errorf("%w: invalid KV_MANAGED_PROCESS %q", ErrInvalidConfig, rawManaged)
		}
		cfg.ManagedProcess = b
	}
	if rawTTL := get("HANZO_HA_LEASE_TTL"); rawTTL != "" {
		d, err := time.ParseDuration(rawTTL)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("%w: invalid HANZO_HA_LEASE_TTL %q", ErrInvalidConfig, rawTTL)
		}
		cfg.LeaseTTL = d
	}
	if rawRenew := get("HANZO_HA_RENEW_INTERVAL"); rawRenew != "" {
		d, err := time.ParseDuration(rawRenew)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("%w: invalid HANZO_HA_RENEW_INTERVAL %q", ErrInvalidConfig, rawRenew)
		}
		cfg.RenewInterval = d
	}
	if rawFence := get("KV_ZAP_FENCE_WRITES"); rawFence != "" {
		b, err := parseBool(rawFence)
		if err != nil {
			return Config{}, fmt.Errorf("%w: invalid KV_ZAP_FENCE_WRITES %q", ErrInvalidConfig, rawFence)
		}
		cfg.ZAPFenceWrites = b
	}

	if strings.EqualFold(cfg.HealthAddr, "off") || strings.EqualFold(cfg.HealthAddr, "none") {
		cfg.HealthAddr = ""
	}
	if strings.EqualFold(cfg.ZAPPQListen, "off") || strings.EqualFold(cfg.ZAPPQListen, "none") {
		cfg.ZAPPQListen = ""
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate enforces required fields and safety invariants on Config.
func (c Config) Validate() error {
	if err := c.validateFleetPQ(); err != nil {
		return err
	}
	if strings.TrimSpace(c.NodeID) == "" {
		return fmt.Errorf("%w: KV_NODE_ID is required", ErrInvalidConfig)
	}
	if strings.TrimSpace(c.AdvertiseAddr) == "" {
		return fmt.Errorf("%w: KV_ADVERTISE_ADDR is required", ErrInvalidConfig)
	}
	if strings.TrimSpace(c.LocalAddr) == "" {
		return fmt.Errorf("%w: KV_LOCAL_ADDR must not be empty", ErrInvalidConfig)
	}
	if c.MinReplicasToWrite < 0 {
		return fmt.Errorf("%w: KV_MIN_REPLICAS_TO_WRITE must be >= 0", ErrInvalidConfig)
	}
	if len(c.HAEndpoints) == 0 && len(c.QuasarKeeperEndpoints) == 0 {
		return fmt.Errorf("%w: HANZO_HA_ENDPOINTS or HANZO_QUASAR_KEEPER_ENDPOINTS must not be empty", ErrInvalidConfig)
	}
	if strings.TrimSpace(c.LeaseKey) == "" {
		return fmt.Errorf("%w: HANZO_HA_LEASE_KEY must not be empty", ErrInvalidConfig)
	}
	if c.LeaseTTL <= 0 {
		return fmt.Errorf("%w: HANZO_HA_LEASE_TTL must be positive", ErrInvalidConfig)
	}
	if c.RenewInterval <= 0 || c.RenewInterval >= c.LeaseTTL {
		return fmt.Errorf("%w: HANZO_HA_RENEW_INTERVAL (%s) must be > 0 and < HANZO_HA_LEASE_TTL (%s)",
			ErrInvalidConfig, c.RenewInterval, c.LeaseTTL)
	}
	if c.Port == 0 && c.TLSPort == 0 {
		return fmt.Errorf("%w: at least one of KV_PORT or KV_TLS_PORT must be > 0", ErrInvalidConfig)
	}
	if c.TLSPort > 0 || c.TLSReplication {
		if c.TLSPort <= 0 {
			return fmt.Errorf("%w: KV_TLS_PORT must be > 0 when KV_TLS_REPLICATION is enabled", ErrInvalidConfig)
		}
		if c.TLSCert == "" || c.TLSKey == "" || c.TLSCA == "" {
			return fmt.Errorf("%w: KV_TLS_CERT, KV_TLS_KEY, and KV_TLS_CA are required when KV_TLS_PORT or KV_TLS_REPLICATION is enabled", ErrInvalidConfig)
		}
		if err := validateKVTLSGroups(c.TLSGroups); err != nil {
			return err
		}
		switch strings.ToLower(c.TLSAuthClients) {
		case "yes", "optional", "no":
		default:
			return fmt.Errorf("%w: invalid KV_TLS_AUTH_CLIENTS %q (must be yes, optional, or no)", ErrInvalidConfig, c.TLSAuthClients)
		}
	}
	if c.ZAPPQListen != "" {
		if c.ZAPTLSCert == "" || c.ZAPTLSKey == "" || c.ZAPTLSCA == "" {
			return fmt.Errorf("%w: KV_ZAP_TLS_CERT, KV_ZAP_TLS_KEY, and KV_ZAP_TLS_CA are required when KV_ZAP_PQ_LISTEN is enabled (one-way TLS forbidden)", ErrInvalidConfig)
		}
		if strings.TrimSpace(c.ZAPBackendAddr) == "" {
			return fmt.Errorf("%w: KV_ZAP_BACKEND_ADDR is required when KV_ZAP_PQ_LISTEN is enabled", ErrInvalidConfig)
		}
	}
	return nil
}

// ProcessController abstracts local `kvd` lifecycle management (child process or sidecar no-op).
type ProcessController interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	IsRunning() bool
}

// SupervisorStatus is a concurrency-safe snapshot of the supervisor's HA state.
type SupervisorStatus struct {
	Node               string `json:"node"`
	AdvertiseAddr      string `json:"advertise_addr"`
	Role               Role   `json:"role"`
	WriteAuthorized    bool   `json:"write_authorized"`
	Epoch              uint64 `json:"epoch"`
	Leader             string `json:"leader,omitempty"`
	LeaderAddr         string `json:"leader_addr,omitempty"`
	FollowingLeader    string `json:"following_leader,omitempty"`
	MinReplicasToWrite int    `json:"min_replicas_to_write"`
	PQZAPEnabled       bool   `json:"pq_zap_enabled"`
	LastError          string `json:"last_error,omitempty"`
}

// SupervisorOptions configures optional collaborators for Supervisor (primarily for testing).
type SupervisorOptions struct {
	PQZAPEnabled bool
	Now          func() time.Time
	Logger       *slog.Logger
}

// Supervisor manages a local Hanzo KV (`kvd`) instance under unified Quasar HA
// (`adapters.KVCoordinator` with StrictQuasar: true, zero Redis Sentinel),
// monotonic epoch fencing, and fail-closed demotion.
type Supervisor struct {
	cfg          Config
	store        lease.Store
	coord        *adapters.KVCoordinator
	kv           KVAdminClient
	proc         ProcessController
	pqZAPEnabled bool
	now          func() time.Time
	logger       *slog.Logger

	mu              sync.RWMutex
	role            Role
	writeAuthorized bool
	activeLease     lease.WriterLease
	hasLease        bool
	highWaterEpoch  uint64
	followingLeader string
	followingAddr   string
	lastErr         string
}

// NewSupervisor constructs a validated Quasar HA KV supervisor backed strictly
// by adapters.KVCoordinator with StrictQuasar=true (zero Sentinel allowed).
func NewSupervisor(
	cfg Config,
	store lease.Store,
	kv KVAdminClient,
	proc ProcessController,
	opts SupervisorOptions,
) (*Supervisor, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if store == nil {
		return nil, fmt.Errorf("%w: lease store is required", ErrInvalidConfig)
	}
	if kv == nil {
		return nil, fmt.Errorf("%w: KV admin client is required", ErrInvalidConfig)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	s := &Supervisor{
		cfg:          cfg,
		store:        store,
		kv:           kv,
		proc:         proc,
		pqZAPEnabled: opts.PQZAPEnabled || cfg.ZAPPQListen != "",
		now:          nowFn,
		logger:       logger,
		role:         RoleUnknown,
	}

	coordMinRep := cfg.MinReplicasToWrite
	if coordMinRep <= 0 {
		coordMinRep = 1
	}
	coord, err := adapters.NewKVCoordinator(adapters.KVCoordinatorConfig{
		ServiceKey:         cfg.LeaseKey,
		MasterName:         cfg.MasterName,
		NativeQuasar:       true,
		StrictQuasar:       true,
		Candidates:         []ha.Member{{ID: cfg.NodeID, Addr: cfg.AdvertiseAddr}},
		Store:              store,
		MinReplicasToWrite: coordMinRep,
		LeaseTTL:           cfg.LeaseTTL,
		PingKV: func(_ string) bool {
			ctx, cancel := context.WithTimeout(context.Background(), defaultRESPTimeout)
			defer cancel()
			return kv.Ping(ctx) == nil
		},
		RoleCheckFn: func(_ string) (string, bool) {
			ctx, cancel := context.WithTimeout(context.Background(), defaultRESPTimeout)
			defer cancel()
			info, err := kv.Role(ctx)
			if err != nil {
				return "", false
			}
			return info.Role, true
		},
		HandoffHook: &localKVHandoffHook{sup: s},
		Now:         nowFn,
	})
	if err != nil {
		return nil, fmt.Errorf("kvha: init strict Quasar KVCoordinator: %w", err)
	}
	s.coord = coord
	return s, nil
}

// Coordinator returns the underlying StrictQuasar KVCoordinator (for inspection/testing).
func (s *Supervisor) Coordinator() *adapters.KVCoordinator {
	return s.coord
}

// Status returns a concurrency-safe snapshot of the supervisor's HA state.
func (s *Supervisor) Status() SupervisorStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := SupervisorStatus{
		Node:               s.cfg.NodeID,
		AdvertiseAddr:      s.cfg.AdvertiseAddr,
		Role:               s.role,
		WriteAuthorized:    s.writeAuthorized,
		Epoch:              s.highWaterEpoch,
		FollowingLeader:    s.followingLeader,
		MinReplicasToWrite: s.cfg.MinReplicasToWrite,
		PQZAPEnabled:       s.pqZAPEnabled,
		LastError:          s.lastErr,
	}
	if s.hasLease {
		st.Epoch = s.activeLease.Epoch
		st.Leader = s.activeLease.Node
		st.LeaderAddr = s.activeLease.Addr
	}
	return st
}

// Run executes the continuous Quasar HA reconciliation loop until ctx is canceled.
// Before first election it fences local `kvd` fail-closed; on shutdown it demotes
// fail-closed and stops local `kvd` cleanly.
func (s *Supervisor) Run(ctx context.Context) error {
	if s.proc != nil && !s.proc.IsRunning() {
		if err := s.proc.Start(ctx); err != nil {
			s.setLastError(err)
			return fmt.Errorf("kvha: start local kvd: %w", err)
		}
	}
	// Fail-closed startup fence before election so an un-elected local `kvd`
	// cannot accept writes while waiting for Quasar consensus.
	if err := s.applyWriteFence(ctx); err != nil {
		s.logger.Warn("startup fail-closed fence reported error", "node", s.cfg.NodeID, "err", err)
	}

	if err := s.ReconcileOnce(ctx); err != nil {
		s.logger.Warn("initial HA reconcile error", "node", s.cfg.NodeID, "err", err)
	}
	ticker := time.NewTicker(s.cfg.RenewInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if s.Status().Role == RolePrimary || s.Status().WriteAuthorized {
				_ = s.demoteFailClosed(shutdownCtx, "shutdown", "")
			}
			if s.proc != nil {
				_ = s.proc.Stop(shutdownCtx)
			}
			return nil
		case <-ticker.C:
			if err := s.ReconcileOnce(ctx); err != nil {
				s.logger.Warn("HA reconcile error", "node", s.cfg.NodeID, "err", err)
			}
		}
	}
}

// ReconcileOnce performs a single deterministic, fail-closed Quasar HA reconciliation cycle.
func (s *Supervisor) ReconcileOnce(ctx context.Context) error {
	if s.proc != nil && !s.proc.IsRunning() {
		if err := s.proc.Start(ctx); err != nil {
			s.setLastError(err)
			s.markDemoted()
			return fmt.Errorf("kvha: local kvd not running: %w", err)
		}
	}

	now := s.now().UTC()
	rec, err := s.store.Get(ctx, s.cfg.LeaseKey)
	if err != nil {
		// FAIL CLOSED on Quasar consensus / quorum loss.
		s.setLastError(err)
		if demoteErr := s.demoteFailClosed(ctx, "quorum lost", ""); demoteErr != nil {
			return fmt.Errorf("%w: %v (fail-closed demotion also reported: %v)", lease.ErrQuorumLost, err, demoteErr)
		}
		return fmt.Errorf("%w: %v", lease.ErrQuorumLost, err)
	}

	if !rec.Exists {
		return s.acquireLease(ctx)
	}

	cur := rec.Lease
	if cur.Epoch < s.getHighWaterEpoch() {
		staleErr := fmt.Errorf("%w: observed epoch %d < high_water %d", lease.ErrStaleEpoch, cur.Epoch, s.getHighWaterEpoch())
		s.setLastError(staleErr)
		_ = s.demoteFailClosed(ctx, "stale epoch read", "")
		return staleErr
	}
	s.recordObservedLease(cur)

	expired := !now.Before(cur.ExpiresAt)

	// Case 1: We are the recorded Quasar lease owner.
	if cur.Node == s.cfg.NodeID {
		if expired {
			if s.currentRole() == RolePrimary || s.Status().WriteAuthorized {
				if err := s.demoteFailClosed(ctx, "own lease expired", ""); err != nil {
					s.setLastError(err)
					return err
				}
			}
			return s.acquireLease(ctx)
		}
		return s.renewPrimary(ctx, rec, now)
	}

	// Case 2: Another node owns the Quasar lease.
	if s.currentRole() == RolePrimary || s.Status().WriteAuthorized {
		leaderAddr := ""
		if !expired {
			leaderAddr = cur.Addr
		}
		if err := s.demoteFailClosed(ctx, "lease lost to "+cur.Node, leaderAddr); err != nil {
			s.setLastError(err)
			return err
		}
	}

	if !expired {
		return s.followLeader(ctx, cur)
	}

	// Recorded lease owned by another node has expired -> failover via Quasar CAS.
	return s.acquireLease(ctx)
}

func (s *Supervisor) acquireLease(ctx context.Context) error {
	if err := s.kv.Ping(ctx); err != nil {
		s.setLastError(err)
		s.markDemoted()
		return fmt.Errorf("kvha: local kvd unhealthy before election: %w", err)
	}

	// Pass max(connectedReplicas, coordMinRep) so cold-start bootstrap succeeds
	// while local kvd enforces `CONFIG SET min-replicas-to-write <N>` on writes.
	connected := s.cfg.MinReplicasToWrite
	if connected <= 0 {
		connected = 1
	}
	if info, err := s.kv.Role(ctx); err == nil && info.ConnectedReplicas > connected {
		connected = info.ConnectedReplicas
	}

	self := ha.Member{ID: s.cfg.NodeID, Addr: s.cfg.AdvertiseAddr}
	wl, err := s.coord.HandoffMaster(ctx, self, connected)
	if err != nil {
		s.setLastError(err)
		_ = s.demoteFailClosed(ctx, "lease acquisition failed", "")
		return err
	}

	s.mu.Lock()
	s.role = RolePrimary
	s.writeAuthorized = true
	s.activeLease = wl
	s.hasLease = true
	if wl.Epoch > s.highWaterEpoch {
		s.highWaterEpoch = wl.Epoch
	}
	s.followingLeader = ""
	s.followingAddr = ""
	s.lastErr = ""
	s.mu.Unlock()

	s.logger.Info("acquired Quasar KV master lease",
		"node", s.cfg.NodeID,
		"epoch", wl.Epoch,
		"min_replicas_to_write", s.cfg.MinReplicasToWrite,
	)
	return nil
}

func (s *Supervisor) renewPrimary(ctx context.Context, rec lease.Record, now time.Time) error {
	if err := s.kv.Ping(ctx); err != nil {
		s.setLastError(err)
		_ = s.demoteFailClosed(ctx, "local kvd unhealthy during renewal", "")
		return fmt.Errorf("kvha: local kvd ping failed during renewal: %w", err)
	}

	// Ensure local kvd is promoted as master with configured write-safety posture.
	if s.currentRole() != RolePrimary || !s.Status().WriteAuthorized {
		if err := s.promoteLocalKV(ctx); err != nil {
			s.setLastError(err)
			_ = s.demoteFailClosed(ctx, "local promotion failed", "")
			return err
		}
	} else if info, err := s.kv.Role(ctx); err == nil && info.Role != "master" {
		if err := s.promoteLocalKV(ctx); err != nil {
			s.setLastError(err)
			_ = s.demoteFailClosed(ctx, "re-promote drifted master failed", "")
			return err
		}
	}

	next := rec.Lease
	next.Addr = s.cfg.AdvertiseAddr
	next.TTLSec = int(s.cfg.LeaseTTL.Seconds())
	next.UpdatedAt = now
	next.ExpiresAt = now.Add(s.cfg.LeaseTTL)

	if err := s.coord.VerifyMasterEpoch(next); err != nil {
		s.setLastError(err)
		_ = s.demoteFailClosed(ctx, "monotonic epoch check failed", "")
		return err
	}

	ok, latest, err := s.store.CompareAndSwap(ctx, s.cfg.LeaseKey, rec.ModRev, next)
	if err != nil {
		s.setLastError(err)
		_ = s.demoteFailClosed(ctx, "lease renewal store error", "")
		return fmt.Errorf("%w: lease renewal failed: %v", lease.ErrQuorumLost, err)
	}
	if !ok {
		leaderAddr := ""
		if latest.Exists && latest.Lease.Node != s.cfg.NodeID {
			leaderAddr = latest.Lease.Addr
			s.recordObservedLease(latest.Lease)
		}
		_ = s.demoteFailClosed(ctx, "lease renewal CAS lost", leaderAddr)
		err := fmt.Errorf("%w: lease renewal CAS conflict", lease.ErrStaleEpoch)
		s.setLastError(err)
		return err
	}

	s.mu.Lock()
	s.role = RolePrimary
	s.writeAuthorized = true
	s.activeLease = next
	s.hasLease = true
	if next.Epoch > s.highWaterEpoch {
		s.highWaterEpoch = next.Epoch
	}
	s.followingLeader = ""
	s.followingAddr = ""
	s.lastErr = ""
	s.mu.Unlock()
	return nil
}

func (s *Supervisor) followLeader(ctx context.Context, leader lease.WriterLease) error {
	host, port := splitHostPort(leader.Addr, defaultKVPort)
	if host == "" {
		return s.demoteFailClosed(ctx, "leader address empty", "")
	}

	if err := s.kv.ConfigSet(ctx, "replica-read-only", "yes"); err != nil {
		s.setLastError(err)
		return fmt.Errorf("kvha: set replica-read-only yes: %w", err)
	}

	needReplicaOf := true
	if info, err := s.kv.Role(ctx); err == nil {
		if info.Role == "slave" && info.MasterHost == host && info.MasterPort == port {
			needReplicaOf = false
		}
	}
	if needReplicaOf {
		if err := s.kv.ReplicaOf(ctx, host, port); err != nil {
			s.setLastError(err)
			_ = s.applyWriteFence(ctx)
			return fmt.Errorf("kvha: REPLICAOF %s %d failed: %w", host, port, err)
		}
	}

	s.mu.Lock()
	s.role = RoleReplica
	s.writeAuthorized = false
	s.activeLease = leader
	s.hasLease = true
	if leader.Epoch > s.highWaterEpoch {
		s.highWaterEpoch = leader.Epoch
	}
	s.followingLeader = leader.Node
	s.followingAddr = leader.Addr
	s.lastErr = ""
	s.mu.Unlock()
	return nil
}

// demoteFailClosed revokes write authorization immediately and fences local `kvd`
// either by pointing it to a known leader (`REPLICAOF <host> <port>`) or by
// applying the unreachable min-replicas-to-write fence (999) + replica-read-only.
func (s *Supervisor) demoteFailClosed(ctx context.Context, reason, leaderAddr string) error {
	s.markDemoted()
	s.logger.Warn("fail-closed KV demotion",
		"node", s.cfg.NodeID,
		"reason", reason,
		"leader_addr", leaderAddr,
	)

	var errs []error
	if err := s.applyWriteFence(ctx); err != nil {
		errs = append(errs, err)
	}
	if strings.TrimSpace(leaderAddr) != "" {
		host, port := splitHostPort(leaderAddr, defaultKVPort)
		if host != "" {
			if err := s.kv.ReplicaOf(ctx, host, port); err != nil {
				errs = append(errs, fmt.Errorf("REPLICAOF %s %d: %w", host, port, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Supervisor) applyWriteFence(ctx context.Context) error {
	var errs []error
	if err := s.kv.ConfigSet(ctx, "min-replicas-to-write", strconv.Itoa(fencedMinReplicasToWrite)); err != nil {
		errs = append(errs, fmt.Errorf("CONFIG SET min-replicas-to-write %d: %w", fencedMinReplicasToWrite, err))
	}
	if err := s.kv.ConfigSet(ctx, "replica-read-only", "yes"); err != nil {
		errs = append(errs, fmt.Errorf("CONFIG SET replica-read-only yes: %w", err))
	}
	return errors.Join(errs...)
}

func (s *Supervisor) promoteLocalKV(ctx context.Context) error {
	if err := s.kv.ReplicaOf(ctx, "NO", 0); err != nil {
		return fmt.Errorf("kvha: REPLICAOF NO ONE failed: %w", err)
	}
	if err := s.kv.ConfigSet(ctx, "min-replicas-to-write", strconv.Itoa(s.cfg.MinReplicasToWrite)); err != nil {
		return fmt.Errorf("kvha: CONFIG SET min-replicas-to-write %d failed: %w", s.cfg.MinReplicasToWrite, err)
	}
	if err := s.kv.ConfigSet(ctx, "replica-read-only", "yes"); err != nil {
		return fmt.Errorf("kvha: CONFIG SET replica-read-only yes failed: %w", err)
	}
	return nil
}

// localKVHandoffHook implements adapters.KVMasterHandoffHook for local `kvd`.
type localKVHandoffHook struct {
	sup *Supervisor
}

func (h *localKVHandoffHook) DemoteFormerMaster(_ context.Context, formerAddr, newMasterAddr string) error {
	// Each KV pod runs its own fail-closed Quasar supervisor which self-demotes
	// immediately on quorum/lease loss; do not block failover on a dead peer.
	h.sup.logger.Info("Quasar epoch handoff fencing former master",
		"former_addr", formerAddr,
		"new_master_addr", newMasterAddr,
	)
	return nil
}

func (h *localKVHandoffHook) PromoteMaster(ctx context.Context, _ string, _ int) error {
	return h.sup.promoteLocalKV(ctx)
}

func (s *Supervisor) markDemoted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.role = RoleDemoted
	s.writeAuthorized = false
}

func (s *Supervisor) currentRole() Role {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.role
}

func (s *Supervisor) getHighWaterEpoch() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.highWaterEpoch
}

func (s *Supervisor) recordObservedLease(wl lease.WriterLease) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeLease = wl
	s.hasLease = true
	if wl.Epoch > s.highWaterEpoch {
		s.highWaterEpoch = wl.Epoch
	}
}

func (s *Supervisor) setLastError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.lastErr = err.Error()
	} else {
		s.lastErr = ""
	}
}

func splitHostPort(addr string, defaultPort int) (string, int) {
	addr = strings.TrimSpace(addr)
	if host, rawPort, err := net.SplitHostPort(addr); err == nil {
		if p, perr := strconv.Atoi(rawPort); perr == nil && p > 0 {
			return host, p
		}
		return host, defaultPort
	}
	return addr, defaultPort
}

func defaultIfEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return strings.TrimSpace(v)
}

func splitCSV(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func validateKVTLSGroups(groups string) error {
	tokens := strings.Split(groups, ":")
	var valid int
	for _, raw := range tokens {
		g := strings.TrimSpace(raw)
		if g == "" {
			continue
		}
		switch strings.ToUpper(g) {
		case "MLKEM1024", "ML-KEM-1024", "MLKEM768", "ML-KEM-768", "X25519MLKEM768":
			valid++
		default:
			return fmt.Errorf("%w: KV_TLS_GROUPS group %q is forbidden (classical-only curves rejected fail-closed; use MLKEM1024)", ErrInvalidConfig, g)
		}
	}
	if valid == 0 {
		return fmt.Errorf("%w: KV_TLS_GROUPS must specify at least one post-quantum ML-KEM group (e.g. MLKEM1024)", ErrInvalidConfig)
	}
	return nil
}

func isKubernetesServiceLink(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "tcp://") ||
		strings.HasPrefix(low, "udp://") ||
		strings.HasPrefix(low, "sctp://")
}

func parseBool(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("expected boolean value, got %q", v)
	}
}
