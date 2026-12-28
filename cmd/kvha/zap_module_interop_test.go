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
	"strconv"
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
	return status, frame[abs : abs+int64(blen)], nil
}

func TestNativeZAPModulePurePQmTLS(t *testing.T) {
	kvBin, err := filepath.Abs(filepath.Join("..", "..", "src", "kv-server"))
	if err != nil {
		t.Fatal(err)
	}
	zapSo, err := filepath.Abs(filepath.Join("..", "..", "modules", "zap", "zap.so"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kvBin); err != nil {
		t.Skipf("kv-server binary not built at %s: %v", kvBin, err)
	}
	if _, err := os.Stat(zapSo); err != nil {
		t.Skipf("zap.so module not built at %s: %v", zapSo, err)
	}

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

	issue := func(serial int64, cn string, eku x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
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
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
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

	_, srvCertPEM, srvKeyPEM := issue(2, "kv.hanzo.svc", x509.ExtKeyUsageServerAuth)
	// Note: in production hanzo-pq-zap-tls certs carry both ServerAuth & ClientAuth;
	// include both on the pod identity cert for mutual loopback gateway auth.
	_ = srvCertPEM
	_ = srvKeyPEM
	issueDual := func(serial int64, cn string) ([]byte, []byte) {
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
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caParsed, key.Public(), caKey)
		if err != nil {
			t.Fatalf("create dual leaf cert: %v", err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshal mldsa key: %v", err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	}
	srvCertPEM, srvKeyPEM = issueDual(2, "kv.hanzo.svc")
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
	_ = ln.Close()

	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gwPort := ln2.Addr().(*net.TCPAddr).Port
	_ = ln2.Close()

	// Start real kv-server in ZAP-only mode (--port 0) with native OpenSSL Pure-PQ mTLS 1.3 zap.so.
	cmd := exec.Command(kvBin,
		"--port", "0",
		"--save", "",
		"--appendonly", "no",
		"--dir", t.TempDir(),
		"--loadmodule", zapSo,
		"PORT", strconv.Itoa(backendPort),
		"BIND", "127.0.0.1",
	)
	cmd.Env = append(os.Environ(),
		"HANZO_ZAP_REQUIRE_PQ=true",
		"HANZO_PQ_TLS_DIR="+tlsDir,
	)
	logFile, err := os.CreateTemp(t.TempDir(), "kv-server-*.log")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("start kv-server: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = logFile.Close()
	}()

	// Front zap.so with hanzo-kv-ha --zap-gateway (GODEBUG=tlsauth=pq on loopback)
	// so unmodified Go 1.27 clients (default tlsauth=all, Go #84037) connect over
	// Pure-PQ mTLS 1.3 on BOTH hops with zero plaintext anywhere!
	gwBin := filepath.Join(t.TempDir(), "hanzo-kv-ha")
	buildCmd := exec.Command("go", "build", "-o", gwBin, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build hanzo-kv-ha: %v\n%s", err, out)
	}
	gwCmd := exec.Command(gwBin, "--zap-gateway")
	gwCmd.Env = append(os.Environ(),
		"GODEBUG=tlsauth=pq",
		"HANZO_PQ_TLS_DIR="+tlsDir,
		fmt.Sprintf("KV_ZAP_PQ_LISTEN=127.0.0.1:%d", gwPort),
		fmt.Sprintf("KV_ZAP_BACKEND_ADDR=127.0.0.1:%d", backendPort),
	)
	gwLog, err := os.CreateTemp(t.TempDir(), "kv-gw-*.log")
	if err != nil {
		t.Fatal(err)
	}
	gwCmd.Stdout = gwLog
	gwCmd.Stderr = gwLog
	if err := gwCmd.Start(); err != nil {
		t.Fatalf("start hanzo-kv-ha --zap-gateway: %v", err)
	}
	defer func() {
		_ = gwCmd.Process.Kill()
		_ = gwCmd.Wait()
		_ = gwLog.Close()
	}()

	addr := fmt.Sprintf("127.0.0.1:%d", gwPort)
	clientTLS := transport.PurePQTLSConfig(&tls.Config{
		RootCAs:      caPool,
		Certificates: []tls.Certificate{clientCert},
		ServerName:   "localhost",
	})

	var conn *tls.Conn
	var lastErr error
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, derr := tls.Dial("tcp", addr, clientTLS)
		if derr == nil {
			conn = c
			break
		}
		lastErr = derr
		time.Sleep(50 * time.Millisecond)
	}
	if conn == nil {
		logBytes, _ := os.ReadFile(logFile.Name())
		gwBytes, _ := os.ReadFile(gwLog.Name())
		t.Fatalf("kv-server zap.so not reachable over Pure-PQ mTLS 1.3 on %s (lastErr=%v)\nkv logs:\n%s\ngw logs:\n%s",
			addr, lastErr, string(logBytes), string(gwBytes))
	}
	defer conn.Close()

	// Also verify direct TCP plaintext to backend zap.so is rejected fail-closed!
	backendAddr := fmt.Sprintf("127.0.0.1:%d", backendPort)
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

	st := conn.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&st); err != nil {
		t.Fatalf("VerifyPurePQTLSState: %v", err)
	}

	// PING -> TLV STRING "PONG"
	if _, err := conn.Write(encodeTestKVBinRequest(0, "PING")); err != nil {
		t.Fatalf("write PING: %v", err)
	}
	status, body, err := readTestKVBinResponse(conn)
	if err != nil || status != 200 || len(body) < 5 || body[0] != testZAPValString || string(body[5:]) != "PONG" {
		gwBytes, _ := os.ReadFile(gwLog.Name())
		kvBytes, _ := os.ReadFile(logFile.Name())
		t.Fatalf("PING reply = status=%d body=%x err=%v\ngw logs:\n%s\nkv logs:\n%s", status, body, err, gwBytes, kvBytes)
	}

	// SET + GET + DEL on the same keep-alive Pure-PQ mTLS 1.3 connection.
	if _, err := conn.Write(encodeTestKVBinRequest(0, "SET", []byte("k"), []byte("v\x00bin"))); err != nil {
		t.Fatalf("write SET: %v", err)
	}
	status, body, err = readTestKVBinResponse(conn)
	if err != nil || status != 200 || body[0] != testZAPValString || string(body[5:]) != "OK" {
		t.Fatalf("SET reply = status=%d body=%x err=%v", status, body, err)
	}

	if _, err := conn.Write(encodeTestKVBinRequest(0, "GET", []byte("k"))); err != nil {
		t.Fatalf("write GET: %v", err)
	}
	status, body, err = readTestKVBinResponse(conn)
	if err != nil || status != 200 || body[0] != testZAPValString || !bytes.Equal(body[5:], []byte("v\x00bin")) {
		t.Fatalf("GET reply = status=%d body=%x err=%v", status, body, err)
	}

	if _, err := conn.Write(encodeTestKVBinRequest(0, "DEL", []byte("k"))); err != nil {
		t.Fatalf("write DEL: %v", err)
	}
	status, body, err = readTestKVBinResponse(conn)
	if err != nil || status != 200 || body[0] != testZAPValInt64 || binary.LittleEndian.Uint64(body[1:9]) != 1 {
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
