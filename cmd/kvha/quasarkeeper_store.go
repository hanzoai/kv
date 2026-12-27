// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bufio"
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
	qkMaxRetainedBuf = 64 * 1024
	qkStatWireBytes  = 68 // 4*int64 + 3*int32 + int64 + 2*int32 + int64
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

	mu      sync.Mutex
	conn    net.Conn
	br      *bufio.Reader
	txBuf   []byte
	rxBuf   []byte
	nextXID int32
	epIdx   int
	closed  bool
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
		txBuf:          make([]byte, 0, 512),
		rxBuf:          make([]byte, 0, 512),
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
		dialer := net.Dialer{Timeout: s.dialTimeout, KeepAlive: 30 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", ep)
		if err != nil {
			lastErr = fmt.Errorf("dial %s: %w", ep, err)
			continue
		}
		if s.br == nil {
			s.br = bufio.NewReaderSize(conn, 4096)
		} else {
			s.br.Reset(conn)
		}
		if err := s.handshake(ctx, conn, s.br); err != nil {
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

func (s *QuasarKeeperStore) handshake(ctx context.Context, conn net.Conn, r io.Reader) error {
	deadline := time.Now().Add(s.dialTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	// Standard 44-byte ZooKeeper / ClickHouse Keeper ConnectRequest:
	//   len(44) | protoVer(0) | lastZxid(0) | timeoutMs | sessionID(0) | passwdLen(16) | passwd[16]
	var hs [48]byte
	binary.BigEndian.PutUint32(hs[0:4], 44)
	timeoutMs := int32(s.sessionTimeout.Milliseconds())
	if timeoutMs < 3000 {
		timeoutMs = 3000
	}
	binary.BigEndian.PutUint32(hs[16:20], uint32(timeoutMs))
	binary.BigEndian.PutUint32(hs[28:32], 16)
	if _, err := conn.Write(hs[:]); err != nil {
		return err
	}
	resp, err := s.readFrameLocked(r)
	if err != nil {
		return err
	}
	if len(resp) < 36 {
		return fmt.Errorf("short connect response (%d bytes)", len(resp))
	}
	return nil
}

func (s *QuasarKeeperStore) readFrameLocked(r io.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := int32(binary.BigEndian.Uint32(lenBuf[:]))
	if n < 0 || n > qkMaxFrameSize {
		return nil, fmt.Errorf("quasarkeeper: invalid frame length %d", n)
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

// roundTripLocked encodes the frame into s.txBuf, sends it in a single Write,
// reads the reply into s.rxBuf, and invokes decode(errCode, body) while s.mu
// is still held so body slices need zero copying.
func (s *QuasarKeeperStore) roundTrip(
	ctx context.Context,
	op int32,
	buildPayload func(dst []byte) []byte,
	decode func(errCode int32, body []byte) error,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var lastErr error
	for retry := 0; retry < 2; retry++ {
		if err := s.ensureConnLocked(ctx); err != nil {
			return err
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

		// Reserve 12-byte header: [len:4][xid:4][op:4], append payload directly into s.txBuf.
		buf := s.txBuf[:0]
		buf = append(buf, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
		buf = buildPayload(buf)
		binary.BigEndian.PutUint32(buf[0:4], uint32(len(buf)-4))
		binary.BigEndian.PutUint32(buf[4:8], uint32(xid))
		binary.BigEndian.PutUint32(buf[8:12], uint32(op))
		s.txBuf = buf

		if _, err := s.conn.Write(buf); err != nil {
			_ = s.closeLocked()
			s.epIdx = (s.epIdx + 1) % len(s.endpoints)
			lastErr = err
			continue
		}

		// Read replies, skipping any unsolicited watch notification (xid == -1).
		for {
			resp, err := s.readFrameLocked(s.br)
			if err != nil {
				_ = s.closeLocked()
				s.epIdx = (s.epIdx + 1) % len(s.endpoints)
				lastErr = err
				break
			}
			if len(resp) < 16 {
				_ = s.closeLocked()
				return fmt.Errorf("quasarkeeper: short reply frame (%d bytes)", len(resp))
			}
			rxid := int32(binary.BigEndian.Uint32(resp[0:4]))
			if rxid == -1 {
				continue
			}
			if rxid != xid {
				_ = s.closeLocked()
				return fmt.Errorf("quasarkeeper: mismatched xid got %d want %d", rxid, xid)
			}
			errCode := int32(binary.BigEndian.Uint32(resp[12:16]))
			derr := decode(errCode, resp[16:])
			if cap(s.rxBuf) > qkMaxRetainedBuf {
				s.rxBuf = make([]byte, 0, 512)
			}
			if cap(s.txBuf) > qkMaxRetainedBuf {
				s.txBuf = make([]byte, 0, 512)
			}
			return derr
		}
	}
	return fmt.Errorf("%w: %v", lease.ErrQuorumLost, lastErr)
}

func normalizeKey(key string) string {
	// Fast path for already-canonical paths like "/hanzo/ha/kv/master".
	if len(key) > 0 && key[0] == '/' &&
		(len(key) == 1 || key[len(key)-1] != '/') &&
		key[len(key)-1] > ' ' && !strings.Contains(key, "//") {
		return key
	}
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
	var rec lease.Record
	err := s.roundTrip(ctx, qkOpGet, func(dst []byte) []byte {
		dst = appendZKString(dst, path)
		return append(dst, 0) // watch = false
	}, func(errCode int32, body []byte) error {
		if errCode == qkErrNoNode {
			rec = lease.Record{Exists: false}
			return nil
		}
		if errCode != qkErrOK {
			return fmt.Errorf("quasarkeeper get %s: error code %d", path, errCode)
		}
		data, rest, err := readBytesZeroCopy(body)
		if err != nil {
			return fmt.Errorf("quasarkeeper get %s decode data: %w", path, err)
		}
		ver, err := readStatVersion(rest)
		if err != nil {
			return fmt.Errorf("quasarkeeper get %s decode stat: %w", path, err)
		}
		var wl lease.WriterLease
		if len(data) > 0 {
			if err := json.Unmarshal(data, &wl); err != nil {
				return fmt.Errorf("quasarkeeper get %s unmarshal lease: %w", path, err)
			}
		}
		rec = lease.Record{
			Lease:  wl,
			ModRev: int64(ver),
			Exists: true,
		}
		return nil
	})
	if err != nil {
		return lease.Record{}, err
	}
	return rec, nil
}

func (s *QuasarKeeperStore) ensureParents(ctx context.Context, path string) error {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) <= 1 {
		return nil
	}
	cur := ""
	for _, part := range parts[:len(parts)-1] {
		cur += "/" + part
		errCode, err := s.createNode(ctx, cur, nil)
		if err != nil {
			return err
		}
		if errCode != qkErrOK && errCode != qkErrNodeExists {
			return fmt.Errorf("quasarkeeper mkdir %s: error code %d", cur, errCode)
		}
	}
	return nil
}

func (s *QuasarKeeperStore) createNode(ctx context.Context, path string, data []byte) (int32, error) {
	var outCode int32
	err := s.roundTrip(ctx, qkOpCreate, func(dst []byte) []byte {
		dst = appendZKString(dst, path)
		dst = appendZKBytes(dst, data)
		// ACL vector: 1 entry (world:anyone, ACLAll)
		dst = appendZKInt32(dst, 1)
		dst = appendZKInt32(dst, qkACLAll)
		dst = appendZKString(dst, "world")
		dst = appendZKString(dst, "anyone")
		// flags = 0 (persistent; lease TTL + monotonic epoch enforced by hanzo.ai/ha/lease.Elector)
		dst = appendZKInt32(dst, 0)
		return dst
	}, func(errCode int32, _ []byte) error {
		outCode = errCode
		return nil
	})
	return outCode, err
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
	errCode, err := s.createNode(ctx, path, raw)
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
	var (
		errCode int32
		ver     int32
	)
	err = s.roundTrip(ctx, qkOpSet, func(dst []byte) []byte {
		dst = appendZKString(dst, path)
		dst = appendZKBytes(dst, raw)
		return appendZKInt32(dst, int32(expectedModRev))
	}, func(code int32, body []byte) error {
		errCode = code
		if code == qkErrOK {
			var verr error
			ver, verr = readStatVersion(body)
			if verr != nil {
				return fmt.Errorf("quasarkeeper set %s decode stat: %w", path, verr)
			}
		}
		return nil
	})
	if err != nil {
		return false, lease.Record{}, err
	}
	if errCode == qkErrOK {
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
	var errCode int32
	err := s.roundTrip(ctx, qkOpRemove, func(dst []byte) []byte {
		dst = appendZKString(dst, path)
		return appendZKInt32(dst, version)
	}, func(code int32, _ []byte) error {
		errCode = code
		return nil
	})
	if err != nil {
		return err
	}
	if errCode != qkErrOK && errCode != qkErrNoNode {
		return fmt.Errorf("quasarkeeper delete %s: error code %d", path, errCode)
	}
	return nil
}

func appendZKInt32(dst []byte, v int32) []byte {
	return binary.BigEndian.AppendUint32(dst, uint32(v))
}

func appendZKString(dst []byte, s string) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

func appendZKBytes(dst []byte, v []byte) []byte {
	if v == nil {
		return binary.BigEndian.AppendUint32(dst, ^uint32(0)) // -1
	}
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(v)))
	return append(dst, v...)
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

func readBytesZeroCopy(buf []byte) ([]byte, []byte, error) {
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
	return buf[:n], buf[n:], nil
}

func readBytes(buf []byte) ([]byte, []byte, error) {
	slice, rest, err := readBytesZeroCopy(buf)
	if err != nil || slice == nil {
		return slice, rest, err
	}
	out := make([]byte, len(slice))
	copy(out, slice)
	return out, rest, nil
}

func readStatVersion(buf []byte) (int32, error) {
	if len(buf) < qkStatWireBytes {
		return 0, fmt.Errorf("short stat (%d < %d)", len(buf), qkStatWireBytes)
	}
	// Stat layout: czxid(8) + mzxid(8) + ctime(8) + mtime(8) + version(4) ...
	return int32(binary.BigEndian.Uint32(buf[32:36])), nil
}
