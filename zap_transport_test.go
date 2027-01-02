// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Licensed under the Apache License, Version 2.0.

package kv

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseURLZAPSchemes(t *testing.T) {
	opt, err := ParseURL("zap+pq://kv.zt:9999/2?tls_dir=/etc/hanzo/pq-zap-tls")
	if err != nil {
		t.Fatalf("ParseURL zap+pq: %v", err)
	}
	if !opt.UseZAP {
		t.Fatal("expected UseZAP=true")
	}
	if opt.Addr != "kv.zt:9999" {
		t.Fatalf("Addr = %q, want kv.zt:9999", opt.Addr)
	}
	if opt.DB != 2 {
		t.Fatalf("DB = %d, want 2", opt.DB)
	}
	if opt.ZAPTLSDir != "/etc/hanzo/pq-zap-tls" {
		t.Fatalf("ZAPTLSDir = %q, want /etc/hanzo/pq-zap-tls", opt.ZAPTLSDir)
	}
	if opt.ZAPServerName != DefaultZAPServerName {
		t.Fatalf("ZAPServerName = %q, want %q", opt.ZAPServerName, DefaultZAPServerName)
	}

	opt2, err := ParseURL("zap+purepq://admin:s3cret@kv.zt/4?server_name=kv.internal&read_timeout=5s")
	if err != nil {
		t.Fatalf("ParseURL zap+purepq: %v", err)
	}
	if !opt2.UseZAP || opt2.Addr != "kv.zt:9999" || opt2.Username != "admin" || opt2.Password != "s3cret" || opt2.DB != 4 || opt2.ZAPServerName != "kv.internal" || opt2.ReadTimeout != 5*time.Second {
		t.Fatalf("unexpected zap+purepq options: %+v", opt2)
	}

	opt3, err := ParseURL("zap://dgx.zt")
	if err != nil {
		t.Fatalf("ParseURL zap: %v", err)
	}
	if !opt3.UseZAP || opt3.Network != "tcp" || opt3.Addr != "dgx.zt:9999" || opt3.DB != 0 {
		t.Fatalf("unexpected zap options: %+v", opt3)
	}

	// Local UDS via zap:///path and unix:///path both enable ZAP 302 without TLS.
	optUDS1, err := ParseURL("zap:///run/hanzo/zapdb.sock")
	if err != nil {
		t.Fatalf("ParseURL zap UDS: %v", err)
	}
	if !optUDS1.UseZAP || optUDS1.Network != "unix" || optUDS1.Addr != "/run/hanzo/zapdb.sock" || optUDS1.DB != 0 || optUDS1.TLSConfig != nil {
		t.Fatalf("unexpected zap UDS options: %+v", optUDS1)
	}
	optUDS2, err := ParseURL("zap://:secret@/run/hanzo/zapdb.sock?db=2")
	if err != nil {
		t.Fatalf("ParseURL zap UDS with auth/db: %v", err)
	}
	if !optUDS2.UseZAP || optUDS2.Network != "unix" || optUDS2.Addr != "/run/hanzo/zapdb.sock" || optUDS2.Password != "secret" || optUDS2.DB != 2 {
		t.Fatalf("unexpected zap UDS auth/db options: %+v", optUDS2)
	}
	optUDS3, err := ParseURL("unix:///run/hanzo/zapdb.sock?db=1")
	if err != nil {
		t.Fatalf("ParseURL unix UDS: %v", err)
	}
	if !optUDS3.UseZAP || optUDS3.Network != "unix" || optUDS3.Addr != "/run/hanzo/zapdb.sock" || optUDS3.DB != 1 || optUDS3.TLSConfig != nil {
		t.Fatalf("unexpected unix UDS options: %+v", optUDS3)
	}

	// Fail-closed rejection of insecure ZAP schemes and cluster-local hosts across ALL schemes.
	for _, rejected := range []string{
		"zap+plain://kv.zt:9999",
		"zap+insecure://kv.zt:9999",
		"zap+tls://kv.zt:9999",
		"zap://kv.hanzo.svc.cluster.local:9999",
		"zap+pq://kv.hanzo.svc.cluster.local/0",
		"kv://kv.hanzo.svc.cluster.local:6379/0",
		"kvs://kv.hanzo.svc.cluster.local:6379/0",
		"kv://KV.HANZO.SVC.CLUSTER.LOCAL.:6379",
		"zap://svc.cluster.local:9999",
	} {
		if _, err := ParseURL(rejected); !errors.Is(err, ErrPurePQRequired) {
			t.Fatalf("ParseURL(%q) err = %v, want ErrPurePQRequired", rejected, err)
		}
	}

	// Reject unsupported/compound schemes.
	for _, bad := range []string{
		"zap+zt://kv.zt",
		"zap+pq+zt://kv.zt",
		"zap+purepq+zt://kv.zt",
		"zap+unix:///run/hanzo/zapdb.sock",
		"redis://127.0.0.1:6379",
		"http://127.0.0.1:9999",
	} {
		if _, err := ParseURL(bad); err == nil {
			t.Fatalf("ParseURL(%q) succeeded, want error", bad)
		}
	}

	// Direct NewClient with rejected URL or cluster-local host fails closed.
	badPlain := NewClient(&Options{Addr: "zap+plain://kv.zt:9999"})
	defer badPlain.Close()
	if err := badPlain.Ping(context.Background()).Err(); !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("direct zap+plain err = %v, want ErrPurePQRequired", err)
	}
	badCluster := NewClient(&Options{Addr: "kv.hanzo.svc.cluster.local:9999", UseZAP: true})
	defer badCluster.Close()
	if err := badCluster.Ping(context.Background()).Err(); !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("direct cluster-local err = %v, want ErrPurePQRequired", err)
	}

	if _, err := ParseURL("zap+pq://127.0.0.1:9999?skip_verify=true"); !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("expected ErrPurePQRequired for skip_verify=true, got %v", err)
	}
	if _, err := ParseURL("zap+pq://127.0.0.1:9999?skip_verify=true&skip_verify=false"); !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("expected ErrPurePQRequired for smuggled skip_verify=true, got %v", err)
	}
	if _, err := ParseURL("kv://127.0.0.1:6379?skip_verify=true"); err == nil {
		t.Fatal("expected plaintext kv:// skip_verify=true to fail")
	}
	kvsOpt, err := ParseURL("kvs://localhost:6379")
	if err != nil {
		t.Fatalf("ParseURL kvs: %v", err)
	}
	if kvsOpt.TLSConfig == nil {
		t.Fatal("expected non-nil TLSConfig for kvs://")
	}
	if len(kvsOpt.TLSConfig.CurvePreferences) != 1 || kvsOpt.TLSConfig.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("kvs CurvePreferences = %v, want [MLKEM1024] only", kvsOpt.TLSConfig.CurvePreferences)
	}
	sentinelOpt, err := ParseFailoverURL("kvs://localhost:26379?master_name=mymaster")
	if err != nil {
		t.Fatalf("ParseFailoverURL kvs: %v", err)
	}
	if sentinelOpt.TLSConfig == nil {
		t.Fatal("expected non-nil TLSConfig for sentinel kvs://")
	}
	if len(sentinelOpt.TLSConfig.CurvePreferences) != 1 || sentinelOpt.TLSConfig.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("sentinel kvs CurvePreferences = %v, want [MLKEM1024] only", sentinelOpt.TLSConfig.CurvePreferences)
	}

	// Direct NewClient(&Options{Addr: "zap+pq://..."}) activation.
	directClient := NewClient(&Options{Addr: "zap+pq://127.0.0.1:9999/3?server_name=direct.internal"})
	defer directClient.Close()
	if !directClient.Options().UseZAP || directClient.Options().Addr != "127.0.0.1:9999" || directClient.Options().DB != 3 || directClient.Options().ZAPServerName != "direct.internal" {
		t.Fatalf("direct NewClient zap+pq init failed: %+v", directClient.Options())
	}

	// Direct NewUniversalClient(&UniversalOptions{Addrs: []string{"zap+pq://..."}}) activation.
	uni := NewUniversalClient(&UniversalOptions{Addrs: []string{"zap+pq://127.0.0.1:9999/5"}})
	defer uni.Close()
	uniClient, ok := uni.(*Client)
	if !ok {
		t.Fatalf("expected *Client from NewUniversalClient, got %T", uni)
	}
	if !uniClient.Options().UseZAP || uniClient.Options().Addr != "127.0.0.1:9999" || uniClient.Options().DB != 5 {
		t.Fatalf("NewUniversalClient zap+pq init failed: %+v", uniClient.Options())
	}
}

