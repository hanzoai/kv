// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/ha/lease"
	"zap-proto.io/go/transport"
)

// Native hanzod Pure-PQ binary ZAP lease wire constants (1-to-1 with
// hanzod daemon/src/ha/quasar_zap.rs and pubsub/quasarha/hanzod_zap.go).
const (
	zapOpLeaseGet        uint16 = 0x40
	zapOpLeaseGetResp    uint16 = 0x41
	zapOpLeaseCreate     uint16 = 0x42
	zapOpLeaseCreateResp uint16 = 0x43
	zapOpLeaseCAS        uint16 = 0x44
	zapOpLeaseCASResp    uint16 = 0x45

	zapLeaseErrOK          uint8 = 0
	zapLeaseErrConflict    uint8 = 1
	zapLeaseErrStaleEpoch  uint8 = 2
	zapLeaseErrInvalidKey  uint8 = 3
	zapLeaseErrUnavailable uint8 = 4
	zapLeaseErrMalformed   uint8 = 5

	zapWireVersion2      uint16 = 2
	zapHeaderSize               = 16
	zapMaxNodeIDLen             = 60
	zapCorrelatedHdrSize        = 8
	zapReqFlagReq        uint32 = 1
	zapReqFlagResp       uint32 = 2
	zapMaxFrameSize             = 4 * 1024 * 1024
	zapMaxRetainedBuf           = 64 * 1024

	// 4 (LE len) + 8 (corr hdr) + 16 (ZAP hdr) + 8 (raw payload rel/len)
	zapReqEnvelopeSize = 4 + zapCorrelatedHdrSize + zapHeaderSize + 8

	defaultZAPService    = "kv"
	defaultZAPRPCTimeout = 3 * time.Second
	defaultZAPPort       = "9182"
)

// HanzodZAPStoreConfig configures a native Pure-PQ binary ZAP (:9182) lease
// store speaking directly to hanzod's Quasar HA lease plane (opcodes 0x40-0x45,
// zero etcd/kine, zero gRPC).
type HanzodZAPStoreConfig struct {
	Endpoints  []string
	Service    string
	NodeID     string
	TLSConfig  *tls.Config
	RequirePQ  bool
	PurePQ     bool
	RPCTimeout time.Duration
}

// HanzodZAPStore implements hanzo.ai/ha/lease.Store over persistent pooled
// Pure-PQ mTLS 1.3 binary ZAP connections to hanzod (:9182).
type HanzodZAPStore struct {
	endpoints []string
	service   string
	nodeID    string
	timeout   time.Duration
	tlsCfg    *tls.Config

	idx    atomic.Uint32
	corrID atomic.Uint32

	connMu   sync.Mutex
	conn     net.Conn
	connAddr string
	br       *bufio.Reader
	txBuf    []byte
	rxBuf    []byte
	closed   bool
}

var _ lease.Store = (*HanzodZAPStore)(nil)

// normalizeZAPEndpoint converts zap://, zap+pq://, zap+purepq://, or bare
// host:port endpoints into host:port for native Pure-PQ ZAP (:9182). Legacy
// :2379 and :9183 ports are transparently mapped to :9182.
func normalizeZAPEndpoint(raw string) string {
	ep := strings.TrimSpace(raw)
	if ep == "" {
		return ""
	}
	for _, pfx := range []string{"zap+purepq://", "zap+pq://", "zap://", "https://", "http://"} {
		if strings.HasPrefix(strings.ToLower(ep), pfx) {
			ep = ep[len(pfx):]
			break
		}
	}
	if i := strings.IndexByte(ep, '/'); i >= 0 {
		ep = ep[:i]
	}
	ep = strings.TrimSpace(ep)
	if ep == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(ep)
	if err != nil {
		return net.JoinHostPort(ep, defaultZAPPort)
	}
	if port == "" || port == "9183" || port == "2379" {
		port = defaultZAPPort
	}
	return net.JoinHostPort(host, port)
}

func defaultKVZAPNodeID() string {
	host, _ := os.Hostname()
	if strings.TrimSpace(host) != "" {
		return "kv-ha-" + strings.TrimSpace(host)
	}
	return "kv-ha"
}

