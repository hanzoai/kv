// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultRESPTimeout = 3 * time.Second

// RoleInfo describes the replication role returned by `kvd`'s RESP ROLE command.
type RoleInfo struct {
	Role              string
	ConnectedReplicas int
	MasterHost        string
	MasterPort        int
	ReplState         string
	ReplOffset        int64
}

// KVAdminClient abstracts administrative RESP commands against local `kvd`.
type KVAdminClient interface {
	Ping(ctx context.Context) error
	Role(ctx context.Context) (RoleInfo, error)
	ReplicaOf(ctx context.Context, host string, port int) error
	ConfigSet(ctx context.Context, param, value string) error
}

// RESPClient is a lightweight pure-Go RESP2 client for local `kvd` supervision
// (PING, ROLE, REPLICAOF, CONFIG SET, and 1-arg / 2-arg AUTH) with persistent
// connection reuse, transparent single reconnect, and zero external Redis client
// dependencies.
type RESPClient struct {
	Addr      string
	Username  string
	Password  string
	Timeout   time.Duration
	TLSConfig *tls.Config

	mu       sync.Mutex
	conn     net.Conn
	connNet  string
	connAddr string
	connTLS  bool
	br       *bufio.Reader
	bw       *bufio.Writer
}

// NewRESPClient constructs a lightweight RESP2 client for local `kvd`.
func NewRESPClient(addr, username, password string) *RESPClient {
	return &RESPClient{
		Addr:     strings.TrimSpace(addr),
		Username: username,
		Password: password,
		Timeout:  defaultRESPTimeout,
	}
}

// Close closes any active persistent connection held by the client.
func (c *RESPClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeConnLocked()
}

func (c *RESPClient) closeConnLocked() error {
	if c.conn == nil {
		return nil
	}
	err := c.conn.Close()
	c.conn = nil
	c.connNet = ""
	c.connAddr = ""
	c.connTLS = false
	return err
}

// Ping verifies local `kvd` responds with PONG.
func (c *RESPClient) Ping(ctx context.Context) error {
	val, err := c.Do(ctx, "PING")
	if err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(val.str), "PONG") {
		return fmt.Errorf("kvha/resp: unexpected PING reply %q", val.str)
	}
	return nil
}

// Role queries `ROLE` on local `kvd` and parses master/replica state.
func (c *RESPClient) Role(ctx context.Context) (RoleInfo, error) {
	val, err := c.Do(ctx, "ROLE")
	if err != nil {
		return RoleInfo{}, err
	}
	if val.kind != '*' || len(val.arr) == 0 {
		return RoleInfo{}, fmt.Errorf("kvha/resp: unexpected ROLE reply kind %q", val.kind)
	}
	role := strings.ToLower(strings.TrimSpace(val.arr[0].str))
	info := RoleInfo{Role: role}
	switch role {
	case "master":
		if len(val.arr) >= 2 {
			info.ReplOffset = val.arr[1].num
		}
		if len(val.arr) >= 3 && val.arr[2].kind == '*' {
			info.ConnectedReplicas = len(val.arr[2].arr)
		}
	case "slave", "replica":
		info.Role = "slave"
		if len(val.arr) >= 2 {
			info.MasterHost = val.arr[1].str
		}
		if len(val.arr) >= 3 {
			if val.arr[2].kind == ':' {
				info.MasterPort = int(val.arr[2].num)
			} else if p, perr := strconv.Atoi(strings.TrimSpace(val.arr[2].str)); perr == nil {
				info.MasterPort = p
			}
		}
		if len(val.arr) >= 4 {
			info.ReplState = val.arr[3].str
		}
		if len(val.arr) >= 5 {
			info.ReplOffset = val.arr[4].num
		}
	}
	return info, nil
}

// ReplicaOf promotes local `kvd` (`REPLICAOF NO ONE`) when host is empty or "NO",
// or directs it to replicate from host:port.
func (c *RESPClient) ReplicaOf(ctx context.Context, host string, port int) error {
	host = strings.TrimSpace(host)
	var err error
	if host == "" || strings.EqualFold(host, "NO") || port <= 0 {
		_, err = c.Do(ctx, "REPLICAOF", "NO", "ONE")
	} else {
		_, err = c.Do(ctx, "REPLICAOF", host, strconv.Itoa(port))
	}
	return err
}

// ConfigSet executes `CONFIG SET <param> <value>` on local `kvd`.
func (c *RESPClient) ConfigSet(ctx context.Context, param, value string) error {
	_, err := c.Do(ctx, "CONFIG", "SET", param, value)
	return err
}