func TestZapKVBinaryCodecAndTLV(t *testing.T) {
	req, err := EncodeZapKVRequest(2, "SET", [][]byte{[]byte("hello"), []byte("world"), []byte("EX"), []byte("60")})
	if err != nil {
		t.Fatalf("EncodeZapKVRequest: %v", err)
	}
	if len(req)%8 != 0 {
		t.Fatalf("request frame length %d not 8-byte aligned", len(req))
	}
	if string(req[0:4]) != "ZAP\x00" {
		t.Fatalf("magic = %q", req[0:4])
	}
	if got := binary.LittleEndian.Uint16(req[4:6]); got != ZAPKVVersion {
		t.Fatalf("version = %d, want %d", got, ZAPKVVersion)
	}
	if got := binary.LittleEndian.Uint16(req[6:8]); got != ZAPMsgKVBin {
		t.Fatalf("msg_type = %d, want %d", got, ZAPMsgKVBin)
	}
	if got := binary.LittleEndian.Uint32(req[8:12]); got != ZAPKVHeaderSize {
		t.Fatalf("root_offset = %d, want %d", got, ZAPKVHeaderSize)
	}
	if got := binary.LittleEndian.Uint32(req[12:16]); int(got) != len(req) {
		t.Fatalf("total_size = %d, want %d", got, len(req))
	}

	// Verify ReadZapKVFrame + DecodeZapKVRequest exact round-trip.
	readBack, err := ReadZapKVFrame(bytes.NewReader(req))
	if err != nil {
		t.Fatalf("ReadZapKVFrame: %v", err)
	}
	db, op, args, err := DecodeZapKVRequest(readBack)
	if err != nil {
		t.Fatalf("DecodeZapKVRequest: %v", err)
	}
	if db != 2 || op != "SET" || len(args) != 4 || string(args[0]) != "hello" || string(args[1]) != "world" || string(args[2]) != "EX" || string(args[3]) != "60" {
		t.Fatalf("decoded request mismatch: db=%d op=%q args=%q", db, op, args)
	}

	// Verify all 7 ZAP_VAL_* TLV types round-trip cleanly.
	cases := []struct {
		name   string
		status uint32
		val    ZapKVValue
	}{
		{name: "null", status: 200, val: ZapKVValue{Kind: ZAPValNull}},
		{name: "string", status: 200, val: ZapKVValue{Kind: ZAPValString, Bytes: []byte("binary\x00\xffdata")}},
		{name: "int64", status: 200, val: ZapKVValue{Kind: ZAPValInt64, Int64: -9876543210}},
		{name: "error", status: 400, val: ZapKVValue{Kind: ZAPValError, Err: "WRONGTYPE Operation against a key holding the wrong kind of value"}},
		{name: "bool_true", status: 200, val: ZapKVValue{Kind: ZAPValBool, Bool: true}},
		{name: "bool_false", status: 200, val: ZapKVValue{Kind: ZAPValBool, Bool: false}},
		{name: "double", status: 200, val: ZapKVValue{Kind: ZAPValDouble, Double: 3.141592653589793}},
		{name: "nested_array", status: 200, val: ZapKVValue{
			Kind: ZAPValArray,
			Array: []ZapKVValue{
				{Kind: ZAPValString, Bytes: []byte("0")},
				{Kind: ZAPValArray, Array: []ZapKVValue{
					{Kind: ZAPValString, Bytes: []byte("k1")},
					{Kind: ZAPValNull},
					{Kind: ZAPValInt64, Int64: 42},
					{Kind: ZAPValBool, Bool: true},
					{Kind: ZAPValDouble, Double: -0.25},
				}},
			},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frame, err := EncodeZapKVResponse(tc.status, tc.val)
			if err != nil {
				t.Fatalf("EncodeZapKVResponse: %v", err)
			}
			gotFrame, err := ReadZapKVFrame(bytes.NewReader(frame))
			if err != nil {
				t.Fatalf("ReadZapKVFrame: %v", err)
			}
			gotStatus, gotVal, err := DecodeZapKVResponse(gotFrame)
			if err != nil {
				t.Fatalf("DecodeZapKVResponse: %v", err)
			}
			if gotStatus != tc.status {
				t.Fatalf("status = %d, want %d", gotStatus, tc.status)
			}
			assertZapValueEqual(t, gotVal, tc.val)
		})
	}
}

func assertZapValueEqual(t *testing.T, got, want ZapKVValue) {
	t.Helper()
	if got.Kind != want.Kind {
		t.Fatalf("Kind = 0x%02x, want 0x%02x", got.Kind, want.Kind)
	}
	switch want.Kind {
	case ZAPValNull:
	case ZAPValString:
		if !bytes.Equal(got.Bytes, want.Bytes) {
			t.Fatalf("Bytes = %x, want %x", got.Bytes, want.Bytes)
		}
	case ZAPValInt64:
		if got.Int64 != want.Int64 {
			t.Fatalf("Int64 = %d, want %d", got.Int64, want.Int64)
		}
	case ZAPValError:
		if got.Err != want.Err {
			t.Fatalf("Err = %q, want %q", got.Err, want.Err)
		}
	case ZAPValBool:
		if got.Bool != want.Bool {
			t.Fatalf("Bool = %v, want %v", got.Bool, want.Bool)
		}
	case ZAPValDouble:
		if math.Float64bits(got.Double) != math.Float64bits(want.Double) {
			t.Fatalf("Double = %v, want %v", got.Double, want.Double)
		}
	case ZAPValArray:
		if len(got.Array) != len(want.Array) {
			t.Fatalf("Array len = %d, want %d", len(got.Array), len(want.Array))
		}
		for i := range want.Array {
			assertZapValueEqual(t, got.Array[i], want.Array[i])
		}
	}
}