// NewHanzodZAPStore constructs a fail-closed Pure-PQ binary ZAP lease store.
func NewHanzodZAPStore(cfg HanzodZAPStoreConfig) (*HanzodZAPStore, error) {
	var eps []string
	for _, raw := range cfg.Endpoints {
		if norm := normalizeZAPEndpoint(raw); norm != "" {
			eps = append(eps, norm)
		}
	}
	if len(eps) == 0 {
		return nil, fmt.Errorf("%w: no hanzod ZAP endpoints configured", lease.ErrInvalidConfig)
	}
	if cfg.TLSConfig == nil {
		return nil, fmt.Errorf("%w: %w: Pure-PQ mTLS 1.3 TLSConfig is required for native ZAP lease store", ErrInvalidConfig, ErrPQConfigRequired)
	}
	strictTLS, err := fleetTLS(cfg.TLSConfig, false)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: %w", transport.ErrPurePQRequired, ErrNonPQCertificate, err)
	}
	zapTLS := transport.PurePQTLSConfig(strictTLS)
	if zapTLS.ServerName == "" {
		zapTLS.ServerName = defaultPQTLSServerName
	}

	timeout := cfg.RPCTimeout
	if timeout <= 0 {
		timeout = defaultZAPRPCTimeout
	}
	service := strings.TrimSpace(cfg.Service)
	if service == "" {
		service = defaultZAPService
	}
	nodeID := strings.TrimSpace(cfg.NodeID)
	if nodeID == "" {
		nodeID = defaultKVZAPNodeID()
	}

	return &HanzodZAPStore{
		endpoints: eps,
		service:   service,
		nodeID:    nodeID,
		timeout:   timeout,
		tlsCfg:    zapTLS,
		txBuf:     make([]byte, 0, 512),
		rxBuf:     make([]byte, 0, 512),
	}, nil
}

// TLSConfig returns a clone of the enforced Pure-PQ mTLS 1.3 client TLS config.
func (s *HanzodZAPStore) TLSConfig() *tls.Config {
	if s.tlsCfg == nil {
		return nil
	}
	return s.tlsCfg.Clone()
}

// Endpoints returns the normalized native ZAP endpoint list.
func (s *HanzodZAPStore) Endpoints() []string {
	return append([]string(nil), s.endpoints...)
}

// Close closes any active persistent Pure-PQ ZAP connection.
func (s *HanzodZAPStore) Close() error {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	s.closed = true
	return s.closeConnLocked()
}

func (s *HanzodZAPStore) closeConnLocked() error {
	if s.conn == nil {
		return nil
	}
	err := s.conn.Close()
	s.conn = nil
	s.connAddr = ""
	return err
}

func (s *HanzodZAPStore) advanceEndpoint() {
	s.idx.Add(1)
}

type zapLeaseWireResp struct {
	OK      bool
	Exists  bool
	ErrCode uint8
	ModRev  int64
	Value   []byte
	Err     string
}

type zapLeaseDecodedResp struct {
	OK      bool
	ErrCode uint8
	Err     string
	Rec     lease.Record
}

