// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"zap-proto.io/go/transport"
)

const (
	testZAPMagic      = "ZAP\x00"
	testZAPVersion    = uint16(1)
	testZAPMsgKVBin   = uint16(302)
	testZAPHeaderSize = 16
	testZAPRootSize   = 20
	testZAPValNull    = byte(0x00)
	testZAPValString  = byte(0x01)
	testZAPValInt64   = byte(0x02)
	testZAPValError   = byte(0x03)
	testZAPValArray   = byte(0x04)
)

func encodeTestKVBinRequest(db uint32, op string, args ...[]byte) []byte {
	var argsBlob []byte
	if len(args) > 0 {
		argsBlob = binary.LittleEndian.AppendUint32(argsBlob, uint32(len(args)))
		for _, a := range args {
			argsBlob = binary.LittleEndian.AppendUint32(argsBlob, uint32(len(a)))
			argsBlob = append(argsBlob, a...)
		}
	}
	const rootOff = testZAPHeaderSize
	opOff := rootOff + testZAPRootSize
	argsOff := opOff + len(op)
	total := (argsOff + len(argsBlob) + 7) &^ 7

	buf := make([]byte, total)
	copy(buf[0:4], testZAPMagic)
	binary.LittleEndian.PutUint16(buf[4:6], testZAPVersion)
	binary.LittleEndian.PutUint16(buf[6:8], testZAPMsgKVBin)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(rootOff))
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))

	binary.LittleEndian.PutUint32(buf[rootOff:rootOff+4], db)
	if len(op) > 0 {
		pos := rootOff + 4
		binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(int32(opOff-pos)))
		binary.LittleEndian.PutUint32(buf[pos+4:pos+8], uint32(len(op)))
		copy(buf[opOff:], op)
	}
	if len(argsBlob) > 0 {
		pos := rootOff + 12
		binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(int32(argsOff-pos)))
		binary.LittleEndian.PutUint32(buf[pos+4:pos+8], uint32(len(argsBlob)))
		copy(buf[argsOff:], argsBlob)
	}
	return buf
}