func (c *RESPClient) dialLocked(ctx context.Context, network, address string, useTLS bool, timeout time.Duration, deadline time.Time) error {
	dialer := net.Dialer{Timeout: timeout, Deadline: deadline, KeepAlive: 30 * time.Second}
	var (
		conn net.Conn
		err  error
	)
	if useTLS || c.TLSConfig != nil {
		if c.TLSConfig == nil {
			return errors.New("kvha/resp: TLSConfig is required for tls:// KV address")
		}
		tlsDialer := tls.Dialer{NetDialer: &dialer, Config: c.TLSConfig}
		conn, err = tlsDialer.DialContext(ctx, network, address)
	} else {
		conn, err = dialer.DialContext(ctx, network, address)
	}
	if err != nil {
		return fmt.Errorf("kvha/resp: dial %s: %w", address, err)
	}
	_ = conn.SetDeadline(deadline)

	if c.br == nil {
		c.br = bufio.NewReaderSize(conn, 4096)
	} else {
		c.br.Reset(conn)
	}
	if c.bw == nil {
		c.bw = bufio.NewWriterSize(conn, 4096)
	} else {
		c.bw.Reset(conn)
	}

	if c.Password != "" {
		var authErr error
		if c.Username != "" {
			authErr = writeRESPCommand(c.bw, "AUTH", c.Username, c.Password)
		} else {
			authErr = writeRESPCommand(c.bw, "AUTH", c.Password)
		}
		if authErr != nil {
			_ = conn.Close()
			return fmt.Errorf("kvha/resp: write AUTH: %w", authErr)
		}
		if err := c.bw.Flush(); err != nil {
			_ = conn.Close()
			return fmt.Errorf("kvha/resp: flush AUTH: %w", err)
		}
		authReply, err := readRESPValue(c.br)
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("kvha/resp: AUTH failed: %w", err)
		}
		if authReply.kind == '-' {
			_ = conn.Close()
			return fmt.Errorf("kvha/resp: AUTH rejected: %s", authReply.str)
		}
	}

	_ = conn.SetDeadline(time.Time{})
	c.conn = conn
	c.connNet = network
	c.connAddr = address
	c.connTLS = useTLS || c.TLSConfig != nil
	return nil
}

// Do executes a single RESP2 command against `kvd` over a persistent connection
// (authenticating on connect if configured and transparently reconnecting once
// if a pooled connection was closed by the peer).
func (c *RESPClient) Do(ctx context.Context, args ...string) (respValue, error) {
	if len(args) == 0 {
		return respValue{}, errors.New("kvha/resp: empty command")
	}
	network, address, useTLS := parseDialTarget(c.Addr)
	if address == "" {
		return respValue{}, errors.New("kvha/resp: empty KV address")
	}
	wantTLS := useTLS || c.TLSConfig != nil
	if wantTLS && c.TLSConfig == nil {
		return respValue{}, errors.New("kvha/resp: TLSConfig is required for tls:// KV address")
	}

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultRESPTimeout
	}
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		reused := false
		if c.conn == nil || c.connNet != network || c.connAddr != address || c.connTLS != wantTLS {
			_ = c.closeConnLocked()
			if err := c.dialLocked(ctx, network, address, useTLS, timeout, deadline); err != nil {
				return respValue{}, err
			}
		} else {
			reused = true
		}

		_ = c.conn.SetDeadline(deadline)
		if err := writeRESPCommand(c.bw, args...); err != nil {
			_ = c.closeConnLocked()
			if reused && ctx.Err() == nil {
				continue
			}
			return respValue{}, fmt.Errorf("kvha/resp: write %s: %w", args[0], err)
		}
		if err := c.bw.Flush(); err != nil {
			_ = c.closeConnLocked()
			if reused && ctx.Err() == nil {
				continue
			}
			return respValue{}, fmt.Errorf("kvha/resp: flush %s: %w", args[0], err)
		}

		reply, err := readRESPValue(c.br)
		if err != nil {
			_ = c.closeConnLocked()
			if reused && ctx.Err() == nil {
				continue
			}
			return respValue{}, fmt.Errorf("kvha/resp: read %s reply: %w", args[0], err)
		}
		_ = c.conn.SetDeadline(time.Time{})

		if reply.kind == '-' {
			return respValue{}, fmt.Errorf("kvha/resp: %s error: %s", args[0], reply.str)
		}
		return reply, nil
	}
	return respValue{}, fmt.Errorf("kvha/resp: %s failed after reconnect", args[0])
}

type respValue struct {
	kind   byte
	str    string
	num    int64
	arr    []respValue
	isNull bool
}

func writeRESPHeader(w *bufio.Writer, prefix byte, n int) error {
	if err := w.WriteByte(prefix); err != nil {
		return err
	}
	if n == 0 {
		if err := w.WriteByte('0'); err != nil {
			return err
		}
	} else {
		var digits [20]byte
		i := len(digits)
		for x := n; x > 0; x /= 10 {
			i--
			digits[i] = byte('0' + x%10)
		}
		for ; i < len(digits); i++ {
			if err := w.WriteByte(digits[i]); err != nil {
				return err
			}
		}
	}
	if err := w.WriteByte('\r'); err != nil {
		return err
	}
	return w.WriteByte('\n')
}

func writeRESPCommand(w *bufio.Writer, args ...string) error {
	if err := writeRESPHeader(w, '*', len(args)); err != nil {
		return err
	}
	for _, arg := range args {
		if err := writeRESPHeader(w, '$', len(arg)); err != nil {
			return err
		}
		if _, err := w.WriteString(arg); err != nil {
			return err
		}
		if err := w.WriteByte('\r'); err != nil {
			return err
		}
		if err := w.WriteByte('\n'); err != nil {
			return err
		}
	}
	return nil
}

