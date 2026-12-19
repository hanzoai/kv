// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"hanzo.ai/ha/lease"
)

// ZooKeeper / Hanzo Quasar Keeper wire constants (matching hanzoai/ha/quasarkeeper/protocol.go).
const (
	qkOpCreate int32 = 1
	qkOpRemove int32 = 2
	qkOpGet    int32 = 4
	qkOpSet    int32 = 5
	qkOpClose  int32 = -11

	qkErrOK         int32 = 0
	qkErrNoNode     int32 = -101
	qkErrBadVersion int32 = -103
	qkErrNodeExists int32 = -110

	qkACLAll int32 = 0x1F

	qkMaxFrameSize   = 4 << 20 // 4 MiB safety cap for lease payloads
	qkStatWireBytes  = 68      // 4*int64 + 3*int32 + int64 + 2*int32 + int64
	qkDefaultTimeout = 5 * time.Second
)

// QuasarKeeperStore implements hanzo.ai/ha/lease.Store over the in-cluster
// Hanzo Quasar Keeper (:9181) wire protocol (backed by Quasar BFT BLS-12-381 +
// FIPS 204 ML-DSA-65 over Pure-PQ mTLS 1.3 ZAP :9234). It allows pod-network
// StatefulSet/kv supervisors to perform atomic CAS leader election with zero
// Valkey/Redis Sentinel and zero host-network :2379 access.
type QuasarKeeperStore struct {
	endpoints      []string
	sessionTimeout time.Duration
	dialTimeout    time.Duration

	mu        sync.Mutex
	conn      net.Conn
	nextXID   int32
	epIdx     int
	closed    bool
}

var _ lease.Store = (*QuasarKeeperStore)(nil)

// NewQuasarKeeperStore constructs a fail-closed Quasar Keeper lease store
// rotating across endpoints on disconnect or error.
func NewQuasarKeeperStore(endpoints []string, sessionTimeout time.Duration) *QuasarKeeperStore {
	clean := make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		if trimmed := strings.TrimSpace(ep); trimmed != "" {
			clean = append(clean, trimmed)
		}
	}
	if sessionTimeout <= 0 {
		sessionTimeout = defaultHALeaseTTL
	}
	return &QuasarKeeperStore{
		endpoints:      clean,
		sessionTimeout: sessionTimeout,
		dialTimeout:    qkDefaultTimeout,
	}
}

// Close closes any active Quasar Keeper session cleanly.
func (s *QuasarKeeperStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return s.closeLocked()
}

