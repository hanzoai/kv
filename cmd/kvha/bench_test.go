// Copyright 2025-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/ha/lease"
	"zap-proto.io/go/transport"
)

func generateBenchMLDSA65PKI(b *testing.B) (srvTLS, cliTLS *tls.Config) {
	b.Helper()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		b.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kvha-bench-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		b.Fatalf("CreateCertificate(CA): %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		b.Fatalf("ParseCertificate(CA): %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	makeLeaf := func(name string, serial int64, usage x509.ExtKeyUsage) tls.Certificate {
		leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			b.Fatalf("mldsa.GenerateKey(%s): %v", name, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, leafKey.Public(), caKey)
		if err != nil {
			b.Fatalf("CreateCertificate(%s): %v", name, err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
		if err != nil {
			b.Fatalf("MarshalPKCS8PrivateKey(%s): %v", name, err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			b.Fatalf("tls.X509KeyPair(%s): %v", name, err)
		}
		return pair
	}

	srvCert := makeLeaf("server", 2, x509.ExtKeyUsageServerAuth)
	cliCert := makeLeaf("client", 3, x509.ExtKeyUsageClientAuth)

	srvCfg, err := fleetTLS(&tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}, true)
	if err != nil {
		b.Fatalf("fleetTLS(server): %v", err)
	}
	srvTLS = transport.PurePQTLSConfig(srvCfg)

	cliCfg, err := fleetTLS(&tls.Config{
		Certificates: []tls.Certificate{cliCert},
		RootCAs:      pool,
		ServerName:   "localhost",
	}, false)
	if err != nil {
		b.Fatalf("fleetTLS(client): %v", err)
	}
	cliTLS = transport.PurePQTLSConfig(cliCfg)
	return srvTLS, cliTLS
}

func BenchmarkRESPWriteCommand(b *testing.B) {
	w := bufio.NewWriterSize(io.Discard, 4096)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := writeRESPCommand(w, "CONFIG", "SET", "min-replicas-to-write", "1"); err != nil {
			b.Fatal(err)
		}
	}
	_ = w.Flush()
}

func BenchmarkRESPReadRole(b *testing.B) {
	const roleReply = "*3\r\n$6\r\nmaster\r\n:421984\r\n*2\r\n*3\r\n$9\r\n10.0.0.11\r\n$4\r\n6379\r\n$6\r\n421984\r\n*3\r\n$9\r\n10.0.0.12\r\n$4\r\n6379\r\n$6\r\n421984\r\n"
	raw := []byte(roleReply)
	var br bytes.Reader
	r := bufio.NewReaderSize(&br, 4096)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		br.Reset(raw)
		r.Reset(&br)
		v, err := readRESPValue(r)
		if err != nil || v.kind != '*' || len(v.arr) != 3 {
			b.Fatalf("unexpected reply: %+v err=%v", v, err)
		}
	}
}

func BenchmarkRESPClientRoleTCP(b *testing.B) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen: %v", err)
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
				r := bufio.NewReader(conn)
				w := bufio.NewWriter(conn)
				for {
					v, err := readRESPValue(r)
					if err != nil || v.kind != '*' || len(v.arr) == 0 {
						return
					}
					switch strings.ToUpper(v.arr[0].str) {
					case "AUTH":
						_, _ = w.WriteString("+OK\r\n")
					case "PING":
						_, _ = w.WriteString("+PONG\r\n")
					case "ROLE":
						_, _ = w.WriteString("*3\r\n$6\r\nmaster\r\n:42\r\n*2\r\n*3\r\n$9\r\n10.0.0.11\r\n$4\r\n6379\r\n$2\r\n42\r\n*3\r\n$9\r\n10.0.0.12\r\n$4\r\n6379\r\n$2\r\n42\r\n")
					default:
						_, _ = w.WriteString("+OK\r\n")
					}
					if err := w.Flush(); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	client := NewRESPClient(ln.Addr().String(), "admin", "secret-pass")
	ctx := context.Background()
	if _, err := client.Role(ctx); err != nil {
		b.Fatalf("warmup Role: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		info, err := client.Role(ctx)
		if err != nil || info.Role != "master" {
			b.Fatalf("Role: %+v err=%v", info, err)
		}
	}
}

func BenchmarkRESPClientPingPurePQMTLS(b *testing.B) {
	srvTLS, cliTLS := generateBenchMLDSA65PKI(b)
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen: %v", err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, srvTLS)
	defer pqLn.Close()

	go func() {
		for {
			c, err := pqLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				tc := conn.(*tls.Conn)
				if err := tc.Handshake(); err != nil {
					return
				}
				r := bufio.NewReader(tc)
				w := bufio.NewWriter(tc)
				for {
					v, err := readRESPValue(r)
					if err != nil || v.kind != '*' || len(v.arr) == 0 {
						return
					}
					switch strings.ToUpper(v.arr[0].str) {
					case "PING":
						_, _ = w.WriteString("+PONG\r\n")
					default:
						_, _ = w.WriteString("+OK\r\n")
					}
					if err := w.Flush(); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	client := NewRESPClient("tls://"+pqLn.Addr().String(), "", "")
	client.TLSConfig = cliTLS
	ctx := context.Background()
	if err := client.Ping(ctx); err != nil {
		b.Fatalf("warmup Ping: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := client.Ping(ctx); err != nil {
			b.Fatalf("Ping: %v", err)
		}
	}
}

func BenchmarkHanzodZAPStorePurePQGet(b *testing.B) {
	srvTLS, cliTLS := generateBenchMLDSA65PKI(b)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		b.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()

	var mu sync.Mutex
	type rec struct {
		rev int64
		val []byte
	}
	kv := map[string]rec{}
	var rev int64

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				hs, err := zapReadLEFrame(conn)
				if err != nil {
					return
				}
				if _, ok := zapDecodeNodeIDHandshake(hs); !ok {
					return
				}
				if err := zapWriteLEFrame(conn, zapEncodeNodeIDHandshake("bench-hanzod")); err != nil {
					return
				}
				for {
					frame, err := zapReadLEFrame(conn)
					if err != nil {
						return
					}
					corrID, flag, inner, ok := zapUnwrapCorrelated(frame)
					if !ok || flag != zapReqFlagReq {
						return
					}
					op, pay, ok := zapDecodeRaw(inner)
					if !ok {
						return
					}
					var respOp uint16
					var respPay []byte
					mu.Lock()
					switch op {
					case zapOpLeaseGet:
						respOp = zapOpLeaseGetResp
						klen := int(binary.LittleEndian.Uint16(pay[0:2]))
						key := string(pay[2 : 2+klen])
						if r, ok := kv[key]; ok {
							respPay = encodeTestZAPLeaseResp(true, true, zapLeaseErrOK, r.rev, r.val, "")
						} else {
							respPay = encodeTestZAPLeaseResp(true, false, zapLeaseErrOK, 0, nil, "")
						}
					case zapOpLeaseCreate:
						respOp = zapOpLeaseCreateResp
						klen := int(binary.LittleEndian.Uint16(pay[0:2]))
						key := string(pay[2 : 2+klen])
						pos := 2 + klen
						slen := int(binary.LittleEndian.Uint16(pay[pos : pos+2]))
						pos += 2 + slen
						vlen := int(binary.LittleEndian.Uint32(pay[pos : pos+4]))
						pos += 4
						val := append([]byte(nil), pay[pos:pos+vlen]...)
						rev++
						kv[key] = rec{rev: rev, val: val}
						respPay = encodeTestZAPLeaseResp(true, true, zapLeaseErrOK, rev, val, "")
					case zapOpLeaseCAS:
						respOp = zapOpLeaseCASResp
						klen := int(binary.LittleEndian.Uint16(pay[0:2]))
						key := string(pay[2 : 2+klen])
						pos := 2 + klen
						expRev := int64(binary.LittleEndian.Uint64(pay[pos : pos+8]))
						pos += 8
						slen := int(binary.LittleEndian.Uint16(pay[pos : pos+2]))
						pos += 2 + slen
						vlen := int(binary.LittleEndian.Uint32(pay[pos : pos+4]))
						pos += 4
						val := append([]byte(nil), pay[pos:pos+vlen]...)
						cur, exists := kv[key]
						if !exists || cur.rev != expRev {
							respPay = encodeTestZAPLeaseResp(false, exists, zapLeaseErrConflict, cur.rev, cur.val, "conflict")
						} else {
							rev++
							kv[key] = rec{rev: rev, val: val}
							respPay = encodeTestZAPLeaseResp(true, true, zapLeaseErrOK, rev, val, "")
						}
					}
					mu.Unlock()
					out := zapWrapCorrelated(corrID, zapReqFlagResp, zapEncodeRaw(respOp, respPay))
					if err := zapWriteLEFrame(conn, out); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	st, err := NewHanzodZAPStore(HanzodZAPStoreConfig{
		Endpoints:  []string{"zap+pq://" + ln.Addr().String()},
		Service:    "kv",
		NodeID:     "kv-0",
		TLSConfig:  cliTLS,
		RequirePQ:  true,
		PurePQ:     true,
		RPCTimeout: 5 * time.Second,
	})
	if err != nil {
		b.Fatalf("NewHanzodZAPStore: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	key := CanonicalKVLeaseKey()
	wl := lease.WriterLease{
		Key:       key,
		Node:      "kv-0",
		Addr:      "kv-0.kv-headless:6379",
		Epoch:     1,
		TTLSec:    15,
		UpdatedAt: time.Now().UTC(),
		ExpiresAt: time.Now().Add(15 * time.Second).UTC(),
	}
	ok, _, err := st.Create(ctx, key, wl)
	if err != nil || !ok {
		b.Fatalf("seed Create: ok=%v err=%v", ok, err)
	}

	b.Run("Get", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			r, err := st.Get(ctx, key)
			if err != nil || !r.Exists {
				b.Fatalf("Get: %+v err=%v", r, err)
			}
		}
	})

	b.Run("CompareAndSwap", func(b *testing.B) {
		r0, err := st.Get(ctx, key)
		if err != nil || !r0.Exists {
			b.Fatalf("Get before CAS: %+v err=%v", r0, err)
		}
		curRev := r0.ModRev
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ok, r, err := st.CompareAndSwap(ctx, key, curRev, wl)
			if err != nil || !ok {
				b.Fatalf("CAS: ok=%v r=%+v err=%v", ok, r, err)
			}
			curRev = r.ModRev
		}
	})
}

func BenchmarkQuasarKeeperStore(b *testing.B) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var mu sync.Mutex
	nodes := map[string]*mockQKNode{"/": {version: 0}}
	var zxid int64

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				if _, err := readFrame(conn); err != nil {
					return
				}
				var hs bytes.Buffer
				writeInt32(&hs, 36)
				writeInt32(&hs, 0)
				writeInt32(&hs, 15000)
				writeInt64(&hs, 1)
				writeInt32(&hs, 16)
				hs.Write(make([]byte, 16))
				if _, err := conn.Write(hs.Bytes()); err != nil {
					return
				}
				for {
					frame, err := readFrame(conn)
					if err != nil || len(frame) < 8 {
						return
					}
					xid := int32(binary.BigEndian.Uint32(frame[0:4]))
					op := int32(binary.BigEndian.Uint32(frame[4:8]))
					body := frame[8:]
					var reply bytes.Buffer
					var errCode int32
					mu.Lock()
					zxid++
					curZxid := zxid
					switch op {
					case qkOpClose:
						mu.Unlock()
						return
					case qkOpGet:
						pBytes, _, err := readBytes(body)
						if err != nil {
							errCode = -8
						} else if n, ok := nodes[string(pBytes)]; !ok {
							errCode = qkErrNoNode
						} else {
							writeBytes(&reply, n.data)
							writeMockStat(&reply, n.version)
						}
					case qkOpCreate:
						pBytes, rest, _ := readBytes(body)
						data, _, _ := readBytes(rest)
						path := string(pBytes)
						if _, exists := nodes[path]; exists {
							errCode = qkErrNodeExists
						} else {
							cp := append([]byte(nil), data...)
							nodes[path] = &mockQKNode{data: cp, version: 0}
							writeString(&reply, path)
						}
					case qkOpSet:
						pBytes, rest, _ := readBytes(body)
						data, rest2, _ := readBytes(rest)
						wantVer := int32(binary.BigEndian.Uint32(rest2[0:4]))
						path := string(pBytes)
						n, ok := nodes[path]
						if !ok {
							errCode = qkErrNoNode
						} else if wantVer != -1 && n.version != wantVer {
							errCode = qkErrBadVersion
						} else {
							n.data = append([]byte(nil), data...)
							n.version++
							writeMockStat(&reply, n.version)
						}
					}
					mu.Unlock()
					var out bytes.Buffer
					writeInt32(&out, int32(16+reply.Len()))
					writeInt32(&out, xid)
					writeInt64(&out, curZxid)
					writeInt32(&out, errCode)
					out.Write(reply.Bytes())
					if _, err := conn.Write(out.Bytes()); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	store := NewQuasarKeeperStore([]string{ln.Addr().String()}, 15*time.Second)
	defer store.Close()

	ctx := context.Background()
	key := "/hanzo/ha/kv/master"
	wl := lease.WriterLease{
		Key:       key,
		Node:      "kv-0",
		Addr:      "kv-0.kv-headless:6379",
		Epoch:     1,
		TTLSec:    15,
		UpdatedAt: time.Now().UTC(),
		ExpiresAt: time.Now().Add(15 * time.Second).UTC(),
	}
	ok, _, err := store.Create(ctx, key, wl)
	if err != nil || !ok {
		b.Fatalf("seed Create: ok=%v err=%v", ok, err)
	}

	b.Run("Get", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			r, err := store.Get(ctx, key)
			if err != nil || !r.Exists {
				b.Fatalf("Get: %+v err=%v", r, err)
			}
		}
	})

	b.Run("CompareAndSwap", func(b *testing.B) {
		r0, err := store.Get(ctx, key)
		if err != nil || !r0.Exists {
			b.Fatalf("Get before CAS: %+v err=%v", r0, err)
		}
		curRev := r0.ModRev
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ok, r, err := store.CompareAndSwap(ctx, key, curRev, wl)
			if err != nil || !ok {
				b.Fatalf("CAS: ok=%v r=%+v err=%v", ok, r, err)
			}
			curRev = r.ModRev
		}
	})
}

func BenchmarkPQZAPGatewayConnSetupAndEcho(b *testing.B) {
	srvTLS, cliTLS := generateBenchMLDSA65PKI(b)

	// Echo backend
	beLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("listen backend: %v", err)
	}
	defer beLn.Close()
	go func() {
		for {
			c, err := beLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	gw, err := NewPQZAPGateway(PQZAPConfig{
		ListenAddr:      "127.0.0.1:0",
		BackendAddr:     beLn.Addr().String(),
		TLSConfig:       srvTLS,
		FenceWrites:     true,
		WriteAuthorized: func() bool { return true },
	})
	if err != nil {
		b.Fatalf("NewPQZAPGateway: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- gw.Serve(ctx) }()
	defer func() {
		cancel()
		_ = gw.Close()
		<-serveDone
	}()

	payload := bytes.Repeat([]byte("ZAP\x00bench-payload-0123456789abcdef"), 16)
	reply := make([]byte, len(payload))

	b.Run("NewConnPerOp", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			conn, err := tls.Dial("tcp", gw.Addr().String(), cliTLS)
			if err != nil {
				b.Fatalf("tls.Dial: %v", err)
			}
			if _, err := conn.Write(payload); err != nil {
				_ = conn.Close()
				b.Fatalf("Write: %v", err)
			}
			if _, err := io.ReadFull(conn, reply); err != nil {
				_ = conn.Close()
				b.Fatalf("ReadFull: %v", err)
			}
			_ = conn.Close()
		}
	})
}