func readRESPValue(r *bufio.Reader) (respValue, error) {
	prefix, err := r.ReadByte()
	if err != nil {
		return respValue{}, err
	}
	switch prefix {
	case '+', '-':
		line, err := readRESPLineBytes(r)
		if err != nil {
			return respValue{}, err
		}
		if prefix == '+' {
			if len(line) == 2 && line[0] == 'O' && line[1] == 'K' {
				return respValue{kind: '+', str: "OK"}, nil
			}
			if len(line) == 4 && line[0] == 'P' && line[1] == 'O' && line[2] == 'N' && line[3] == 'G' {
				return respValue{kind: '+', str: "PONG"}, nil
			}
		}
		return respValue{kind: prefix, str: string(line)}, nil
	case ':':
		line, err := readRESPLineBytes(r)
		if err != nil {
			return respValue{}, err
		}
		n, err := parseRESPInt(line)
		if err != nil {
			return respValue{}, fmt.Errorf("invalid RESP integer %q: %w", string(line), err)
		}
		return respValue{kind: ':', num: n}, nil
	case '$':
		line, err := readRESPLineBytes(r)
		if err != nil {
			return respValue{}, err
		}
		n64, err := parseRESPInt(line)
		if err != nil {
			return respValue{}, fmt.Errorf("invalid RESP bulk length %q: %w", string(line), err)
		}
		n := int(n64)
		if n < 0 {
			return respValue{kind: '$', isNull: true}, nil
		}
		if n == 0 {
			if _, err := r.Discard(2); err != nil {
				return respValue{}, err
			}
			return respValue{kind: '$', str: ""}, nil
		}
		if n+2 <= r.Size() {
			peeked, err := r.Peek(n + 2)
			if err != nil {
				return respValue{}, err
			}
			s := string(peeked[:n])
			_, _ = r.Discard(n + 2)
			return respValue{kind: '$', str: s}, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return respValue{}, err
		}
		return respValue{kind: '$', str: string(buf[:n])}, nil
	case '*':
		line, err := readRESPLineBytes(r)
		if err != nil {
			return respValue{}, err
		}
		n64, err := parseRESPInt(line)
		if err != nil {
			return respValue{}, fmt.Errorf("invalid RESP array length %q: %w", string(line), err)
		}
		n := int(n64)
		if n < 0 {
			return respValue{kind: '*', isNull: true}, nil
		}
		if n == 0 {
			return respValue{kind: '*'}, nil
		}
		arr := make([]respValue, n)
		for i := 0; i < n; i++ {
			elem, err := readRESPValue(r)
			if err != nil {
				return respValue{}, err
			}
			arr[i] = elem
		}
		return respValue{kind: '*', arr: arr}, nil
	default:
		return respValue{}, fmt.Errorf("unsupported RESP type prefix %q", prefix)
	}
}

func readRESPLineBytes(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadSlice('\n')
	if err == nil {
		n := len(line)
		if n > 0 && line[n-1] == '\n' {
			n--
		}
		if n > 0 && line[n-1] == '\r' {
			n--
		}
		return line[:n], nil
	}
	if !errors.Is(err, bufio.ErrBufferFull) {
		return nil, err
	}
	// Rare fallback for lines exceeding bufio.Reader buffer size.
	var full []byte
	full = append(full, line...)
	for errors.Is(err, bufio.ErrBufferFull) {
		line, err = r.ReadSlice('\n')
		full = append(full, line...)
	}
	if err != nil {
		return nil, err
	}
	n := len(full)
	if n > 0 && full[n-1] == '\n' {
		n--
	}
	if n > 0 && full[n-1] == '\r' {
		n--
	}
	return full[:n], nil
}

func parseRESPInt(b []byte) (int64, error) {
	if len(b) == 0 {
		return 0, strconv.ErrSyntax
	}
	neg := false
	i := 0
	if b[0] == '-' {
		neg = true
		i = 1
		if len(b) == 1 {
			return 0, strconv.ErrSyntax
		}
	}
	var val int64
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, strconv.ErrSyntax
		}
		val = val*10 + int64(c-'0')
	}
	if neg {
		val = -val
	}
	return val, nil
}

func parseDialTarget(addr string) (network, address string, useTLS bool) {
	addr = strings.TrimSpace(addr)
	if strings.HasPrefix(addr, "tls://") {
		return "tcp", strings.TrimPrefix(addr, "tls://"), true
	}
	if strings.HasPrefix(addr, "rediss://") {
		return "tcp", strings.TrimPrefix(addr, "rediss://"), true
	}
	if strings.HasPrefix(addr, "unix://") {
		return "unix", strings.TrimPrefix(addr, "unix://"), false
	}
	if strings.HasPrefix(addr, "/") {
		return "unix", addr, false
	}
	return "tcp", addr, false
}