// writePurePQZAPTestPKI generates an ephemeral ML-DSA-65 CA, ML-DSA-65 server
// cert, and ML-DSA-65 client cert in t.TempDir() ({ca.crt, tls.crt, tls.key}).
func writePurePQZAPTestPKI(t *testing.T) (tlsDir string, srvTLS *tls.Config) {
	t.Helper()
	tlsDir = t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 CA key: %v", err)
	}
	now := time.Now().Add(-time.Minute)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-pq-zap-test-ca"},
		NotBefore:             now,
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if err := os.WriteFile(filepath.Join(tlsDir, "ca.crt"), caPEM, 0o644); err != nil {
		t.Fatal(err)
	}

	makeLeaf := func(cn string, serial int64) (tls.Certificate, []byte, []byte) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("generate ML-DSA-65 leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{"localhost", DefaultZAPServerName},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    now,
			NotAfter:     now.Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf cert: %v", err)
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatalf("marshal leaf key: %v", err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
		return tls.Certificate{Certificate: [][]byte{der, caDER}, PrivateKey: k}, certPEM, keyPEM
	}

	srvCert, _, _ := makeLeaf(DefaultZAPServerName, 2)
	_, cliCertPEM, cliKeyPEM := makeLeaf("hanzokv-go-client", 3)
	if err := os.WriteFile(filepath.Join(tlsDir, "tls.crt"), cliCertPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tlsDir, "tls.key"), cliKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	srvTLS = &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: false,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		Certificates:           []tls.Certificate{srvCert},
		ClientCAs:              roots,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		VerifyConnection:       verifyPurePQConnectionState,
	}
	return tlsDir, srvTLS
}

type mockZapKVServer struct {
	ln          net.Listener
	password    string
	framesSeen  atomic.Int64
	mu          sync.Mutex
	strings     map[string]string
	hashes      map[string]map[string]string
	lists       map[string][]string
	sets        map[string]map[string]struct{}
	lastSeenDB  uint32
	dropAfterN  atomic.Int64
	servedTotal atomic.Int64
}

func startMockPurePQZapKVServer(t *testing.T, srvTLS *tls.Config, password string) *mockZapKVServer {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls.Listen Pure-PQ: %v", err)
	}
	s := &mockZapKVServer{
		ln:       ln,
		password: password,
		strings:  make(map[string]string),
		hashes:   make(map[string]map[string]string),
		lists:    make(map[string][]string),
		sets:     make(map[string]map[string]struct{}),
	}
	go s.acceptLoop()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *mockZapKVServer) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serveConn(conn)
	}
}

func (s *mockZapKVServer) serveConn(conn net.Conn) {
	defer conn.Close()
	if tc, ok := conn.(*tls.Conn); ok {
		if err := tc.Handshake(); err != nil {
			return
		}
	}
	authed := s.password == ""
	for {
		frame, err := ReadZapKVFrame(conn)
		if err != nil {
			return
		}
		s.framesSeen.Add(1)
		db, op, args, err := DecodeZapKVRequest(frame)
		if err != nil {
			resp, _ := EncodeZapKVResponse(400, ZapKVValue{Kind: ZAPValError, Err: "ERR " + err.Error()})
			_ = WriteZapKVFrame(conn, resp)
			return
		}
		status, val := s.exec(db, op, args, &authed)
		resp, err := EncodeZapKVResponse(status, val)
		if err != nil {
			return
		}
		if err := WriteZapKVFrame(conn, resp); err != nil {
			return
		}
		if limit := s.dropAfterN.Load(); limit > 0 && s.servedTotal.Add(1) == limit {
			// Force-close to test stale idle connection reconnect-once.
			return
		}
	}
}