func (s *HanzodZAPStore) dialConnLocked(ctx context.Context, addr string) (net.Conn, error) {
	if s.closed {
		return nil, errors.New("kvha/zap: store closed")
	}
	deadline := time.Now().Add(s.timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: s.timeout, KeepAlive: 30 * time.Second},
		Config:    s.tlsCfg.Clone(),
	}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial Pure-PQ ZAP: %w", err)
	}
	_ = conn.SetDeadline(deadline)

	if s.br == nil {
		s.br = bufio.NewReaderSize(conn, 4096)
	} else {
		s.br.Reset(conn)
	}

	if err := zapWriteLEFrame(conn, zapEncodeNodeIDHandshake(s.nodeID)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write ZAP handshake: %w", err)
	}
	peerHS, err := s.readLEFrameLocked(s.br)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read ZAP handshake: %w", err)
	}
	if _, ok := zapDecodeNodeIDHandshake(peerHS); !ok {
		_ = conn.Close()
		return nil, errors.New("invalid ZAP peer handshake")
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// readLEFrameLocked reads a length-prefixed LE frame into s.rxBuf (zero-alloc on steady state).
// Returned slice aliases s.rxBuf and is only valid while s.connMu is held.
func (s *HanzodZAPStore) readLEFrameLocked(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n == 0 || int(n) > zapMaxFrameSize {
		return nil, fmt.Errorf("invalid ZAP frame length %d", n)
	}
	need := int(n)
	if cap(s.rxBuf) < need {
		s.rxBuf = make([]byte, need)
	} else {
		s.rxBuf = s.rxBuf[:need]
	}
	if _, err := io.ReadFull(r, s.rxBuf); err != nil {
		return nil, err
	}
	return s.rxBuf, nil
}

// prepareReqFrameLocked reserves a single contiguous wire buffer in s.txBuf:
// [4B LE frameLen][8B corrHdr][16B ZAP hdr][8B raw field hdr][payloadLen bytes]
// and returns the payload slice to be filled in place.
func (s *HanzodZAPStore) prepareReqFrameLocked(corrID uint32, op uint16, payloadLen int) ([]byte, []byte) {
	total := zapReqEnvelopeSize + payloadLen
	if cap(s.txBuf) < total {
		s.txBuf = make([]byte, total)
	} else {
		s.txBuf = s.txBuf[:total]
	}
	buf := s.txBuf
	frameLen := total - 4
	zapLen := zapHeaderSize + 8 + payloadLen

	binary.LittleEndian.PutUint32(buf[0:4], uint32(frameLen))
	binary.LittleEndian.PutUint32(buf[4:8], corrID)
	binary.LittleEndian.PutUint32(buf[8:12], zapReqFlagReq)

	zap := buf[12:]
	zap[0], zap[1], zap[2], zap[3] = 'Z', 'A', 'P', 0
	binary.LittleEndian.PutUint16(zap[4:6], zapWireVersion2)
	binary.LittleEndian.PutUint16(zap[6:8], op<<8)
	binary.LittleEndian.PutUint32(zap[8:12], zapHeaderSize)
	binary.LittleEndian.PutUint32(zap[12:16], uint32(zapLen))
	if payloadLen > 0 {
		binary.LittleEndian.PutUint32(zap[zapHeaderSize:zapHeaderSize+4], 8)
		binary.LittleEndian.PutUint32(zap[zapHeaderSize+4:zapHeaderSize+8], uint32(payloadLen))
	} else {
		binary.LittleEndian.PutUint32(zap[zapHeaderSize:zapHeaderSize+4], 0)
		binary.LittleEndian.PutUint32(zap[zapHeaderSize+4:zapHeaderSize+8], 0)
	}
	return buf, buf[zapReqEnvelopeSize:total]
}

func (s *HanzodZAPStore) exchangeLocked(
	ctx context.Context,
	conn net.Conn,
	reqOp, expectedRespOp uint16,
	payloadLen int,
	fillPayload func(dst []byte),
) (zapLeaseDecodedResp, error) {
	deadline := time.Now().Add(s.timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	defer func() { _ = conn.SetDeadline(time.Time{}) }()

	corrID := s.corrID.Add(1)
	wire, payloadDst := s.prepareReqFrameLocked(corrID, reqOp, payloadLen)
	fillPayload(payloadDst)

	// Single Write emits one TLS 1.3 AEAD record instead of two.
	if _, err := conn.Write(wire); err != nil {
		return zapLeaseDecodedResp{}, fmt.Errorf("write ZAP lease req 0x%x: %w", reqOp, err)
	}
	for {
		raw, err := s.readLEFrameLocked(s.br)
		if err != nil {
			return zapLeaseDecodedResp{}, fmt.Errorf("read ZAP lease resp: %w", err)
		}
		gotCorr, flag, inner, ok := zapUnwrapCorrelated(raw)
		if !ok || flag != zapReqFlagResp || gotCorr != corrID {
			continue
		}
		op, rpay, ok := zapDecodeRawSlice(inner)
		if !ok {
			return zapLeaseDecodedResp{}, errors.New("malformed ZAP frame")
		}
		if op != expectedRespOp {
			return zapLeaseDecodedResp{}, fmt.Errorf("unexpected ZAP resp op 0x%x (want 0x%x)", op, expectedRespOp)
		}
		parsed, ok := zapDecodeLeaseRespZeroCopy(rpay)
		if !ok {
			return zapLeaseDecodedResp{}, errors.New("malformed binary lease resp")
		}
		rec, err := decodeZAPLeaseRecord(parsed)
		if err != nil {
			return zapLeaseDecodedResp{}, err
		}
		if cap(s.rxBuf) > zapMaxRetainedBuf {
			s.rxBuf = make([]byte, 0, 512)
		}
		if cap(s.txBuf) > zapMaxRetainedBuf {
			s.txBuf = make([]byte, 0, 512)
		}
		return zapLeaseDecodedResp{
			OK:      parsed.OK,
			ErrCode: parsed.ErrCode,
			Err:     parsed.Err,
			Rec:     rec,
		}, nil
	}
}

func (s *HanzodZAPStore) doSingle(
	ctx context.Context,
	addr string,
	reqOp, expectedRespOp uint16,
	payloadLen int,
	fillPayload func(dst []byte),
) (zapLeaseDecodedResp, error) {
	s.connMu.Lock()
	defer s.connMu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		reused := false
		if s.conn == nil || s.connAddr != addr {
			_ = s.closeConnLocked()
			conn, err := s.dialConnLocked(ctx, addr)
			if err != nil {
				return zapLeaseDecodedResp{}, err
			}
			s.conn = conn
			s.connAddr = addr
		} else {
			reused = true
		}

		resp, err := s.exchangeLocked(ctx, s.conn, reqOp, expectedRespOp, payloadLen, fillPayload)
		if err == nil {
			return resp, nil
		}
		_ = s.closeConnLocked()
		if !reused || ctx.Err() != nil {
			return zapLeaseDecodedResp{}, err
		}
	}
	return zapLeaseDecodedResp{}, errors.New("kvha/zap: lease RPC failed after reconnect")
}

func (s *HanzodZAPStore) roundTrip(
	ctx context.Context,
	reqOp, expectedRespOp uint16,
	payloadLen int,
	fillPayload func(dst []byte),
) (zapLeaseDecodedResp, error) {
	var lastErr error
	n := len(s.endpoints)
	start := int(s.idx.Load()) % n
	for i := 0; i < n; i++ {
		ep := s.endpoints[(start+i)%n]
		if ctx.Err() != nil {
			return zapLeaseDecodedResp{}, ctx.Err()
		}
		resp, err := s.doSingle(ctx, ep, reqOp, expectedRespOp, payloadLen, fillPayload)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", ep, err)
			s.advanceEndpoint()
			continue
		}
		if !resp.OK && resp.ErrCode == zapLeaseErrUnavailable {
			lastErr = fmt.Errorf("%s: unavailable: %s", ep, resp.Err)
			s.advanceEndpoint()
			continue
		}
		if resp.OK || resp.ErrCode == zapLeaseErrConflict || resp.ErrCode == zapLeaseErrStaleEpoch {
			return resp, nil
		}
		return resp, fmt.Errorf("kvha/zap op 0x%x failed (code=%d): %s", reqOp, resp.ErrCode, resp.Err)
	}
	if lastErr == nil {
		lastErr = lease.ErrQuorumLost
	}
	return zapLeaseDecodedResp{}, fmt.Errorf("%w: %v", lease.ErrQuorumLost, lastErr)
}

