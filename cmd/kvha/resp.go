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
// (PING, ROLE, REPLICAOF, CONFIG SET, and 1-arg / 2-arg AUTH) with zero external
// Redis client dependencies.
type RESPClient struct {
	Addr      string
	Username  string
	Password  string
	Timeout   time.Duration
	TLSConfig *tls.Config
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

// Do executes a single RESP2 command against `kvd` (authenticating first if configured).
func (c *RESPClient) Do(ctx context.Context, args ...string) (respValue, error) {
	if len(args) == 0 {
		return respValue{}, errors.New("kvha/resp: empty command")
	}
	network, address, useTLS := parseDialTarget(c.Addr)
	if address == "" {
		return respValue{}, errors.New("kvha/resp: empty KV address")
	}

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultRESPTimeout
	}
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}

	dialer := net.Dialer{Timeout: timeout, Deadline: deadline}
	var (
		conn net.Conn
		err  error
	)
	if useTLS || c.TLSConfig != nil {
		if c.TLSConfig == nil {
			return respValue{}, errors.New("kvha/resp: TLSConfig is required for tls:// KV address")
		}
		tlsDialer := tls.Dialer{NetDialer: &dialer, Config: c.TLSConfig}
		conn, err = tlsDialer.DialContext(ctx, network, address)
	} else {
		conn, err = dialer.DialContext(ctx, network, address)
	}
	if err != nil {
		return respValue{}, fmt.Errorf("kvha/resp: dial %s: %w", address, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadline)

	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))

	if c.Password != "" {
		var authArgs []string
		if c.Username != "" {
			authArgs = []string{"AUTH", c.Username, c.Password}
		} else {
			authArgs = []string{"AUTH", c.Password}
		}
		if err := writeRESPCommand(rw.Writer, authArgs...); err != nil {
			return respValue{}, fmt.Errorf("kvha/resp: write AUTH: %w", err)
		}
		if err := rw.Flush(); err != nil {
			return respValue{}, fmt.Errorf("kvha/resp: flush AUTH: %w", err)
		}
		authReply, err := readRESPValue(rw.Reader)
		if err != nil {
			return respValue{}, fmt.Errorf("kvha/resp: AUTH failed: %w", err)
		}
		if authReply.kind == '-' {
			return respValue{}, fmt.Errorf("kvha/resp: AUTH rejected: %s", authReply.str)
		}
	}

	if err := writeRESPCommand(rw.Writer, args...); err != nil {
		return respValue{}, fmt.Errorf("kvha/resp: write %s: %w", args[0], err)
	}
	if err := rw.Flush(); err != nil {
		return respValue{}, fmt.Errorf("kvha/resp: flush %s: %w", args[0], err)
	}

	reply, err := readRESPValue(rw.Reader)
	if err != nil {
		return respValue{}, fmt.Errorf("kvha/resp: read %s reply: %w", args[0], err)
	}
	if reply.kind == '-' {
		return respValue{}, fmt.Errorf("kvha/resp: %s error: %s", args[0], reply.str)
	}
	return reply, nil
}

type respValue struct {
	kind   byte
	str    string
	num    int64
	arr    []respValue
	isNull bool
}

func writeRESPCommand(w *bufio.Writer, args ...string) error {
	if _, err := fmt.Fprintf(w, "*%d\r\n", len(args)); err != nil {
		return err
	}
	for _, arg := range args {
		if _, err := fmt.Fprintf(w, "$%d\r\n%s\r\n", len(arg), arg); err != nil {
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
		line, err := readRESPLine(r)
		if err != nil {
			return respValue{}, err
		}
		return respValue{kind: prefix, str: line}, nil
	case ':':
		line, err := readRESPLine(r)
		if err != nil {
			return respValue{}, err
		}
		n, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			return respValue{}, fmt.Errorf("invalid RESP integer %q: %w", line, err)
		}
		return respValue{kind: ':', num: n}, nil
	case '$':
		line, err := readRESPLine(r)
		if err != nil {
			return respValue{}, err
		}
		n, err := strconv.Atoi(line)
		if err != nil {
			return respValue{}, fmt.Errorf("invalid RESP bulk length %q: %w", line, err)
		}
		if n < 0 {
			return respValue{kind: '$', isNull: true}, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return respValue{}, err
		}
		return respValue{kind: '$', str: string(buf[:n])}, nil
	case '*':
		line, err := readRESPLine(r)
		if err != nil {
			return respValue{}, err
		}
		n, err := strconv.Atoi(line)
		if err != nil {
			return respValue{}, fmt.Errorf("invalid RESP array length %q: %w", line, err)
		}
		if n < 0 {
			return respValue{kind: '*', isNull: true}, nil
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

func readRESPLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), nil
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