func (s *mockZapKVServer) exec(db uint32, op string, args [][]byte, authed *bool) (uint32, ZapKVValue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSeenDB = db

	up := strings.ToUpper(op)
	if up == "AUTH" {
		if s.password == "" || (len(args) == 1 && string(args[0]) == s.password) || (len(args) == 2 && string(args[1]) == s.password) {
			*authed = true
			return 200, ZapKVValue{Kind: ZAPValString, Bytes: []byte("OK")}
		}
		return 400, ZapKVValue{Kind: ZAPValError, Err: "WRONGPASS invalid password"}
	}
	if !*authed {
		return 400, ZapKVValue{Kind: ZAPValError, Err: "NOAUTH Authentication required."}
	}

	k := func(raw []byte) string { return fmt.Sprintf("%d:%s", db, string(raw)) }

	switch up {
	case "PING":
		if len(args) == 1 {
			return 200, ZapKVValue{Kind: ZAPValString, Bytes: args[0]}
		}
		return 200, ZapKVValue{Kind: ZAPValString, Bytes: []byte("PONG")}
	case "SET":
		if len(args) < 2 {
			return 400, ZapKVValue{Kind: ZAPValError, Err: "ERR wrong number of arguments for 'set' command"}
		}
		s.strings[k(args[0])] = string(args[1])
		return 200, ZapKVValue{Kind: ZAPValString, Bytes: []byte("OK")}
	case "GET":
		if len(args) != 1 {
			return 400, ZapKVValue{Kind: ZAPValError, Err: "ERR wrong number of arguments for 'get' command"}
		}
		v, ok := s.strings[k(args[0])]
		if !ok {
			return 200, ZapKVValue{Kind: ZAPValNull}
		}
		return 200, ZapKVValue{Kind: ZAPValString, Bytes: []byte(v)}
	case "INCR":
		if len(args) != 1 {
			return 400, ZapKVValue{Kind: ZAPValError, Err: "ERR wrong number of arguments"}
		}
		key := k(args[0])
		cur := int64(0)
		if prev, ok := s.strings[key]; ok {
			n, err := strconv.ParseInt(prev, 10, 64)
			if err != nil {
				return 400, ZapKVValue{Kind: ZAPValError, Err: "ERR value is not an integer or out of range"}
			}
			cur = n
		}
		cur++
		s.strings[key] = strconv.FormatInt(cur, 10)
		return 200, ZapKVValue{Kind: ZAPValInt64, Int64: cur}
	case "INCRBY":
		if len(args) != 2 {
			return 400, ZapKVValue{Kind: ZAPValError, Err: "ERR wrong number of arguments"}
		}
		delta, err := strconv.ParseInt(string(args[1]), 10, 64)
		if err != nil {
			return 400, ZapKVValue{Kind: ZAPValError, Err: "ERR value is not an integer or out of range"}
		}
		key := k(args[0])
		cur := int64(0)
		if prev, ok := s.strings[key]; ok {
			n, err := strconv.ParseInt(prev, 10, 64)
			if err != nil {
				return 400, ZapKVValue{Kind: ZAPValError, Err: "ERR value is not an integer or out of range"}
			}
			cur = n
		}
		cur += delta
		s.strings[key] = strconv.FormatInt(cur, 10)
		return 200, ZapKVValue{Kind: ZAPValInt64, Int64: cur}
	case "DEL":
		var deleted int64
		for _, a := range args {
			key := k(a)
			if _, ok := s.strings[key]; ok {
				delete(s.strings, key)
				deleted++
			}
			if _, ok := s.hashes[key]; ok {
				delete(s.hashes, key)
				deleted++
			}
			if _, ok := s.lists[key]; ok {
				delete(s.lists, key)
				deleted++
			}
			if _, ok := s.sets[key]; ok {
				delete(s.sets, key)
				deleted++
			}
		}
		return 200, ZapKVValue{Kind: ZAPValInt64, Int64: deleted}
	case "MGET":
		out := make([]ZapKVValue, len(args))
		for i, a := range args {
			if v, ok := s.strings[k(a)]; ok {
				out[i] = ZapKVValue{Kind: ZAPValString, Bytes: []byte(v)}
			} else {
				out[i] = ZapKVValue{Kind: ZAPValNull}
			}
		}
		return 200, ZapKVValue{Kind: ZAPValArray, Array: out}
	case "HSET":
		if len(args) < 3 || (len(args)-1)%2 != 0 {
			return 400, ZapKVValue{Kind: ZAPValError, Err: "ERR wrong number of arguments for 'hset' command"}
		}
		key := k(args[0])
		h := s.hashes[key]
		if h == nil {
			h = make(map[string]string)
			s.hashes[key] = h
		}
		var added int64
		for i := 1; i < len(args); i += 2 {
			f, v := string(args[i]), string(args[i+1])
			if _, exists := h[f]; !exists {
				added++
			}
			h[f] = v
		}
		return 200, ZapKVValue{Kind: ZAPValInt64, Int64: added}
	case "HGET":
		if len(args) != 2 {
			return 400, ZapKVValue{Kind: ZAPValError, Err: "ERR wrong number of arguments for 'hget' command"}
		}
		h := s.hashes[k(args[0])]
		if h == nil {
			return 200, ZapKVValue{Kind: ZAPValNull}
		}
		v, ok := h[string(args[1])]
		if !ok {
			return 200, ZapKVValue{Kind: ZAPValNull}
		}
		return 200, ZapKVValue{Kind: ZAPValString, Bytes: []byte(v)}
	case "HGETALL":
		h := s.hashes[k(args[0])]
		fields := make([]string, 0, len(h))
		for f := range h {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		out := make([]ZapKVValue, 0, len(fields)*2)
		for _, f := range fields {
			out = append(out,
				ZapKVValue{Kind: ZAPValString, Bytes: []byte(f)},
				ZapKVValue{Kind: ZAPValString, Bytes: []byte(h[f])},
			)
		}
		return 200, ZapKVValue{Kind: ZAPValArray, Array: out}
	case "LPUSH":
		key := k(args[0])
		for _, a := range args[1:] {
			s.lists[key] = append([]string{string(a)}, s.lists[key]...)
		}
		return 200, ZapKVValue{Kind: ZAPValInt64, Int64: int64(len(s.lists[key]))}
	case "LRANGE":
		list := s.lists[k(args[0])]
		start, _ := strconv.Atoi(string(args[1]))
		stop, _ := strconv.Atoi(string(args[2]))
		if stop < 0 {
			stop = len(list) + stop
		}
		if start < 0 {
			start = 0
		}
		if stop >= len(list) {
			stop = len(list) - 1
		}
		var out []ZapKVValue
		for i := start; i <= stop && i < len(list); i++ {
			out = append(out, ZapKVValue{Kind: ZAPValString, Bytes: []byte(list[i])})
		}
		return 200, ZapKVValue{Kind: ZAPValArray, Array: out}
	case "SADD":
		key := k(args[0])
		set := s.sets[key]
		if set == nil {
			set = make(map[string]struct{})
			s.sets[key] = set
		}
		var added int64
		for _, a := range args[1:] {
			m := string(a)
			if _, exists := set[m]; !exists {
				set[m] = struct{}{}
				added++
			}
		}
		return 200, ZapKVValue{Kind: ZAPValInt64, Int64: added}
	case "SMEMBERS":
		set := s.sets[k(args[0])]
		members := make([]string, 0, len(set))
		for m := range set {
			members = append(members, m)
		}
		sort.Strings(members)
		out := make([]ZapKVValue, len(members))
		for i, m := range members {
			out[i] = ZapKVValue{Kind: ZAPValString, Bytes: []byte(m)}
		}
		return 200, ZapKVValue{Kind: ZAPValArray, Array: out}
	case "SCAN":
		prefix := fmt.Sprintf("%d:", db)
		var keys []string
		for fullKey := range s.strings {
			if strings.HasPrefix(fullKey, prefix) {
				keys = append(keys, strings.TrimPrefix(fullKey, prefix))
			}
		}
		sort.Strings(keys)
		keyVals := make([]ZapKVValue, len(keys))
		for i, kvKey := range keys {
			keyVals[i] = ZapKVValue{Kind: ZAPValString, Bytes: []byte(kvKey)}
		}
		return 200, ZapKVValue{
			Kind: ZAPValArray,
			Array: []ZapKVValue{
				{Kind: ZAPValString, Bytes: []byte("0")},
				{Kind: ZAPValArray, Array: keyVals},
			},
		}
	default:
		return 400, ZapKVValue{Kind: ZAPValError, Err: fmt.Sprintf("ERR unknown command '%s'", op)}
	}
}

func TestZapKVClientPurePQMTLSRoundTrip(t *testing.T) {
	tlsDir, srvTLS := writePurePQZAPTestPKI(t)
	srv := startMockPurePQZapKVServer(t, srvTLS, "pq-secret")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Connect via ParseURL("zap+pq://...").
	u := fmt.Sprintf("zap+pq://:pq-secret@%s/2?tls_dir=%s&server_name=%s", srv.ln.Addr().String(), url.QueryEscape(tlsDir), url.QueryEscape(DefaultZAPServerName))
	opt, err := ParseURL(u)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	if opt.TLSConfig == nil || opt.TLSConfig.SessionTicketsDisabled || opt.TLSConfig.ClientSessionCache == nil {
		t.Fatalf("expected TLS 1.3 session resumption enabled with shared ClientSessionCache on Pure-PQ ZAP TLSConfig")
	}
	client := NewClient(opt)
	defer client.Close()

	// Ping
	if pong, err := client.Ping(ctx).Result(); err != nil || pong != "PONG" {
		t.Fatalf("Ping = (%q, %v), want (PONG, nil)", pong, err)
	}

	// Set & Get
	if err := client.Set(ctx, "k1", "v1", 0).Err(); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if v, err := client.Get(ctx, "k1").Result(); err != nil || v != "v1" {
		t.Fatalf("Get k1 = (%q, %v)", v, err)
	}

	// Missing key -> kv.Nil
	if _, err := client.Get(ctx, "missing").Result(); !errors.Is(err, Nil) {
		t.Fatalf("Get missing err = %v, want kv.Nil", err)
	}

	// Incr
	if n, err := client.Incr(ctx, "counter").Result(); err != nil || n != 1 {
		t.Fatalf("Incr #1 = (%d, %v)", n, err)
	}
	if n, err := client.Incr(ctx, "counter").Result(); err != nil || n != 2 {
		t.Fatalf("Incr #2 = (%d, %v)", n, err)
	}

	// MGet (mixed present + nil)
	mvals, err := client.MGet(ctx, "k1", "missing", "counter").Result()
	if err != nil {
		t.Fatalf("MGet: %v", err)
	}
	if len(mvals) != 3 || mvals[0] != "v1" || mvals[1] != nil || mvals[2] != "2" {
		t.Fatalf("MGet = %#v", mvals)
	}

	// HSet & HGetAll
	if added, err := client.HSet(ctx, "h1", "f1", "a", "f2", "b").Result(); err != nil || added != 2 {
		t.Fatalf("HSet = (%d, %v)", added, err)
	}
	hmap, err := client.HGetAll(ctx, "h1").Result()
	if err != nil || len(hmap) != 2 || hmap["f1"] != "a" || hmap["f2"] != "b" {
		t.Fatalf("HGetAll = (%#v, %v)", hmap, err)
	}

	// LPush & LRange
	if l, err := client.LPush(ctx, "list1", "a", "b").Result(); err != nil || l != 2 {
		t.Fatalf("LPush = (%d, %v)", l, err)
	}
	items, err := client.LRange(ctx, "list1", 0, -1).Result()
	if err != nil || len(items) != 2 || items[0] != "b" || items[1] != "a" {
		t.Fatalf("LRange = (%#v, %v)", items, err)
	}

	// SAdd & SMembers
	if added, err := client.SAdd(ctx, "set1", "x", "y").Result(); err != nil || added != 2 {
		t.Fatalf("SAdd = (%d, %v)", added, err)
	}
	members, err := client.SMembers(ctx, "set1").Result()
	if err != nil || len(members) != 2 || members[0] != "x" || members[1] != "y" {
		t.Fatalf("SMembers = (%#v, %v)", members, err)
	}

	// Scan
	keys, cursor, err := client.Scan(ctx, 0, "*", 10).Result()
	if err != nil || cursor != 0 || len(keys) < 2 {
		t.Fatalf("Scan = (%#v, %d, %v)", keys, cursor, err)
	}

	// Pipeline
	pipe := client.Pipeline()
	pSet := pipe.Set(ctx, "pk", "pv", 0)
	pGet := pipe.Get(ctx, "pk")
	pIncr := pipe.Incr(ctx, "counter")
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatalf("Pipeline Exec: %v", err)
	}
	if pSet.Val() != "OK" || pGet.Val() != "pv" || pIncr.Val() != 3 {
		t.Fatalf("Pipeline results mismatch: set=%q get=%q incr=%d", pSet.Val(), pGet.Val(), pIncr.Val())
	}

	// Del
	if delN, err := client.Del(ctx, "pk").Result(); err != nil || delN != 1 {
		t.Fatalf("Del = (%d, %v)", delN, err)
	}

	// Unsupported EvalSha returns clean server error without panicking.
	if err := client.EvalSha(ctx, "deadbeef", nil).Err(); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("EvalSha err = %v, want unknown command error", err)
	}

	// Subscribe fails cleanly with ErrZAPPubSubUnsupported and Channel closes cleanly.
	sub := client.Subscribe(ctx, "events")
	if _, err := sub.Receive(ctx); !errors.Is(err, ErrZAPPubSubUnsupported) {
		t.Fatalf("Subscribe.Receive err = %v, want ErrZAPPubSubUnsupported", err)
	}
	ch := sub.Channel()
	select {
	case _, open := <-ch:
		if open {
			t.Fatal("expected unsupported ZAP pubsub channel to close immediately")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for unsupported ZAP pubsub channel to close")
	}
	_ = sub.Close()

	// Verify direct NewUniversalClient with zap+pq:// Addr works end-to-end.
	uni := NewUniversalClient(&UniversalOptions{
		Addrs: []string{u},
	})
	defer uni.Close()
	if v, err := uni.Get(ctx, "k1").Result(); err != nil || v != "v1" {
		t.Fatalf("UniversalClient Get k1 = (%q, %v)", v, err)
	}

	// Verify stale idle connection reconnect-once recovers transparently.
	srv.dropAfterN.Store(srv.servedTotal.Load() + 1)
	if _, err := client.Ping(ctx).Result(); err != nil {
		t.Fatalf("Ping before drop: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if pong, err := client.Ping(ctx).Result(); err != nil || pong != "PONG" {
		t.Fatalf("Ping after server-side drop (reconnect-once) = (%q, %v)", pong, err)
	}

	if srv.framesSeen.Load() == 0 {
		t.Fatal("expected binary ZAP 302 frames on server")
	}
}

func TestZapKVFailClosedClassicalTLS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Missing TLS dir with nil TLSConfig must fail closed.
	missingClient := NewClient(&Options{
		Addr:      "127.0.0.1:9999",
		UseZAP:    true,
		ZAPTLSDir: filepath.Join(t.TempDir(), "does-not-exist"),
	})
	defer missingClient.Close()
	if err := missingClient.Ping(ctx).Err(); !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("missing TLS dir err = %v, want ErrPurePQRequired", err)
	}

	// 2. Classical TLS 1.2 config must fail closed.
	tls12Client := NewClient(&Options{
		Addr:   "127.0.0.1:9999",
		UseZAP: true,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	})
	defer tls12Client.Close()
	if err := tls12Client.Ping(ctx).Err(); !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("TLS 1.2 err = %v, want ErrPurePQRequired", err)
	}

	// 3. Classical X25519 curve preference must fail closed.
	x25519Client := NewClient(&Options{
		Addr:   "127.0.0.1:9999",
		UseZAP: true,
		TLSConfig: &tls.Config{
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519},
		},
	})
	defer x25519Client.Close()
	if err := x25519Client.Ping(ctx).Err(); !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("X25519 err = %v, want ErrPurePQRequired", err)
	}

	// 4. Classical ECDSA P-256 server must be rejected fail-closed during handshake.
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Minute)
	ecTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: DefaultZAPServerName},
		DNSNames:              []string{"localhost", DefaultZAPServerName},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             now,
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	ecDER, err := x509.CreateCertificate(rand.Reader, ecTmpl, ecTmpl, &ecKey.PublicKey, ecKey)
	if err != nil {
		t.Fatal(err)
	}
	ecCert, err := x509.ParseCertificate(ecDER)
	if err != nil {
		t.Fatal(err)
	}
	ecSrvTLS := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{ecDER}, PrivateKey: ecKey}},
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", ecSrvTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = ReadZapKVFrame(conn)
			}(c)
		}
	}()

	// Even with a valid ML-DSA-65 client cert trusting the ECDSA CA, verifyPurePQLeaf rejects the ECDSA server leaf.
	tlsDir, _ := writePurePQZAPTestPKI(t)
	cliTLS, err := LoadPurePQZAPTLSConfig(tlsDir, DefaultZAPServerName)
	if err != nil {
		t.Fatalf("LoadPurePQZAPTLSConfig: %v", err)
	}
	cliTLS.RootCAs.AddCert(ecCert)

	ecClient := NewClient(&Options{
		Addr:          ln.Addr().String(),
		UseZAP:        true,
		TLSConfig:     cliTLS,
		ZAPServerName: DefaultZAPServerName,
	})
	defer ecClient.Close()
	if err := ecClient.Ping(ctx).Err(); err == nil {
		t.Fatal("expected fail-closed rejection against classical ECDSA server, got nil")
	}

	// 5. Mixed chain (ML-DSA-65 leaf signed by classical ECDSA CA) must be rejected fail-closed.
	pqLeafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	mixedTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(99),
		Subject:      pkix.Name{CommonName: DefaultZAPServerName},
		DNSNames:     []string{DefaultZAPServerName},
		NotBefore:    now,
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	mixedDER, err := x509.CreateCertificate(rand.Reader, mixedTmpl, ecCert, pqLeafKey.Public(), ecKey)
	if err != nil {
		t.Fatal(err)
	}
	mixedLeaf, err := x509.ParseCertificate(mixedDER)
	if err != nil {
		t.Fatal(err)
	}
	err = verifyPurePQConnectionState(tls.ConnectionState{
		Version:          tls.VersionTLS13,
		CurveID:          tls.MLKEM1024,
		PeerCertificates: []*x509.Certificate{mixedLeaf},
		VerifiedChains:   [][]*x509.Certificate{{mixedLeaf, ecCert}},
	})
	if !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("mixed ML-DSA leaf + ECDSA CA chain err = %v, want ErrPurePQRequired", err)
	}
}