func decodeZAPLeaseRecord(resp zapLeaseWireResp) (lease.Record, error) {
	if !resp.Exists || len(resp.Value) == 0 ||
		(len(resp.Value) == 4 && resp.Value[0] == 'n' && resp.Value[1] == 'u' && resp.Value[2] == 'l' && resp.Value[3] == 'l') {
		return lease.Record{Exists: false, ModRev: resp.ModRev}, nil
	}
	var wl lease.WriterLease
	if err := json.Unmarshal(resp.Value, &wl); err != nil {
		return lease.Record{}, fmt.Errorf("kvha/zap decode lease: %w", err)
	}
	return lease.Record{
		Lease:  wl,
		ModRev: resp.ModRev,
		Exists: true,
	}, nil
}

// Get reads the current lease record over native Pure-PQ binary ZAP (:9182).
func (s *HanzodZAPStore) Get(ctx context.Context, key string) (lease.Record, error) {
	resp, err := s.roundTrip(ctx, zapOpLeaseGet, zapOpLeaseGetResp, 2+len(key), func(dst []byte) {
		binary.LittleEndian.PutUint16(dst[0:2], uint16(len(key)))
		copy(dst[2:], key)
	})
	if err != nil {
		return lease.Record{}, err
	}
	return resp.Rec, nil
}