func (s *QuasarKeeperStore) closeLocked() error {
	if s.conn == nil {
		return nil
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	// Best-effort OpClose frame so the server releases the session immediately.
	var frame [12]byte
	binary.BigEndian.PutUint32(frame[0:4], 8)
	binary.BigEndian.PutUint32(frame[4:8], uint32(0x7FFFFFFF))
	opClose := qkOpClose
	binary.BigEndian.PutUint32(frame[8:12], uint32(opClose))
	_, _ = s.conn.Write(frame[:])
	err := s.conn.Close()
	s.conn = nil
	return err
}

func (s *QuasarKeeperStore) ensureConnLocked(ctx context.Context) error {
	if s.closed {
		return errors.New("quasarkeeper: store closed")
	}
	if s.conn != nil {
		return nil
	}
	if len(s.endpoints) == 0 {
		return fmt.Errorf("%w: no quasarkeeper endpoints configured", lease.ErrInvalidConfig)
	}

	var lastErr error
	for attempt := 0; attempt < len(s.endpoints); attempt++ {
		ep := s.endpoints[(s.epIdx+attempt)%len(s.endpoints)]
		dialer := net.Dialer{Timeout: s.dialTimeout}
		conn, err := dialer.DialContext(ctx, "tcp", ep)
		if err != nil {
			lastErr = fmt.Errorf("dial %s: %w", ep, err)
			continue
		}
		if err := s.handshake(ctx, conn); err != nil {
			_ = conn.Close()
			lastErr = fmt.Errorf("handshake %s: %w", ep, err)
			continue
		}
		s.conn = conn
		s.nextXID = 1
		s.epIdx = (s.epIdx + attempt) % len(s.endpoints)
		return nil
	}
	return fmt.Errorf("%w: %v", lease.ErrQuorumLost, lastErr)
}

func (s *QuasarKeeperStore) handshake(ctx context.Context, conn net.Conn) error {
	deadline := time.Now().Add(s.dialTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	// Standard 44-byte ZooKeeper / ClickHouse Keeper ConnectRequest:
	//   len(44) | protoVer(0) | lastZxid(0) | timeoutMs | sessionID(0) | passwdLen(16) | passwd[16]
	var buf bytes.Buffer
	writeInt32(&buf, 44)
	writeInt32(&buf, 0)
	writeInt64(&buf, 0)
	timeoutMs := int32(s.sessionTimeout.Milliseconds())
	if timeoutMs < 3000 {
		timeoutMs = 3000
	}
	writeInt32(&buf, timeoutMs)
	writeInt64(&buf, 0)
	writeInt32(&buf, 16)
	buf.Write(make([]byte, 16))
	if _, err := conn.Write(buf.Bytes()); err != nil {
		return err
	}
	resp, err := readFrame(conn)
	if err != nil {
		return err
	}
	if len(resp) < 36 {
		return fmt.Errorf("short connect response (%d bytes)", len(resp))
	}
	return nil
}

func (s *QuasarKeeperStore) roundTrip(ctx context.Context, op int32, payload []byte) (int32, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var lastErr error
	for retry := 0; retry < 2; retry++ {
		if err := s.ensureConnLocked(ctx); err != nil {
			return 0, nil, err
		}
		xid := s.nextXID
		s.nextXID++

		deadline := time.Now().Add(s.dialTimeout)
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
		if err := s.conn.SetDeadline(deadline); err != nil {
			_ = s.closeLocked()
			s.epIdx = (s.epIdx + 1) % len(s.endpoints)
			lastErr = err
			continue
		}

		var frame bytes.Buffer
		writeInt32(&frame, int32(8+len(payload)))
		writeInt32(&frame, xid)
		writeInt32(&frame, op)
		frame.Write(payload)
		if _, err := s.conn.Write(frame.Bytes()); err != nil {
			_ = s.closeLocked()
			s.epIdx = (s.epIdx + 1) % len(s.endpoints)
			lastErr = err
			continue
		}

		// Read replies, skipping any unsolicited watch notification (xid == -1).
		for {
			resp, err := readFrame(s.conn)
			if err != nil {
				_ = s.closeLocked()
				s.epIdx = (s.epIdx + 1) % len(s.endpoints)
				lastErr = err
				break
			}
			if len(resp) < 16 {
				_ = s.closeLocked()
				return 0, nil, fmt.Errorf("quasarkeeper: short reply frame (%d bytes)", len(resp))
			}
			rxid := int32(binary.BigEndian.Uint32(resp[0:4]))
			if rxid == -1 {
				continue
			}
			if rxid != xid {
				_ = s.closeLocked()
				return 0, nil, fmt.Errorf("quasarkeeper: mismatched xid got %d want %d", rxid, xid)
			}
			errCode := int32(binary.BigEndian.Uint32(resp[12:16]))
			return errCode, resp[16:], nil
		}
	}
	return 0, nil, fmt.Errorf("%w: %v", lease.ErrQuorumLost, lastErr)
}

func normalizeKey(key string) string {
	k := strings.TrimSpace(key)
	if !strings.HasPrefix(k, "/") {
		k = "/" + k
	}
	for strings.Contains(k, "//") {
		k = strings.ReplaceAll(k, "//", "/")
	}
	if len(k) > 1 {
		k = strings.TrimRight(k, "/")
	}
	return k
}

// Get retrieves the current writer lease record from Quasar Keeper.
func (s *QuasarKeeperStore) Get(ctx context.Context, key string) (lease.Record, error) {
	path := normalizeKey(key)
	var req bytes.Buffer
	writeString(&req, path)
	req.WriteByte(0) // watch = false

	errCode, body, err := s.roundTrip(ctx, qkOpGet, req.Bytes())
	if err != nil {
		return lease.Record{}, err
	}
	if errCode == qkErrNoNode {
		return lease.Record{Exists: false}, nil
	}
	if errCode != qkErrOK {
		return lease.Record{}, fmt.Errorf("quasarkeeper get %s: error code %d", path, errCode)
	}
	data, rest, err := readBytes(body)
	if err != nil {
		return lease.Record{}, fmt.Errorf("quasarkeeper get %s decode data: %w", path, err)
	}
	ver, err := readStatVersion(rest)
	if err != nil {
		return lease.Record{}, fmt.Errorf("quasarkeeper get %s decode stat: %w", path, err)
	}
	var wl lease.WriterLease
	if len(data) > 0 {
		if err := json.Unmarshal(data, &wl); err != nil {
			return lease.Record{}, fmt.Errorf("quasarkeeper get %s unmarshal lease: %w", path, err)
		}
	}
	return lease.Record{
		Lease:  wl,
		ModRev: int64(ver),
		Exists: true,
	}, nil
}

func (s *QuasarKeeperStore) ensureParents(ctx context.Context, path string) error {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) <= 1 {
		return nil
	}
	cur := ""
	for _, part := range parts[:len(parts)-1] {
		cur += "/" + part
		errCode, _, err := s.createNode(ctx, cur, nil)
		if err != nil {
			return err
		}
		if errCode != qkErrOK && errCode != qkErrNodeExists {
			return fmt.Errorf("quasarkeeper mkdir %s: error code %d", cur, errCode)
		}
	}
	return nil
}

func (s *QuasarKeeperStore) createNode(ctx context.Context, path string, data []byte) (int32, []byte, error) {
	var req bytes.Buffer
	writeString(&req, path)
	writeBytes(&req, data)
	// ACL vector: 1 entry (world:anyone, ACLAll)
	writeInt32(&req, 1)
	writeInt32(&req, qkACLAll)
	writeString(&req, "world")
	writeString(&req, "anyone")
	// flags = 0 (persistent; lease TTL + monotonic epoch enforced by hanzo.ai/ha/lease.Elector)
	writeInt32(&req, 0)
	return s.roundTrip(ctx, qkOpCreate, req.Bytes())
}

// Create atomically creates key if it does not already exist.
func (s *QuasarKeeperStore) Create(ctx context.Context, key string, next lease.WriterLease) (bool, lease.Record, error) {
	if next.Epoch == 0 || strings.TrimSpace(next.Node) == "" {
		return false, lease.Record{}, fmt.Errorf("%w: positive epoch and node required", lease.ErrInvalidConfig)
	}
	path := normalizeKey(key)
	if err := s.ensureParents(ctx, path); err != nil {
		return false, lease.Record{}, err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return false, lease.Record{}, err
	}
	errCode, _, err := s.createNode(ctx, path, raw)
	if err != nil {
		return false, lease.Record{}, err
	}
	if errCode == qkErrOK {
		return true, lease.Record{
			Lease:  next,
			ModRev: 0,
			Exists: true,
		}, nil
	}
	if errCode == qkErrNodeExists {
		cur, getErr := s.Get(ctx, path)
		if getErr != nil {
			return false, lease.Record{}, getErr
		}
		return false, cur, nil
	}
	return false, lease.Record{}, fmt.Errorf("quasarkeeper create %s: error code %d", path, errCode)
}

// CompareAndSwap atomically updates key only if its ZooKeeper Stat.Version matches expectedModRev.
func (s *QuasarKeeperStore) CompareAndSwap(ctx context.Context, key string, expectedModRev int64, next lease.WriterLease) (bool, lease.Record, error) {
	if next.Epoch == 0 || strings.TrimSpace(next.Node) == "" {
		return false, lease.Record{}, fmt.Errorf("%w: positive epoch and node required", lease.ErrInvalidConfig)
	}
	path := normalizeKey(key)
	raw, err := json.Marshal(next)
	if err != nil {
		return false, lease.Record{}, err
	}
	var req bytes.Buffer
	writeString(&req, path)
	writeBytes(&req, raw)
	writeInt32(&req, int32(expectedModRev))

	errCode, body, err := s.roundTrip(ctx, qkOpSet, req.Bytes())
	if err != nil {
		return false, lease.Record{}, err
	}
	if errCode == qkErrOK {
		ver, err := readStatVersion(body)
		if err != nil {
			return false, lease.Record{}, fmt.Errorf("quasarkeeper set %s decode stat: %w", path, err)
		}
		return true, lease.Record{
			Lease:  next,
			ModRev: int64(ver),
			Exists: true,
		}, nil
	}
	if errCode == qkErrBadVersion || errCode == qkErrNoNode {
		cur, getErr := s.Get(ctx, path)
		if getErr != nil {
			return false, lease.Record{}, getErr
		}
		return false, cur, nil
	}
	return false, lease.Record{}, fmt.Errorf("quasarkeeper set %s: error code %d", path, errCode)
}

// Delete removes key (version -1 ignores version). Used by tests and cleanup tooling.
func (s *QuasarKeeperStore) Delete(ctx context.Context, key string, version int32) error {
	path := normalizeKey(key)
	var req bytes.Buffer
	writeString(&req, path)
	writeInt32(&req, version)
	errCode, _, err := s.roundTrip(ctx, qkOpRemove, req.Bytes())
	if err != nil {
		return err
	}
	if errCode != qkErrOK && errCode != qkErrNoNode {
		return fmt.Errorf("quasarkeeper delete %s: error code %d", path, errCode)
	}
	return nil
}

func readFrame(r io.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := int32(binary.BigEndian.Uint32(lenBuf[:]))
	if n < 0 || n > qkMaxFrameSize {
		return nil, fmt.Errorf("quasarkeeper: invalid frame length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeInt32(b *bytes.Buffer, v int32) {
	var tmp [4]byte
	binary.BigEndian.PutUint32(tmp[:], uint32(v))
	b.Write(tmp[:])
}

func writeInt64(b *bytes.Buffer, v int64) {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], uint64(v))
	b.Write(tmp[:])
}

func writeBytes(b *bytes.Buffer, v []byte) {
	if v == nil {
		writeInt32(b, -1)
		return
	}
	writeInt32(b, int32(len(v)))
	b.Write(v)
}

func writeString(b *bytes.Buffer, s string) {
	writeInt32(b, int32(len(s)))
	b.WriteString(s)
}

func readBytes(buf []byte) ([]byte, []byte, error) {
	if len(buf) < 4 {
		return nil, nil, io.ErrUnexpectedEOF
	}
	n := int32(binary.BigEndian.Uint32(buf[0:4]))
	buf = buf[4:]
	if n == -1 {
		return nil, buf, nil
	}
	if n < 0 || int(n) > len(buf) {
		return nil, nil, fmt.Errorf("invalid byte slice length %d (rem=%d)", n, len(buf))
	}
	out := make([]byte, n)
	copy(out, buf[:n])
	return out, buf[n:], nil
}

func readStatVersion(buf []byte) (int32, error) {
	if len(buf) < qkStatWireBytes {
		return 0, fmt.Errorf("short stat (%d < %d)", len(buf), qkStatWireBytes)
	}
	// Stat layout: czxid(8) + mzxid(8) + ctime(8) + mtime(8) + version(4) ...
	return int32(binary.BigEndian.Uint32(buf[32:36])), nil
}