func TestZapKVCustomDialerPurePQMTLS(t *testing.T) {
	tlsDir, srvTLS := writePurePQZAPTestPKI(t)
	srv := startMockPurePQZapKVServer(t, srvTLS, "zt-secret")
	srvAddr := srv.ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var (
		dialCount atomic.Int64
		gotNet    atomic.Value
		gotAddr   atomic.Value
	)
	customDialer := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCount.Add(1)
		gotNet.Store(network)
		gotAddr.Store(addr)
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srvAddr)
	}

	// Simulate .zt routing: zap://kv.zt defaults to kv.zt:9999 and routes through Options.Dialer
	// wrapped in Pure-PQ mTLS 1.3 (ML-KEM-1024 + ML-DSA-65).
	opt, err := ParseURL(fmt.Sprintf("zap://:zt-secret@kv.zt/3?tls_dir=%s&server_name=%s",
		url.QueryEscape(tlsDir), url.QueryEscape(DefaultZAPServerName)))
	if err != nil {
		t.Fatalf("ParseURL zap://kv.zt: %v", err)
	}
	opt.Dialer = customDialer

	client := NewClient(opt)
	defer client.Close()

	if pong, err := client.Ping(ctx).Result(); err != nil || pong != "PONG" {
		t.Fatalf("Ping via custom Dialer = (%q, %v), want (PONG, nil)", pong, err)
	}
	if dialCount.Load() == 0 {
		t.Fatal("expected custom Options.Dialer to be invoked")
	}
	if gotNet.Load() != "tcp" || gotAddr.Load() != "kv.zt:9999" {
		t.Fatalf("custom Dialer got (%v, %v), want (tcp, kv.zt:9999)", gotNet.Load(), gotAddr.Load())
	}

	if err := client.Set(ctx, "zt-key", "zt-val", 0).Err(); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if v, err := client.Get(ctx, "zt-key").Result(); err != nil || v != "zt-val" {
		t.Fatalf("Get = (%q, %v), want (zt-val, nil)", v, err)
	}
	if n, err := client.IncrBy(ctx, "zt-cnt", 5).Result(); err != nil || n != 5 {
		t.Fatalf("IncrBy = (%d, %v), want (5, nil)", n, err)
	}
	if n, err := client.Del(ctx, "zt-key", "zt-cnt").Result(); err != nil || n != 2 {
		t.Fatalf("Del = (%d, %v), want (2, nil)", n, err)
	}
}