// Create atomically creates key if absent over native Pure-PQ binary ZAP (:9182).
func (s *HanzodZAPStore) Create(ctx context.Context, key string, next lease.WriterLease) (bool, lease.Record, error) {
	if next.Epoch == 0 || strings.TrimSpace(next.Node) == "" {
		return false, lease.Record{}, fmt.Errorf("%w: positive epoch and node required", lease.ErrInvalidConfig)
	}
	val, err := json.Marshal(next)
	if err != nil {
		return false, lease.Record{}, err
	}
	payLen := 2 + len(key) + 2 + len(s.service) + 4 + len(val)
	resp, err := s.roundTrip(ctx, zapOpLeaseCreate, zapOpLeaseCreateResp, payLen, func(dst []byte) {
		pos := 0
		binary.LittleEndian.PutUint16(dst[pos:pos+2], uint16(len(key)))
		pos += 2
		copy(dst[pos:], key)
		pos += len(key)
		binary.LittleEndian.PutUint16(dst[pos:pos+2], uint16(len(s.service)))
		pos += 2
		copy(dst[pos:], s.service)
		pos += len(s.service)
		binary.LittleEndian.PutUint32(dst[pos:pos+4], uint32(len(val)))
		pos += 4
		copy(dst[pos:], val)
	})
	if err != nil {
		return false, lease.Record{}, err
	}
	return resp.OK, resp.Rec, nil
}

// CompareAndSwap atomically updates key if ModRev matches over native Pure-PQ binary ZAP (:9182).
func (s *HanzodZAPStore) CompareAndSwap(ctx context.Context, key string, expectedModRev int64, next lease.WriterLease) (bool, lease.Record, error) {
	if next.Epoch == 0 || strings.TrimSpace(next.Node) == "" {
		return false, lease.Record{}, fmt.Errorf("%w: positive epoch and node required", lease.ErrInvalidConfig)
	}
	val, err := json.Marshal(next)
	if err != nil {
		return false, lease.Record{}, err
	}
	payLen := 2 + len(key) + 8 + 2 + len(s.service) + 4 + len(val)
	resp, err := s.roundTrip(ctx, zapOpLeaseCAS, zapOpLeaseCASResp, payLen, func(dst []byte) {
		pos := 0
		binary.LittleEndian.PutUint16(dst[pos:pos+2], uint16(len(key)))
		pos += 2
		copy(dst[pos:], key)
		pos += len(key)
		binary.LittleEndian.PutUint64(dst[pos:pos+8], uint64(expectedModRev))
		pos += 8
		binary.LittleEndian.PutUint16(dst[pos:pos+2], uint16(len(s.service)))
		pos += 2
		copy(dst[pos:], s.service)
		pos += len(s.service)
		binary.LittleEndian.PutUint32(dst[pos:pos+4], uint32(len(val)))
		pos += 4
		copy(dst[pos:], val)
	})
	if err != nil {
		return false, lease.Record{}, err
	}
	return resp.OK, resp.Rec, nil
}

func zapEncodeLeaseGetReq(key string) []byte {
	out := make([]byte, 2+len(key))
	binary.LittleEndian.PutUint16(out[0:2], uint16(len(key)))
	copy(out[2:], key)
	return out
}

func zapEncodeLeaseCreateReq(key, service string, value []byte) []byte {
	out := make([]byte, 2+len(key)+2+len(service)+4+len(value))
	pos := 0
	binary.LittleEndian.PutUint16(out[pos:pos+2], uint16(len(key)))
	pos += 2
	copy(out[pos:], key)
	pos += len(key)
	binary.LittleEndian.PutUint16(out[pos:pos+2], uint16(len(service)))
	pos += 2
	copy(out[pos:], service)
	pos += len(service)
	binary.LittleEndian.PutUint32(out[pos:pos+4], uint32(len(value)))
	pos += 4
	copy(out[pos:], value)
	return out
}