func readTestKVBinResponse(r io.Reader) (uint32, []byte, error) {
	var hdr [testZAPHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	if string(hdr[0:4]) != testZAPMagic {
		return 0, nil, fmt.Errorf("invalid magic %q", hdr[0:4])
	}
	if ver := binary.LittleEndian.Uint16(hdr[4:6]); ver != testZAPVersion {
		return 0, nil, fmt.Errorf("unexpected version %d", ver)
	}
	if mt := binary.LittleEndian.Uint16(hdr[6:8]); mt != testZAPMsgKVBin {
		return 0, nil, fmt.Errorf("unexpected msg_type %d", mt)
	}
	rootOff := binary.LittleEndian.Uint32(hdr[8:12])
	total := binary.LittleEndian.Uint32(hdr[12:16])
	if total < testZAPHeaderSize+testZAPRootSize || total > 16<<20 || total%8 != 0 || rootOff < testZAPHeaderSize || rootOff > total-testZAPRootSize {
		return 0, nil, fmt.Errorf("invalid frame size %d or root %d", total, rootOff)
	}
	frame := make([]byte, total)
	copy(frame[:testZAPHeaderSize], hdr[:])
	if _, err := io.ReadFull(r, frame[testZAPHeaderSize:]); err != nil {
		return 0, nil, err
	}
	status := binary.LittleEndian.Uint32(frame[rootOff : rootOff+4])
	pos := rootOff + 4
	rel := int32(binary.LittleEndian.Uint32(frame[pos : pos+4]))
	blen := binary.LittleEndian.Uint32(frame[pos+4 : pos+8])
	if rel == 0 || blen == 0 {
		return status, nil, nil
	}
	abs := int64(pos) + int64(rel)
	if abs < int64(rootOff)+testZAPRootSize || abs+int64(blen) > int64(total) {
		return 0, nil, fmt.Errorf("body outside frame at %d, size %d", abs, blen)
	}
	return status, frame[abs : abs+int64(blen)], nil
}

type nativeKVFixture struct {
	conn                  *tls.Conn
	dir                   string
	addr, backendAddr     string
	clientTLS             *tls.Config
	pid                   int
	serverLog, gatewayLog string
}

// Prebuilt integration runs set KV_TEST_SERVER, KV_TEST_MODULE and
// KV_TEST_GATEWAY. KV_TEST_LOADER optionally selects a musl loader whose
// directory contains the matching shared libraries for kv-server.
func startNativeKV(t testing.TB, gateway bool) nativeKVFixture {
	t.Helper()
	prebuilt := os.Getenv("KV_TEST_SERVER") != "" || os.Getenv("KV_TEST_MODULE") != "" || os.Getenv("KV_TEST_GATEWAY") != ""
	artifact := func(name, fallback string) string {
		t.Helper()
		path := os.Getenv(name)
		if path == "" {
			path = fallback
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(abs); err != nil {
			if !prebuilt && os.IsNotExist(err) {
				t.Skipf("build %s first", abs)
			}
			t.Fatal(err)
		}
		return abs
	}
	kvBin := artifact("KV_TEST_SERVER", "../../src/kv-server")
	zapSo := artifact("KV_TEST_MODULE", "../../modules/zap/zap.so")
	// Mint FIPS 204 ML-DSA-65 CA, server cert, and client cert.
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kv-zap-module-pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caParsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPool := x509.NewCertPool()
	caPool.AddCert(caParsed)

	issue := func(serial int64, cn string, eku ...x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  eku,
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caParsed, key.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf cert: %v", err)
		}
		parsed, _ := x509.ParseCertificate(der)
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshal mldsa key: %v", err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed},
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	}

	_, srvCertPEM, srvKeyPEM := issue(2, "kv.hanzo.svc", x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
	clientCert, _, _ := issue(3, "cloud.hanzo.svc", x509.ExtKeyUsageClientAuth)

	tlsDir := t.TempDir()
	for _, f := range []struct {
		name string
		data []byte
	}{
		{"ca.crt", caPEM},
		{"tls.crt", srvCertPEM},
		{"tls.key", srvKeyPEM},
	} {
		if err := os.WriteFile(filepath.Join(tlsDir, f.name), f.data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backendPort := ln.Addr().(*net.TCPAddr).Port

	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	_ = ln.Close()
	if err != nil {
		t.Fatal(err)
	}
	gwPort := ln2.Addr().(*net.TCPAddr).Port
	_ = ln2.Close()

	// kv-server exits without a core listener. Keep it private and use
	// only binary ZAP over mTLS for commands, including CONFIG.
	dir := t.TempDir()
	argv := []string{kvBin}
	if loader := os.Getenv("KV_TEST_LOADER"); loader != "" {
		argv = []string{loader, "--library-path", filepath.Dir(loader), kvBin}
	}
	argv = append(argv,
		"--port", "0", "--unixsocket", filepath.Join(dir, "kv.sock"),
		"--save", "",
		"--appendonly", "no",
		"--dir", dir,
		"--loadmodule", zapSo,
		"PORT", strconv.Itoa(backendPort),
		"BIND", "127.0.0.1",
	)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{
		"HANZO_ZAP_REQUIRE_PQ=true",
		"HANZO_PQ_TLS_DIR=" + tlsDir,
	}
	logFile, err := os.CreateTemp(t.TempDir(), "kv-server-*.log")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("start kv-server: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = logFile.Close()
	})
	// Wait for the isolated server before exercising the gateway.
	socket := filepath.Join(dir, "kv.sock")
	for until := time.Now().Add(10 * time.Second); ; {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(until) {
			b, _ := os.ReadFile(logFile.Name())
			t.Fatalf("kv-server did not start: %s", b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	backendAddr := fmt.Sprintf("127.0.0.1:%d", backendPort)
	addr := backendAddr
	var gatewayLog string
	if gateway {
		// Exercise the optional two-hop PQ gateway for ordinary Go clients.
		gwBin := os.Getenv("KV_TEST_GATEWAY")
		if gwBin == "" {
			gwBin = filepath.Join(t.TempDir(), "hanzo-kv-ha")
			buildCmd := exec.Command("go", "build", "-o", gwBin, ".")
			if out, err := buildCmd.CombinedOutput(); err != nil {
				t.Fatalf("build hanzo-kv-ha: %v\n%s", err, out)
			}
		}
		addr = fmt.Sprintf("127.0.0.1:%d", gwPort)
		gwCmd := exec.Command(gwBin, "--zap-gateway")
		gwCmd.Env = []string{
			"GODEBUG=tlsauth=pq",
			"HANZO_PQ_TLS_DIR=" + tlsDir,
			"KV_ZAP_PQ_LISTEN=" + addr,
			"KV_ZAP_BACKEND_ADDR=" + backendAddr,
		}
		gwLog, err := os.CreateTemp(t.TempDir(), "kv-gw-*.log")
		if err != nil {
			t.Fatal(err)
		}
		gatewayLog = gwLog.Name()
		gwCmd.Stdout = gwLog
		gwCmd.Stderr = gwLog
		if err := gwCmd.Start(); err != nil {
			t.Fatalf("start hanzo-kv-ha --zap-gateway: %v", err)
		}
		t.Cleanup(func() {
			_ = gwCmd.Process.Kill()
			_ = gwCmd.Wait()
			_ = gwLog.Close()
		})
	}
	clientTLS := transport.PurePQTLSConfig(&tls.Config{
		RootCAs:      caPool,
		Certificates: []tls.Certificate{clientCert},
		ServerName:   "localhost",
	})

	var conn *tls.Conn
	var lastErr error
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, derr := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", addr, clientTLS)
		if derr == nil {
			conn = c
			break
		}
		lastErr = derr
		time.Sleep(50 * time.Millisecond)
	}
	if conn == nil {
		logBytes, _ := os.ReadFile(logFile.Name())
		var gwBytes []byte
		if gatewayLog != "" {
			gwBytes, _ = os.ReadFile(gatewayLog)
		}
		t.Fatalf("kv-server zap.so not reachable over Pure-PQ mTLS 1.3 on %s (lastErr=%v)\nkv logs:\n%s\ngw logs:\n%s",
			addr, lastErr, string(logBytes), string(gwBytes))
	}
	t.Cleanup(func() { _ = conn.Close() })
	st := conn.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&st); err != nil {
		t.Fatalf("VerifyPurePQTLSState: %v", err)
	}
	return nativeKVFixture{
		dir:  dir,
		conn: conn, addr: addr, backendAddr: backendAddr, clientTLS: clientTLS,
		pid: cmd.Process.Pid, serverLog: logFile.Name(), gatewayLog: gatewayLog,
	}
}

func TestNativeZAPModulePurePQmTLS(t *testing.T) {
	server := startNativeKV(t, true)
	conn, addr, backendAddr, clientTLS := server.conn, server.addr, server.backendAddr, server.clientTLS
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	// Also verify direct TCP plaintext to backend zap.so is rejected fail-closed!
	rawBackend, err := net.DialTimeout("tcp", backendAddr, time.Second)
	if err != nil {
		t.Fatalf("dial backend zap.so: %v", err)
	}
	_ = rawBackend.SetDeadline(time.Now().Add(time.Second))
	_, _ = rawBackend.Write([]byte("*1\r\n$4\r\nPING\r\n"))
	rbuf := make([]byte, 128)
	rn, rerr := rawBackend.Read(rbuf)
	_ = rawBackend.Close()
	if rerr == nil && bytes.Contains(rbuf[:rn], []byte("PONG")) {
		t.Fatalf("backend zap.so accepted plaintext RESP: %q", rbuf[:rn])
	}

	// PING -> TLV STRING "PONG"
	if _, err := conn.Write(encodeTestKVBinRequest(0, "PING")); err != nil {
		t.Fatalf("write PING: %v", err)
	}
	status, body, err := readTestKVBinResponse(conn)
	if err != nil || status != 200 || len(body) < 5 || body[0] != testZAPValString || string(body[5:]) != "PONG" {
		gwBytes, _ := os.ReadFile(server.gatewayLog)
		kvBytes, _ := os.ReadFile(server.serverLog)
		t.Fatalf("PING reply = status=%d body=%x err=%v\ngw logs:\n%s\nkv logs:\n%s", status, body, err, gwBytes, kvBytes)
	}

	// Each native backend connection owns a thread. Sample only this
	// test's child after its first complete request, with one client active.
	workers := func() int {
		t.Helper()
		tasks, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", server.pid))
		if err != nil {
			t.Fatal(err)
		}
		return len(tasks)
	}
	baseline := 0
	if runtime.GOOS == "linux" {
		baseline = workers()
	}
	call := func(op string, args ...[]byte) (uint32, []byte) {
		t.Helper()
		if _, err := conn.Write(encodeTestKVBinRequest(0, op, args...)); err != nil {
			t.Fatal(err)
		}
		status, body, err := readTestKVBinResponse(conn)
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		return status, body
	}
	config := func(name, n string) {
		t.Helper()
		status, body := call("CONFIG", []byte("SET"), []byte(name), []byte(n))
		if status != 200 || len(body) < 5 || body[0] != testZAPValString || string(body[5:]) != "OK" {
			t.Fatalf("CONFIG SET %s %s: %d %q", name, n, status, body)
		}
	}
	config("min-replicas-to-write", "99")
	status, body = call("SET", []byte("k"), []byte("blocked"))
	if status != 400 || len(body) < 5 || body[0] != testZAPValError || !bytes.Contains(body[5:], []byte("NOREPLICAS")) {
		t.Fatalf("fenced SET: %d %q", status, body)
	}
	status, body = call("GET", []byte("k"))
	if status != 200 || !bytes.Equal(body, []byte{testZAPValNull}) {
		t.Fatalf("fenced SET changed data: %d %q", status, body)
	}
	// Command metadata must cover writes beyond a hand-picked opcode list.
	// A disabled replica-lag threshold must not defeat the HA fence.
	config("min-replicas-max-lag", "0")
	for _, request := range []struct {
		op   string
		args [][]byte
	}{
		{"SET", [][]byte{[]byte("k"), []byte("v")}},
		{"GETEX", [][]byte{[]byte("k"), []byte("EX"), []byte("10")}},
		{"EVAL", [][]byte{[]byte("return redis.call('SET',KEYS[1],'v')"), []byte("1"), []byte("k")}},
	} {
		status, body := call(request.op, request.args...)
		if status != 400 || len(body) < 5 || body[0] != testZAPValError || !bytes.Contains(body[5:], []byte("NOREPLICAS")) {
			t.Fatalf("fenced %s: %d %q", request.op, status, body)
		}
	}
	config("min-replicas-max-lag", "10")
	config("min-replicas-to-write", "0")
	config("maxmemory-policy", "noeviction")
	config("maxmemory", "1")
	if status, body := call("SET", []byte("k"), []byte("oom")); status != 400 || len(body) < 5 || body[0] != testZAPValError || !bytes.Contains(body[5:], []byte("OOM")) {
		t.Fatalf("SET over memory limit: %d %q", status, body)
	}
	if status, body := call("GET", []byte("k")); status != 200 || !bytes.Equal(body, []byte{testZAPValNull}) {
		t.Fatalf("denied SET changed data: %d %q", status, body)
	}
	config("maxmemory", "0")
	// A ZAP-only process must make progress under an eviction policy. Hold
	// one evictable value across the threshold, then verify that a denied
	// write wakes the main loop without a separate RESP connection.
	config("maxmemory-policy", "volatile-lru")
	if status, _ := call("SET", []byte("cache"), []byte("old"), []byte("EX"), []byte("120")); status != 200 {
		t.Fatal("could not seed eviction")
	}
	config("maxmemory", "1")
	untilEvicted := time.Now().Add(2 * time.Second)
	for {
		if status, body := call("SET", []byte("k"), []byte("denied")); status != 400 || !bytes.Contains(body, []byte("OOM")) {
			t.Fatalf("write above eviction limit: %d %q", status, body)
		}
		if status, body := call("GET", []byte("cache")); status == 200 && bytes.Equal(body, []byte{testZAPValNull}) {
			break
		}
		if time.Now().After(untilEvicted) {
			t.Fatal("ZAP-only server never evicted the volatile key")
		}
		time.Sleep(10 * time.Millisecond)
	}
	config("maxmemory", "0")
	// Exercise heap-backed argv and response growth on a single connection.
	// The next command must still see a frame boundary after each large value.
	large := bytes.Repeat([]byte{0, 1, 2, 255}, 16385)
	args := make([][]byte, 0, 20)
	keys := make([][]byte, 0, 10)
	want := binary.LittleEndian.AppendUint32([]byte{testZAPValArray}, 10)
	for i := range 10 {
		key := []byte(fmt.Sprintf("multi:%d", i))
		value := []byte{byte(i), 0}
		if i == 5 {
			value = large
		}
		keys = append(keys, key)
		args = append(args, key, value)
		want = binary.LittleEndian.AppendUint32(append(want, testZAPValString), uint32(len(value)))
		want = append(want, value...)
	}
	if status, body := call("MSET", args...); status != 200 || len(body) < 5 || string(body[5:]) != "OK" {
		t.Fatalf("MSET: status=%d size=%d", status, len(body))
	}
	if status, body := call("MGET", keys...); status != 200 || !bytes.Equal(body, want) {
		t.Fatalf("MGET: status=%d size=%d want %d bytes", status, len(body), len(want))
	}
	if status, body := call("DEL", keys...); status != 200 || len(body) != 9 || body[0] != testZAPValInt64 || binary.LittleEndian.Uint64(body[1:]) != 10 {
		t.Fatalf("DEL many: status=%d size=%d", status, len(body))
	}
	// The engine may store a numeric string as an integer. GET and MGET
	// must still emit bulk strings, and MGET must preserve missing positions.
	key, list := []byte("number"), []byte("list")
	if status, _ := call("DECR", key); status != 200 {
		t.Fatal("DECR failed")
	}
	if status, _ := call("LPUSH", list, key); status != 200 {
		t.Fatal("LPUSH failed")
	}
	pipeline := encodeTestKVBinRequest(0, "GET", list)
	pipeline = append(pipeline, encodeTestKVBinRequest(0, "GET", key)...)
	pipeline = append(pipeline, encodeTestKVBinRequest(0, "MGET", list, key, []byte("missing"), key)...)
	if _, err := conn.Write(pipeline); err != nil {
		t.Fatal(err)
	}
	if status, body, err := readTestKVBinResponse(conn); err != nil || status != 400 || !bytes.Contains(body, []byte("WRONGTYPE")) {
		t.Fatalf("GET list: %d %q %v", status, body, err)
	}
	number := []byte{testZAPValString, 2, 0, 0, 0, '-', '1'}
	if status, body, err := readTestKVBinResponse(conn); err != nil || status != 200 || !bytes.Equal(body, number) {
		t.Fatalf("GET number: %d %q %v", status, body, err)
	}
	mixed := append([]byte{testZAPValArray, 4, 0, 0, 0, testZAPValNull}, number...)
	mixed = append(append(mixed, testZAPValNull), number...)
	if status, body, err := readTestKVBinResponse(conn); err != nil || status != 200 || !bytes.Equal(body, mixed) {
		t.Fatalf("MGET mixed: %d %q %v", status, body, err)
	}
	if status, body := call("DEL", list, key); status != 200 || len(body) != 9 || binary.LittleEndian.Uint64(body[1:]) != 2 {
		t.Fatalf("DEL mixed: %d %q", status, body)
	}
	// A control command marked NOSCRIPT remains callable over native ZAP.
	if status, body := call("ROLE"); status != 200 || len(body) < 5 || body[0] != testZAPValArray {
		t.Fatalf("ROLE: status=%d size=%d", status, len(body))
	}
	// SET + GET + DEL on the same keep-alive Pure-PQ mTLS 1.3 connection.
	if _, err := conn.Write(encodeTestKVBinRequest(0, "SET", []byte("k"), []byte("v\x00bin"))); err != nil {
		t.Fatalf("write SET: %v", err)
	}
	status, body, err = readTestKVBinResponse(conn)
	if err != nil || status != 200 || len(body) < 5 || body[0] != testZAPValString || string(body[5:]) != "OK" {
		t.Fatalf("SET reply = status=%d body=%x err=%v", status, body, err)
	}

	if _, err := conn.Write(encodeTestKVBinRequest(0, "GET", []byte("k"))); err != nil {
		t.Fatalf("write GET: %v", err)
	}
	status, body, err = readTestKVBinResponse(conn)
	if err != nil || status != 200 || len(body) < 5 || body[0] != testZAPValString || !bytes.Equal(body[5:], []byte("v\x00bin")) {
		t.Fatalf("GET reply = status=%d body=%x err=%v", status, body, err)
	}

	if _, err := conn.Write(encodeTestKVBinRequest(0, "DEL", []byte("k"))); err != nil {
		t.Fatalf("write DEL: %v", err)
	}
	status, body, err = readTestKVBinResponse(conn)
	if err != nil || status != 200 || len(body) != 9 || body[0] != testZAPValInt64 || binary.LittleEndian.Uint64(body[1:9]) != 1 {
		t.Fatalf("DEL reply = status=%d body=%x err=%v", status, body, err)
	}

	// GET missing -> TLV NULL.
	if _, err := conn.Write(encodeTestKVBinRequest(0, "GET", []byte("k"))); err != nil {
		t.Fatalf("write GET missing: %v", err)
	}
	status, body, err = readTestKVBinResponse(conn)
	if err != nil || status != 200 || len(body) != 1 || body[0] != testZAPValNull {
		t.Fatalf("GET missing reply = status=%d body=%x err=%v", status, body, err)
	}

	// Follow the test loopback. The HA contract
	// requires refusing writes on *every* follower, even if misconfigured.
	config("replica-read-only", "no")
	if status, body := call("REPLICAOF", []byte("127.0.0.1"), []byte("1")); status != 200 {
		t.Fatalf("REPLICAOF: %d %q", status, body)
	}
	if status, body := call("SET", []byte("k"), []byte("replica")); status != 400 || len(body) < 5 || body[0] != testZAPValError || !bytes.Contains(body[5:], []byte("READONLY")) {
		t.Fatalf("replica SET: %d %q", status, body)
	}
	if status, body := call("REPLICAOF", []byte("NO"), []byte("ONE")); status != 200 {
		t.Fatalf("promote: %d %q", status, body)
	}

	// Make the test server's next scheduled snapshot fail its atomic
	// rename, without depending on permissions or the effective user.
	// Native PING must surface the same persistence fault as a mutation.
	if err := os.Mkdir(filepath.Join(server.dir, "dump.rdb"), 0o700); err != nil {
		t.Fatal(err)
	}
	config("save", "1 1")
	if status, body := call("SET", []byte("snapshot"), []byte("before")); status != 200 {
		t.Fatalf("prepare snapshot: %d %q", status, body)
	}
	until := time.Now().Add(6 * time.Second)
	for {
		status, body := call("PING")
		if status == 400 && bytes.Contains(body, []byte("MISCONF")) {
			break
		}
		if status != 200 || time.Now().After(until) {
			t.Fatalf("PING did not report failed snapshot: %d %q", status, body)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if status, body := call("SET", []byte("snapshot"), []byte("lost")); status != 400 || !bytes.Contains(body, []byte("MISCONF")) {
		t.Fatalf("mutation did not report failed snapshot: %d %q", status, body)
	}
	if status, body := call("GET", []byte("snapshot")); status != 200 || len(body) < 5 || string(body[5:]) != "before" {
		t.Fatalf("snapshot error changed stored value: %d %q", status, body)
	}
	config("save", "")
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	const cycles = 12
	for i := range cycles {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", addr, clientTLS)
		if err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := c.Write(encodeTestKVBinRequest(0, "PING")); err != nil {
			c.Close()
			t.Fatal(err)
		}
		status, body, err := readTestKVBinResponse(c)
		closeErr := c.Close()
		if err != nil || closeErr != nil || status != 200 || len(body) < 5 || body[0] != testZAPValString || string(body[5:]) != "PONG" {
			t.Fatalf("cycle %d: PING status=%d body=%x read=%v close=%v", i, status, body, err, closeErr)
		}
	}
	if runtime.GOOS == "linux" {
		until := time.Now().Add(3 * time.Second)
		for {
			n := workers()
			if n <= baseline {
				t.Logf("kv-server threads with one client=%d, after %d disconnected clients=%d", baseline, cycles, n)
				break
			}
			if time.Now().After(until) {
				t.Fatalf("native workers retained after %d cycles: threads %d, baseline %d", cycles, n, baseline)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Plaintext TCP to :9653 MUST be rejected fail-closed.
	raw, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	_ = raw.SetDeadline(time.Now().Add(time.Second))
	_, _ = raw.Write([]byte("POST /cmd HTTP/1.1\r\nHost: localhost\r\n\r\n{\"cmd\":\"PING\"}"))
	buf := make([]byte, 128)
	n, rerr := raw.Read(buf)
	_ = raw.Close()
	if rerr == nil && (bytes.Contains(buf[:n], []byte("PONG")) || bytes.HasPrefix(buf[:n], []byte("HTTP/"))) {
		t.Fatalf("plaintext HTTP unexpectedly got app reply: %q", buf[:n])
	}
}

// BenchmarkNativeZAP measures a warm direct PQ connection, including socket
// I/O, with requests encoded before timing. Server CPU excludes the Go client.
// Run with GODEBUG=tlsauth=pq and the matching kv-server and zap.so.
func BenchmarkNativeZAP(b *testing.B) {
	for _, name := range []string{"SET", "GET", "MGET", "GET64KiB", "fencedSET"} {
		b.Run(name, func(b *testing.B) {
			conn := startNativeKV(b, false).conn
			_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))
			do := func(frame []byte, want uint32) []byte {
				if _, err := conn.Write(frame); err != nil {
					b.Fatal(err)
				}
				status, body, err := readTestKVBinResponse(conn)
				if err != nil || status != want || len(body) == 0 {
					b.Fatalf("status=%d want=%d len=%d err=%v", status, want, len(body), err)
				}
				return body
			}
			info := func(section string) string {
				body := do(encodeTestKVBinRequest(0, "INFO", []byte(section)), 200)
				if len(body) < 5 || body[0] != testZAPValString {
					b.Fatalf("INFO %s missing", section)
				}
				return string(body[5:])
			}
			cpu := func() float64 {
				usage := info("cpu")
				var seconds float64
				for _, key := range []string{"used_cpu_user:", "used_cpu_sys:"} {
					_, after, _ := strings.Cut(usage, key)
					field, _, _ := strings.Cut(after, "\r\n")
					n, err := strconv.ParseFloat(field, 64)
					if err != nil {
						b.Fatal(err)
					}
					seconds += n
				}
				return seconds
			}
			key := []byte("bench")
			value := bytes.Repeat([]byte{0, 0xff}, 64)
			if name == "GET64KiB" {
				value = bytes.Repeat(value, 512)
			}
			write := encodeTestKVBinRequest(0, "SET", key, value)
			do(write, 200)
			frame, want := write, uint32(200)
			switch name {
			case "GET", "GET64KiB":
				frame = encodeTestKVBinRequest(0, "GET", key)
				b.SetBytes(int64(len(value)))
			case "MGET":
				frame = encodeTestKVBinRequest(0, "MGET", key, key, key, key, key, key, key, key)
				b.SetBytes(int64(len(value)) * 8)
			case "fencedSET":
				do(encodeTestKVBinRequest(0, "CONFIG", []byte("SET"), []byte("min-replicas-to-write"), []byte("1")), 200)
				want = 400
			}
			expected := do(frame, want)
			if want == 400 && !bytes.Contains(expected, []byte("NOREPLICAS")) {
				b.Fatalf("missing write fence: %q", expected)
			}
			do(encodeTestKVBinRequest(0, "CONFIG", []byte("RESETSTAT")), 200)
			t0 := cpu()
			for b.Loop() {
				if got := do(frame, want); len(got) != len(expected) || got[0] != expected[0] {
					b.Fatal("reply changed")
				}
			}
			b.ReportMetric(1e6*(cpu()-t0)/float64(b.N), "server-us/op")
			stats := info("commandstats")
			for _, cmd := range []string{"config|get", "info"} {
				var n int
				if _, s, ok := strings.Cut(stats, "cmdstat_"+cmd+":calls="); ok {
					if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
						b.Fatal(err)
					}
				}
				if cmd == "info" {
					n -= 2 // Two CPU samples.
				}
				b.ReportMetric(float64(n)/float64(b.N), cmd+"/op")
			}
		})
	}
}