func startMockUnixZapKVServer(t *testing.T, sockPath, password string) *mockZapKVServer {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix %s: %v", sockPath, err)
	}
	s := &mockZapKVServer{
		ln:       ln,
		password: password,
		strings:  make(map[string]string),
		hashes:   make(map[string]map[string]string),
		lists:    make(map[string][]string),
		sets:     make(map[string]map[string]struct{}),
	}
	go s.acceptLoop()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func TestZapKVUnixSocketRoundTrip(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "zapdb.sock")
	srv := startMockUnixZapKVServer(t, sockPath, "")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. zap:///path/to/sock (canonical single-scheme UDS).
	opt1, err := ParseURL("zap://" + sockPath)
	if err != nil {
		t.Fatalf("ParseURL zap UDS: %v", err)
	}
	c1 := NewClient(opt1)
	defer c1.Close()

	if pong, err := c1.Ping(ctx).Result(); err != nil || pong != "PONG" {
		t.Fatalf("zap UDS Ping = (%q, %v)", pong, err)
	}
	if err := c1.Set(ctx, "uds-k", "uds-v", 0).Err(); err != nil {
		t.Fatalf("zap UDS Set: %v", err)
	}
	if v, err := c1.Get(ctx, "uds-k").Result(); err != nil || v != "uds-v" {
		t.Fatalf("zap UDS Get = (%q, %v)", v, err)
	}
	if _, err := c1.HSet(ctx, "uds-h", "f", "val").Result(); err != nil {
		t.Fatalf("zap UDS HSet: %v", err)
	}
	if v, err := c1.HGet(ctx, "uds-h", "f").Result(); err != nil || v != "val" {
		t.Fatalf("zap UDS HGet = (%q, %v)", v, err)
	}

	// 2. unix:///path/to/sock?db=2 (separate logical DB over ZAP 302 UDS).
	opt2, err := ParseURL("unix://" + sockPath + "?db=2")
	if err != nil {
		t.Fatalf("ParseURL unix UDS: %v", err)
	}
	c2 := NewClient(opt2)
	defer c2.Close()

	if _, err := c2.Get(ctx, "uds-k").Result(); !errors.Is(err, Nil) {
		t.Fatalf("unix UDS db=2 Get uds-k err = %v, want kv.Nil", err)
	}
	if n, err := c2.IncrBy(ctx, "uds-n", 7).Result(); err != nil || n != 7 {
		t.Fatalf("unix UDS db=2 IncrBy = (%d, %v), want (7, nil)", n, err)
	}

	// 3. Direct Options{Addr: sockPath, UseZAP: true} + custom Dialer on UDS.
	var udsDials atomic.Int64
	c3 := NewClient(&Options{
		Addr:   sockPath,
		UseZAP: true,
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "unix" || addr != sockPath {
				return nil, fmt.Errorf("unexpected dial (%q, %q)", network, addr)
			}
			udsDials.Add(1)
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	})
	defer c3.Close()

	if v, err := c3.Get(ctx, "uds-k").Result(); err != nil || v != "uds-v" {
		t.Fatalf("direct UDS Get = (%q, %v), want (uds-v, nil)", v, err)
	}
	if udsDials.Load() == 0 {
		t.Fatal("expected custom Dialer to be invoked on UDS")
	}
	if srv.framesSeen.Load() == 0 {
		t.Fatal("expected ZAP 302 frames on mock UDS server")
	}
}