func zapEncodeLeaseCASReq(key string, expectedModRev int64, service string, value []byte) []byte {
	out := make([]byte, 2+len(key)+8+2+len(service)+4+len(value))
	pos := 0
	binary.LittleEndian.PutUint16(out[pos:pos+2], uint16(len(key)))
	pos += 2
	copy(out[pos:], key)
	pos += len(key)
	binary.LittleEndian.PutUint64(out[pos:pos+8], uint64(expectedModRev))
	pos += 8
	binary.LittleEndian.PutUint16(out[pos:pos+2], uint16(len(service)))
	pos += 2
	copy(out[pos:], service)
	pos += len(service)
	binary.LittleEndian.PutUint32(out[pos:pos+4], uint32(len(value)))
	pos += 4
	copy(out[pos:], value)
	return out
}

func zapDecodeLeaseRespZeroCopy(raw []byte) (zapLeaseWireResp, bool) {
	if len(raw) < 15 {
		return zapLeaseWireResp{}, false
	}
	okVal := raw[0] != 0
	exists := raw[1] != 0
	errCode := raw[2]
	modRev := int64(binary.LittleEndian.Uint64(raw[3:11]))
	vlen := int(binary.LittleEndian.Uint32(raw[11:15]))
	pos := 15
	if vlen < 0 || len(raw) < pos+vlen+2 {
		return zapLeaseWireResp{}, false
	}
	val := raw[pos : pos+vlen]
	pos += vlen
	elen := int(binary.LittleEndian.Uint16(raw[pos : pos+2]))
	pos += 2
	if len(raw) < pos+elen {
		return zapLeaseWireResp{}, false
	}
	var errMsg string
	if elen > 0 {
		errMsg = string(raw[pos : pos+elen])
	}
	return zapLeaseWireResp{
		OK:      okVal,
		Exists:  exists,
		ErrCode: errCode,
		ModRev:  modRev,
		Value:   val,
		Err:     errMsg,
	}, true
}

func zapDecodeLeaseResp(raw []byte) (zapLeaseWireResp, bool) {
	resp, ok := zapDecodeLeaseRespZeroCopy(raw)
	if !ok {
		return zapLeaseWireResp{}, false
	}
	if len(resp.Value) > 0 {
		cp := make([]byte, len(resp.Value))
		copy(cp, resp.Value)
		resp.Value = cp
	} else {
		resp.Value = nil
	}
	return resp, true
}

func zapWriteLEFrame(w io.Writer, frame []byte) error {
	var stack [512]byte
	total := 4 + len(frame)
	if total <= len(stack) {
		binary.LittleEndian.PutUint32(stack[0:4], uint32(len(frame)))
		copy(stack[4:], frame)
		_, err := w.Write(stack[:total])
		return err
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(frame)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(frame)
	return err
}

func zapReadLEFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n == 0 || int(n) > zapMaxFrameSize {
		return nil, fmt.Errorf("invalid ZAP frame length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func zapEncodeNodeIDHandshake(nodeID string) []byte {
	n := len(nodeID)
	if n > zapMaxNodeIDLen {
		n = zapMaxNodeIDLen
	}
	buf := make([]byte, zapHeaderSize+64)
	copy(buf[0:4], "ZAP\x00")
	binary.LittleEndian.PutUint16(buf[4:6], zapWireVersion2)
	binary.LittleEndian.PutUint16(buf[6:8], 0)
	binary.LittleEndian.PutUint32(buf[8:12], zapHeaderSize)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(len(buf)))
	copy(buf[zapHeaderSize:zapHeaderSize+n], nodeID[:n])
	binary.LittleEndian.PutUint32(buf[zapHeaderSize+zapMaxNodeIDLen:zapHeaderSize+64], uint32(n))
	return buf
}

func zapDecodeNodeIDHandshake(raw []byte) (string, bool) {
	if len(raw) < zapHeaderSize+64 || raw[0] != 'Z' || raw[1] != 'A' || raw[2] != 'P' || raw[3] != 0 {
		return "", false
	}
	ver := binary.LittleEndian.Uint16(raw[4:6])
	if ver != 1 && ver != zapWireVersion2 {
		return "", false
	}
	rootOff := int(binary.LittleEndian.Uint32(raw[8:12]))
	totalSz := int(binary.LittleEndian.Uint32(raw[12:16]))
	if totalSz < zapHeaderSize || totalSz > len(raw) || rootOff+64 > totalSz {
		return "", false
	}
	idLen := int(binary.LittleEndian.Uint32(raw[rootOff+zapMaxNodeIDLen : rootOff+64]))
	if idLen == 0 || idLen > zapMaxNodeIDLen {
		return "", false
	}
	return string(raw[rootOff : rootOff+idLen]), true
}

func zapEncodeRaw(op uint16, payload []byte) []byte {
	total := zapHeaderSize + 8 + len(payload)
	buf := make([]byte, total)
	copy(buf[0:4], "ZAP\x00")
	binary.LittleEndian.PutUint16(buf[4:6], zapWireVersion2)
	binary.LittleEndian.PutUint16(buf[6:8], op<<8)
	binary.LittleEndian.PutUint32(buf[8:12], zapHeaderSize)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))
	if len(payload) > 0 {
		binary.LittleEndian.PutUint32(buf[zapHeaderSize:zapHeaderSize+4], 8)
		binary.LittleEndian.PutUint32(buf[zapHeaderSize+4:zapHeaderSize+8], uint32(len(payload)))
		copy(buf[zapHeaderSize+8:], payload)
	}
	return buf
}