func TestZapDirectReplyFastPathParityWithRESP(t *testing.T) {
	ctx := context.Background()

	// Verify appendCmderZapFrame produces byte-identical frames to EncodeZapKVRequest.
	cmd := NewStatusCmd(ctx, "set", "session:1", []byte("val"), "EX", int64(60))
	directFrame, err := appendCmderZapFrame(nil, 3, cmd)
	if err != nil {
		t.Fatalf("appendCmderZapFrame: %v", err)
	}
	wantFrame, err := EncodeZapKVRequest(3, "SET", [][]byte{[]byte("session:1"), []byte("val"), []byte("EX"), []byte("60")})
	if err != nil {
		t.Fatalf("EncodeZapKVRequest: %v", err)
	}
	if !bytes.Equal(directFrame, wantFrame) {
		t.Fatalf("appendCmderZapFrame bytes differ from EncodeZapKVRequest:\n got: %x\nwant: %x", directFrame, wantFrame)
	}

	// Verify direct typed fast-path matches fallback RESP path identically across all hot Cmder types.
	vals := []struct {
		name   string
		status uint32
		val    ZapKVValue
	}{
		{"ok", 200, ZapKVValue{Kind: ZAPValString, Bytes: []byte("OK")}},
		{"pong", 200, ZapKVValue{Kind: ZAPValString, Bytes: []byte("PONG")}},
		{"str", 200, ZapKVValue{Kind: ZAPValString, Bytes: []byte("hello\x00world")}},
		{"num_str", 200, ZapKVValue{Kind: ZAPValString, Bytes: []byte("42")}},
		{"float_str", 200, ZapKVValue{Kind: ZAPValString, Bytes: []byte("3.5")}},
		{"null", 200, ZapKVValue{Kind: ZAPValNull}},
		{"int_one", 200, ZapKVValue{Kind: ZAPValInt64, Int64: 1}},
		{"int_zero", 200, ZapKVValue{Kind: ZAPValInt64, Int64: 0}},
		{"int_neg", 200, ZapKVValue{Kind: ZAPValInt64, Int64: -99}},
		{"bool_t", 200, ZapKVValue{Kind: ZAPValBool, Bool: true}},
		{"bool_f", 200, ZapKVValue{Kind: ZAPValBool, Bool: false}},
		{"double", 200, ZapKVValue{Kind: ZAPValDouble, Double: 12.25}},
		{"err", 400, ZapKVValue{Kind: ZAPValError, Err: "WRONGTYPE Operation against a key holding the wrong kind of value"}},
		{"status_err", 500, ZapKVValue{Kind: ZAPValString, Bytes: []byte("ERR backend")}},
	}

	for _, tc := range vals {
		t.Run("StringCmd_"+tc.name, func(t *testing.T) {
			a, b := NewStringCmd(ctx, "get", "k"), NewStringCmd(ctx, "get", "k")
			errA := applyZAPReplyToCmder(a, tc.status, tc.val)
			errB := applyZAPReplyViaRESP(b, tc.status, tc.val)
			if (errA == nil) != (errB == nil) || (errA != nil && errA.Error() != errB.Error()) || a.Val() != b.Val() {
				t.Fatalf("StringCmd mismatch: fast=(%q, %v) resp=(%q, %v)", a.Val(), errA, b.Val(), errB)
			}
		})
		t.Run("StatusCmd_"+tc.name, func(t *testing.T) {
			a, b := NewStatusCmd(ctx, "ping"), NewStatusCmd(ctx, "ping")
			errA := applyZAPReplyToCmder(a, tc.status, tc.val)
			errB := applyZAPReplyViaRESP(b, tc.status, tc.val)
			if (errA == nil) != (errB == nil) || (errA != nil && errA.Error() != errB.Error()) || a.Val() != b.Val() {
				t.Fatalf("StatusCmd mismatch: fast=(%q, %v) resp=(%q, %v)", a.Val(), errA, b.Val(), errB)
			}
		})
		t.Run("IntCmd_"+tc.name, func(t *testing.T) {
			a, b := NewIntCmd(ctx, "incr", "k"), NewIntCmd(ctx, "incr", "k")
			errA := applyZAPReplyToCmder(a, tc.status, tc.val)
			errB := applyZAPReplyViaRESP(b, tc.status, tc.val)
			if (errA == nil) != (errB == nil) || (errA != nil && errA.Error() != errB.Error()) || a.Val() != b.Val() {
				t.Fatalf("IntCmd mismatch: fast=(%d, %v) resp=(%d, %v)", a.Val(), errA, b.Val(), errB)
			}
		})
		t.Run("BoolCmd_"+tc.name, func(t *testing.T) {
			a, b := NewBoolCmd(ctx, "setnx", "k", "v"), NewBoolCmd(ctx, "setnx", "k", "v")
			errA := applyZAPReplyToCmder(a, tc.status, tc.val)
			errB := applyZAPReplyViaRESP(b, tc.status, tc.val)
			if (errA == nil) != (errB == nil) || (errA != nil && errA.Error() != errB.Error()) || a.Val() != b.Val() {
				t.Fatalf("BoolCmd mismatch: fast=(%v, %v) resp=(%v, %v)", a.Val(), errA, b.Val(), errB)
			}
		})
		t.Run("FloatCmd_"+tc.name, func(t *testing.T) {
			a, b := NewFloatCmd(ctx, "incrbyfloat", "k", "1"), NewFloatCmd(ctx, "incrbyfloat", "k", "1")
			errA := applyZAPReplyToCmder(a, tc.status, tc.val)
			errB := applyZAPReplyViaRESP(b, tc.status, tc.val)
			if (errA == nil) != (errB == nil) || (errA != nil && errA.Error() != errB.Error()) || a.Val() != b.Val() {
				t.Fatalf("FloatCmd mismatch: fast=(%v, %v) resp=(%v, %v)", a.Val(), errA, b.Val(), errB)
			}
		})
	}

	// Verify array replies for StringSliceCmd and SliceCmd.
	arrVal := ZapKVValue{
		Kind: ZAPValArray,
		Array: []ZapKVValue{
			{Kind: ZAPValString, Bytes: []byte("a")},
			{Kind: ZAPValNull},
			{Kind: ZAPValInt64, Int64: 7},
		},
	}
	ssA, ssB := NewStringSliceCmd(ctx, "lrange", "k", 0, -1), NewStringSliceCmd(ctx, "lrange", "k", 0, -1)
	if errA, errB := applyZAPReplyToCmder(ssA, 200, arrVal), applyZAPReplyViaRESP(ssB, 200, arrVal); errA != nil || errB != nil || len(ssA.Val()) != len(ssB.Val()) {
		t.Fatalf("StringSliceCmd mismatch: fast=(%v, %v) resp=(%v, %v)", ssA.Val(), errA, ssB.Val(), errB)
	}
	for i := range ssA.Val() {
		if ssA.Val()[i] != ssB.Val()[i] {
			t.Fatalf("StringSliceCmd[%d]: fast=%q resp=%q", i, ssA.Val()[i], ssB.Val()[i])
		}
	}
	slA, slB := NewSliceCmd(ctx, "mget", "a", "b", "c"), NewSliceCmd(ctx, "mget", "a", "b", "c")
	if errA, errB := applyZAPReplyToCmder(slA, 200, arrVal), applyZAPReplyViaRESP(slB, 200, arrVal); errA != nil || errB != nil || len(slA.Val()) != len(slB.Val()) {
		t.Fatalf("SliceCmd mismatch: fast=(%v, %v) resp=(%v, %v)", slA.Val(), errA, slB.Val(), errB)
	}
	for i := range slA.Val() {
		if slA.Val()[i] != slB.Val()[i] {
			t.Fatalf("SliceCmd[%d]: fast=%#v resp=%#v", i, slA.Val()[i], slB.Val()[i])
		}
	}

	// Verify DurationCmd fast-path parity (TTL/PTTL positive, -1, -2, string, null).
	for _, dVal := range []ZapKVValue{
		{Kind: ZAPValInt64, Int64: 60},
		{Kind: ZAPValInt64, Int64: -1},
		{Kind: ZAPValInt64, Int64: -2},
		{Kind: ZAPValString, Bytes: []byte("120")},
		{Kind: ZAPValNull},
	} {
		dA, dB := NewDurationCmd(ctx, time.Second, "ttl", "k"), NewDurationCmd(ctx, time.Second, "ttl", "k")
		errA, errB := applyZAPReplyToCmder(dA, 200, dVal), applyZAPReplyViaRESP(dB, 200, dVal)
		if (errA == nil) != (errB == nil) || (errA != nil && errA.Error() != errB.Error()) || dA.Val() != dB.Val() {
			t.Fatalf("DurationCmd mismatch: fast=(%v, %v) resp=(%v, %v)", dA.Val(), errA, dB.Val(), errB)
		}
	}

	// Verify MapStringStringCmd fast-path parity (HGETALL).
	mapVal := ZapKVValue{
		Kind: ZAPValArray,
		Array: []ZapKVValue{
			{Kind: ZAPValString, Bytes: []byte("f1")},
			{Kind: ZAPValString, Bytes: []byte("v1")},
			{Kind: ZAPValString, Bytes: []byte("f2")},
			{Kind: ZAPValInt64, Int64: 42},
		},
	}
	mA, mB := NewMapStringStringCmd(ctx, "hgetall", "h"), NewMapStringStringCmd(ctx, "hgetall", "h")
	if errA, errB := applyZAPReplyToCmder(mA, 200, mapVal), applyZAPReplyViaRESP(mB, 200, mapVal); errA != nil || errB != nil || len(mA.Val()) != len(mB.Val()) {
		t.Fatalf("MapStringStringCmd mismatch: fast=(%v, %v) resp=(%v, %v)", mA.Val(), errA, mB.Val(), errB)
	}
	for k, v := range mA.Val() {
		if mB.Val()[k] != v {
			t.Fatalf("MapStringStringCmd[%q]: fast=%q resp=%q", k, v, mB.Val()[k])
		}
	}

	// Verify ScanCmd fast-path parity (SCAN).
	scanVal := ZapKVValue{
		Kind: ZAPValArray,
		Array: []ZapKVValue{
			{Kind: ZAPValString, Bytes: []byte("17")},
			{Kind: ZAPValArray, Array: []ZapKVValue{
				{Kind: ZAPValString, Bytes: []byte("k1")},
				{Kind: ZAPValString, Bytes: []byte("k2")},
			}},
		},
	}
	scA, scB := NewScanCmd(ctx, nil, "scan", 0), NewScanCmd(ctx, nil, "scan", 0)
	if errA, errB := applyZAPReplyToCmder(scA, 200, scanVal), applyZAPReplyViaRESP(scB, 200, scanVal); errA != nil || errB != nil {
		t.Fatalf("ScanCmd err mismatch: fast=%v resp=%v", errA, errB)
	}
	keysA, curA := scA.Val()
	keysB, curB := scB.Val()
	if curA != curB || len(keysA) != len(keysB) || keysA[0] != keysB[0] || keysA[1] != keysB[1] {
		t.Fatalf("ScanCmd val mismatch: fast=(%v,%d) resp=(%v,%d)", keysA, curA, keysB, curB)
	}

	// Verify IntSliceCmd, BoolSliceCmd, FloatSliceCmd, and generic Cmd fast-path parity.
	intArr := ZapKVValue{Kind: ZAPValArray, Array: []ZapKVValue{{Kind: ZAPValInt64, Int64: 1}, {Kind: ZAPValString, Bytes: []byte("-5")}}}
	isA, isB := NewIntSliceCmd(ctx, "bitfield", "k"), NewIntSliceCmd(ctx, "bitfield", "k")
	if errA, errB := applyZAPReplyToCmder(isA, 200, intArr), applyZAPReplyViaRESP(isB, 200, intArr); errA != nil || errB != nil || len(isA.Val()) != len(isB.Val()) || isA.Val()[0] != isB.Val()[0] || isA.Val()[1] != isB.Val()[1] {
		t.Fatalf("IntSliceCmd mismatch: fast=(%v,%v) resp=(%v,%v)", isA.Val(), errA, isB.Val(), errB)
	}

	boolArr := ZapKVValue{Kind: ZAPValArray, Array: []ZapKVValue{{Kind: ZAPValBool, Bool: true}, {Kind: ZAPValInt64, Int64: 0}, {Kind: ZAPValString, Bytes: []byte("OK")}}}
	bsA, bsB := NewBoolSliceCmd(ctx, "smismember", "k"), NewBoolSliceCmd(ctx, "smismember", "k")
	if errA, errB := applyZAPReplyToCmder(bsA, 200, boolArr), applyZAPReplyViaRESP(bsB, 200, boolArr); errA != nil || errB != nil || len(bsA.Val()) != len(bsB.Val()) {
		t.Fatalf("BoolSliceCmd mismatch: fast=(%v,%v) resp=(%v,%v)", bsA.Val(), errA, bsB.Val(), errB)
	}
	for i := range bsA.Val() {
		if bsA.Val()[i] != bsB.Val()[i] {
			t.Fatalf("BoolSliceCmd[%d]: fast=%v resp=%v", i, bsA.Val()[i], bsB.Val()[i])
		}
	}

	floatArr := ZapKVValue{Kind: ZAPValArray, Array: []ZapKVValue{{Kind: ZAPValDouble, Double: 1.5}, {Kind: ZAPValNull}, {Kind: ZAPValString, Bytes: []byte("2.25")}}}
	fsA, fsB := NewFloatSliceCmd(ctx, "zmscore", "k"), NewFloatSliceCmd(ctx, "zmscore", "k")
	if errA, errB := applyZAPReplyToCmder(fsA, 200, floatArr), applyZAPReplyViaRESP(fsB, 200, floatArr); errA != nil || errB != nil || len(fsA.Val()) != len(fsB.Val()) {
		t.Fatalf("FloatSliceCmd mismatch: fast=(%v,%v) resp=(%v,%v)", fsA.Val(), errA, fsB.Val(), errB)
	}
	for i := range fsA.Val() {
		if fsA.Val()[i] != fsB.Val()[i] {
			t.Fatalf("FloatSliceCmd[%d]: fast=%v resp=%v", i, fsA.Val()[i], fsB.Val()[i])
		}
	}

	for _, tc := range vals {
		t.Run("Cmd_"+tc.name, func(t *testing.T) {
			a, b := NewCmd(ctx, "do", "k"), NewCmd(ctx, "do", "k")
			errA := applyZAPReplyToCmder(a, tc.status, tc.val)
			errB := applyZAPReplyViaRESP(b, tc.status, tc.val)
			if (errA == nil) != (errB == nil) || (errA != nil && errA.Error() != errB.Error()) || a.Val() != b.Val() {
				t.Fatalf("Cmd mismatch: fast=(%#v, %v) resp=(%#v, %v)", a.Val(), errA, b.Val(), errB)
			}
		})
	}
}

func BenchmarkZapKVHotPathEncodeAndApply(b *testing.B) {
	ctx := context.Background()
	cmd := NewStringCmd(ctx, "get", "session:hot:key")
	respFrame, err := EncodeZapKVResponse(200, ZapKVValue{Kind: ZAPValString, Bytes: []byte("OK")})
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 0, 256)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf, err = appendCmderZapFrame(buf[:0], 0, cmd)
		if err != nil {
			b.Fatal(err)
		}
		status, val, err := decodeZapKVResponseView(respFrame)
		if err != nil {
			b.Fatal(err)
		}
		if err := applyZAPReplyToCmder(cmd, status, val); err != nil {
			b.Fatal(err)
		}
	}
}