func zapDecodeRawSlice(raw []byte) (uint16, []byte, bool) {
	if len(raw) < zapHeaderSize+8 || raw[0] != 'Z' || raw[1] != 'A' || raw[2] != 'P' || raw[3] != 0 {
		return 0, nil, false
	}
	ver := binary.LittleEndian.Uint16(raw[4:6])
	if ver != 1 && ver != zapWireVersion2 {
		return 0, nil, false
	}
	flags := binary.LittleEndian.Uint16(raw[6:8])
	rootOff := int(binary.LittleEndian.Uint32(raw[8:12]))
	totalSz := int(binary.LittleEndian.Uint32(raw[12:16]))
	if totalSz < zapHeaderSize+8 || totalSz > len(raw) || rootOff+8 > totalSz {
		return 0, nil, false
	}
	op := flags >> 8
	relOff := int(int32(binary.LittleEndian.Uint32(raw[rootOff : rootOff+4])))
	length := int(binary.LittleEndian.Uint32(raw[rootOff+4 : rootOff+8]))
	if length == 0 {
		return op, nil, true
	}
	start := rootOff + relOff
	end := start + length
	if start < zapHeaderSize || end > totalSz {
		return 0, nil, false
	}
	return op, raw[start:end], true
}

func zapDecodeRaw(raw []byte) (uint16, []byte, bool) {
	op, slice, ok := zapDecodeRawSlice(raw)
	if !ok || len(slice) == 0 {
		return op, nil, ok
	}
	out := make([]byte, len(slice))
	copy(out, slice)
	return op, out, true
}

func zapWrapCorrelated(corrID, flag uint32, zapMsg []byte) []byte {
	out := make([]byte, zapCorrelatedHdrSize+len(zapMsg))
	binary.LittleEndian.PutUint32(out[0:4], corrID)
	binary.LittleEndian.PutUint32(out[4:8], flag)
	copy(out[zapCorrelatedHdrSize:], zapMsg)
	return out
}

func zapUnwrapCorrelated(frame []byte) (uint32, uint32, []byte, bool) {
	if len(frame) < zapCorrelatedHdrSize+zapHeaderSize {
		return 0, 0, nil, false
	}
	flag := binary.LittleEndian.Uint32(frame[4:8])
	if flag != zapReqFlagReq && flag != zapReqFlagResp {
		return 0, 0, nil, false
	}
	if frame[8] != 'Z' || frame[9] != 'A' || frame[10] != 'P' || frame[11] != 0 {
		return 0, 0, nil, false
	}
	corrID := binary.LittleEndian.Uint32(frame[0:4])
	return corrID, flag, frame[zapCorrelatedHdrSize:], true
}
