// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Licensed under the Apache License, Version 2.0.

package kv

import (
	"bufio"
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hanzokv/go/v9/internal/pool"
	"github.com/hanzokv/go/v9/internal/proto"
	"github.com/hanzokv/go/v9/maintnotifications"
)

// Native Pure-PQ mTLS 1.3 binary ZAP KV wire constants.
// Byte-for-byte compatible with hanzoai/node/daemon/src/ha/{kv_zap.rs,embedded_kv.rs}
// (ZAP v1 self-framed binary ZAP_MSG_KV_BIN = 302 on :9999).
const (
	ZAPKVHeaderSize     = 16
	ZAPKVRootSize       = 20
	ZAPKVVersion        = uint16(1)
	ZAPMsgKVBin         = uint16(302)
	ZAPKVMaxFrame       = 16 * 1024 * 1024
	ZAPKVMaxArgs        = 4096
	ZAPKVMaxCmdLen      = 64
	ZAPKVDefaultPort    = 9999
	zapKVDefaultPortStr = "9999"

	DefaultZAPTLSDir     = "/etc/hanzo/pq-zap-tls"
	DefaultZAPServerName = "hanzo-pq-zap.internal"

	zapReqDBOffset   = 0
	zapReqOpOffset   = 4
	zapReqArgsOffset = 12

	zapRespStatusOffset = 0
	zapRespBodyOffset   = 4

	zapMaxTLVDepth = 32
)

// Binary TLV value tags matching ZAP_VAL_* in hanzoai/node/daemon/src/ha/kv_zap.rs.
const (
	ZAPValNull   uint8 = 0x00
	ZAPValString uint8 = 0x01
	ZAPValInt64  uint8 = 0x02
	ZAPValError  uint8 = 0x03
	ZAPValArray  uint8 = 0x04
	ZAPValBool   uint8 = 0x05
	ZAPValDouble uint8 = 0x06
)

var (
	zapKVMagic = [4]byte{'Z', 'A', 'P', 0}

	// ErrPurePQRequired is returned fail-closed when a ZAP KV client or peer does
	// not satisfy strict Pure-PQ mTLS 1.3 (TLS 1.3 + ML-KEM-1024 + FIPS 204 ML-DSA-65/87).
	ErrPurePQRequired = errors.New("hanzokv: Pure-PQ mTLS 1.3 (ML-KEM-1024 + ML-DSA-65/87) required")

	// ErrZAPPubSubUnsupported is returned when Subscribe/PSubscribe/SSubscribe is
	// called on a ZAP 302 request/reply client.
	ErrZAPPubSubUnsupported = errors.New("hanzokv: pubsub subscribe is not supported over ZAP 302 transport")
)

// ZapKVValue represents a binary TLV reply value in ZAP_MSG_KV_BIN (302).
type ZapKVValue struct {
	Kind   uint8
	Bytes  []byte
	Int64  int64
	Err    string
	Array  []ZapKVValue
	Bool   bool
	Double float64
}

// EncodeTLV encodes v as binary TLV matching ZapKvValue::encode_tlv in kv_zap.rs.
func (v ZapKVValue) EncodeTLV() ([]byte, error) {
	var out []byte
	var err error
	out, err = v.appendTLV(out, 0)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (v ZapKVValue) appendTLV(out []byte, depth int) ([]byte, error) {
	if depth > zapMaxTLVDepth {
		return nil, errors.New("kv zap: TLV nesting depth exceeded")
	}
	switch v.Kind {
	case ZAPValNull:
		return append(out, ZAPValNull), nil
	case ZAPValString:
		if uint64(len(v.Bytes)) > math.MaxUint32 {
			return nil, errors.New("kv zap: TLV string too large")
		}
		out = append(out, ZAPValString)
		out = binary.LittleEndian.AppendUint32(out, uint32(len(v.Bytes)))
		return append(out, v.Bytes...), nil
	case ZAPValInt64:
		out = append(out, ZAPValInt64)
		return binary.LittleEndian.AppendUint64(out, uint64(v.Int64)), nil
	case ZAPValError:
		if uint64(len(v.Err)) > math.MaxUint32 {
			return nil, errors.New("kv zap: TLV error too large")
		}
		out = append(out, ZAPValError)
		out = binary.LittleEndian.AppendUint32(out, uint32(len(v.Err)))
		return append(out, v.Err...), nil
	case ZAPValArray:
		if uint64(len(v.Array)) > math.MaxUint32 {
			return nil, errors.New("kv zap: TLV array too large")
		}
		out = append(out, ZAPValArray)
		out = binary.LittleEndian.AppendUint32(out, uint32(len(v.Array)))
		var err error
		for _, elem := range v.Array {
			out, err = elem.appendTLV(out, depth+1)
			if err != nil {
				return nil, err
			}
		}
		return out, nil
	case ZAPValBool:
		b := byte(0)
		if v.Bool {
			b = 1
		}
		return append(out, ZAPValBool, b), nil
	case ZAPValDouble:
		out = append(out, ZAPValDouble)
		return binary.LittleEndian.AppendUint64(out, math.Float64bits(v.Double)), nil
	default:
		return nil, fmt.Errorf("kv zap: unknown TLV kind 0x%02x", v.Kind)
	}
}

// DecodeZapKVTLV decodes a binary TLV payload emitted by hanzod / zap_module.
func DecodeZapKVTLV(data []byte) (ZapKVValue, error) {
	if len(data) == 0 {
		return ZapKVValue{Kind: ZAPValNull}, nil
	}
	val, rest, err := decodeZapKVTLVDepth(data, 0)
	if err != nil {
		return ZapKVValue{}, err
	}
	if len(rest) != 0 {
		return ZapKVValue{}, fmt.Errorf("kv zap: trailing %d bytes in TLV reply", len(rest))
	}
	return val, nil
}

func decodeZapKVTLVDepth(data []byte, depth int) (ZapKVValue, []byte, error) {
	if depth > zapMaxTLVDepth {
		return ZapKVValue{}, nil, errors.New("kv zap: TLV nesting depth exceeded")
	}
	if len(data) == 0 {
		return ZapKVValue{}, nil, errors.New("kv zap: truncated TLV tag")
	}
	tag := data[0]
	rest := data[1:]
	switch tag {
	case ZAPValNull:
		return ZapKVValue{Kind: ZAPValNull}, rest, nil
	case ZAPValString, ZAPValError:
		if len(rest) < 4 {
			return ZapKVValue{}, nil, errors.New("kv zap: truncated TLV string length")
		}
		n32 := binary.LittleEndian.Uint32(rest[:4])
		rest = rest[4:]
		if uint64(n32) > uint64(len(rest)) {
			return ZapKVValue{}, nil, fmt.Errorf("kv zap: truncated TLV string payload (%d > %d)", n32, len(rest))
		}
		n := int(n32)
		payload := rest[:n]
		tail := rest[n:]
		if tag == ZAPValString {
			cp := make([]byte, n)
			copy(cp, payload)
			return ZapKVValue{Kind: ZAPValString, Bytes: cp}, tail, nil
		}
		return ZapKVValue{Kind: ZAPValError, Err: string(payload)}, tail, nil
	case ZAPValInt64:
		if len(rest) < 8 {
			return ZapKVValue{}, nil, errors.New("kv zap: truncated TLV int64")
		}
		v := int64(binary.LittleEndian.Uint64(rest[:8]))
		return ZapKVValue{Kind: ZAPValInt64, Int64: v}, rest[8:], nil
	case ZAPValBool:
		if len(rest) < 1 {
			return ZapKVValue{}, nil, errors.New("kv zap: truncated TLV bool")
		}
		return ZapKVValue{Kind: ZAPValBool, Bool: rest[0] != 0}, rest[1:], nil
	case ZAPValDouble:
		if len(rest) < 8 {
			return ZapKVValue{}, nil, errors.New("kv zap: truncated TLV double")
		}
		d := math.Float64frombits(binary.LittleEndian.Uint64(rest[:8]))
		return ZapKVValue{Kind: ZAPValDouble, Double: d}, rest[8:], nil
	case ZAPValArray:
		if len(rest) < 4 {
			return ZapKVValue{}, nil, errors.New("kv zap: truncated TLV array length")
		}
		count32 := binary.LittleEndian.Uint32(rest[:4])
		cur := rest[4:]
		if uint64(count32) > uint64(len(cur)) {
			return ZapKVValue{}, nil, fmt.Errorf("kv zap: invalid TLV array count %d", count32)
		}
		count := int(count32)
		items := make([]ZapKVValue, count)
		var err error
		for i := 0; i < count; i++ {
			items[i], cur, err = decodeZapKVTLVDepth(cur, depth+1)
			if err != nil {
				return ZapKVValue{}, nil, err
			}
		}
		return ZapKVValue{Kind: ZAPValArray, Array: items}, cur, nil
	default:
		return ZapKVValue{}, nil, fmt.Errorf("kv zap: unknown TLV tag 0x%02x", tag)
	}
}

// encodeZapBinaryArgv encodes binary argv: u32 argc LE + argc * (u32 len LE + raw bytes).
func encodeZapBinaryArgv(args [][]byte) ([]byte, error) {
	if len(args) == 0 {
		return nil, nil
	}
	if len(args) > ZAPKVMaxArgs {
		return nil, fmt.Errorf("kv zap: too many args (%d > %d)", len(args), ZAPKVMaxArgs)
	}
	total := 4
	for _, a := range args {
		if len(a) > ZAPKVMaxFrame {
			return nil, errors.New("kv zap: arg too large")
		}
		total += 4 + len(a)
		if total > ZAPKVMaxFrame {
			return nil, errors.New("kv zap: args exceed max frame size")
		}
	}
	out := make([]byte, 0, total)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(args)))
	for _, a := range args {
		out = binary.LittleEndian.AppendUint32(out, uint32(len(a)))
		out = append(out, a...)
	}
	return out, nil
}

// decodeZapBinaryArgv decodes binary argv into owned byte slices.
func decodeZapBinaryArgv(buf []byte) ([][]byte, error) {
	if len(buf) == 0 {
		return nil, nil
	}
	if len(buf) < 4 {
		return nil, errors.New("kv zap: truncated binary argv")
	}
	argc32 := binary.LittleEndian.Uint32(buf[:4])
	if uint64(argc32) > ZAPKVMaxArgs {
		return nil, fmt.Errorf("kv zap: too many args (%d > %d)", argc32, ZAPKVMaxArgs)
	}
	argc := int(argc32)
	off := 4
	out := make([][]byte, 0, argc)
	for i := 0; i < argc; i++ {
		if off+4 > len(buf) {
			return nil, errors.New("kv zap: truncated arg length")
		}
		alen32 := binary.LittleEndian.Uint32(buf[off : off+4])
		off += 4
		if uint64(alen32) > uint64(len(buf)-off) {
			return nil, errors.New("kv zap: truncated arg bytes")
		}
		alen := int(alen32)
		arg := make([]byte, alen)
		copy(arg, buf[off:off+alen])
		out = append(out, arg)
		off += alen
	}
	if off != len(buf) {
		return nil, fmt.Errorf("kv zap: trailing %d bytes in binary argv", len(buf)-off)
	}
	return out, nil
}

// EncodeZapKVRequest encodes a pure binary ZAP v1 KV request frame (ZAP_MSG_KV_BIN = 302)
// matching encode_kv_request in hanzoai/node/daemon/src/ha/kv_zap.rs byte-for-byte.
func EncodeZapKVRequest(db uint32, op string, args [][]byte) ([]byte, error) {
	if len(op) == 0 || len(op) > ZAPKVMaxCmdLen {
		return nil, fmt.Errorf("kv zap: invalid command opcode length %d", len(op))
	}
	for i := 0; i < len(op); i++ {
		ch := op[i]
		if ch < 0x21 || ch > 0x7E || ch == '/' || ch == '{' {
			return nil, errors.New("kv zap: invalid command opcode characters")
		}
	}
	argsBlob, err := encodeZapBinaryArgv(args)
	if err != nil {
		return nil, err
	}
	rootOff := ZAPKVHeaderSize
	opOff := rootOff + ZAPKVRootSize
	argsOff := opOff + len(op)
	raw := argsOff + len(argsBlob)
	total := (raw + 7) &^ 7
	if total > ZAPKVMaxFrame {
		return nil, fmt.Errorf("kv zap: request frame too large (%d > %d)", total, ZAPKVMaxFrame)
	}

	buf := make([]byte, total)
	copy(buf[0:4], zapKVMagic[:])
	binary.LittleEndian.PutUint16(buf[4:6], ZAPKVVersion)
	binary.LittleEndian.PutUint16(buf[6:8], ZAPMsgKVBin)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(rootOff))
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))

	binary.LittleEndian.PutUint32(buf[rootOff+zapReqDBOffset:rootOff+zapReqDBOffset+4], db)

	opPos := rootOff + zapReqOpOffset
	opRel := int32(opOff - opPos)
	binary.LittleEndian.PutUint32(buf[opPos:opPos+4], uint32(opRel))
	binary.LittleEndian.PutUint32(buf[opPos+4:opPos+8], uint32(len(op)))
	copy(buf[opOff:opOff+len(op)], op)

	if len(argsBlob) > 0 {
		argsPos := rootOff + zapReqArgsOffset
		argsRel := int32(argsOff - argsPos)
		binary.LittleEndian.PutUint32(buf[argsPos:argsPos+4], uint32(argsRel))
		binary.LittleEndian.PutUint32(buf[argsPos+4:argsPos+8], uint32(len(argsBlob)))
		copy(buf[argsOff:argsOff+len(argsBlob)], argsBlob)
	}

	return buf, nil
}

func parseZapKVFrameHeader(hdr []byte) (msgType uint16, rootOff int, total int, err error) {
	if len(hdr) < ZAPKVHeaderSize {
		return 0, 0, 0, errors.New("kv zap: truncated header")
	}
	if !bytes.Equal(hdr[0:4], zapKVMagic[:]) {
		return 0, 0, 0, errors.New("kv zap: invalid magic")
	}
	ver := binary.LittleEndian.Uint16(hdr[4:6])
	if ver != ZAPKVVersion {
		return 0, 0, 0, fmt.Errorf("kv zap: unsupported version %d", ver)
	}
	msgType = binary.LittleEndian.Uint16(hdr[6:8])
	rootOff32 := binary.LittleEndian.Uint32(hdr[8:12])
	total32 := binary.LittleEndian.Uint32(hdr[12:16])
	if total32 < ZAPKVHeaderSize+ZAPKVRootSize || total32 > ZAPKVMaxFrame {
		return 0, 0, 0, fmt.Errorf("kv zap: invalid frame size %d", total32)
	}
	if rootOff32 < ZAPKVHeaderSize || rootOff32 > total32-ZAPKVRootSize {
		return 0, 0, 0, fmt.Errorf("kv zap: malformed root offset (root=%d, size=%d)", rootOff32, total32)
	}
	return msgType, int(rootOff32), int(total32), nil
}

func readZapKVSlice(frame []byte, total, objOff, fieldOff int) ([]byte, bool, error) {
	pos := objOff + fieldOff
	if pos+8 > total {
		return nil, false, errors.New("kv zap: slice header out of bounds")
	}
	rel := int32(binary.LittleEndian.Uint32(frame[pos : pos+4]))
	slen32 := binary.LittleEndian.Uint32(frame[pos+4 : pos+8])
	if rel == 0 || slen32 == 0 {
		return nil, false, nil
	}
	abs := int64(pos) + int64(rel)
	if abs < 0 || abs > int64(total) || uint64(slen32) > uint64(total-int(abs)) {
		return nil, false, fmt.Errorf("kv zap: slice out of bounds (abs=%d, len=%d, total=%d)", abs, slen32, total)
	}
	return frame[int(abs) : int(abs)+int(slen32)], true, nil
}

// DecodeZapKVRequest decodes a pure binary ZAP v1 KV request frame (ZAP_MSG_KV_BIN = 302).
func DecodeZapKVRequest(frame []byte) (db uint32, op string, args [][]byte, err error) {
	msgType, rootOff, total, err := parseZapKVFrameHeader(frame)
	if err != nil {
		return 0, "", nil, err
	}
	if total > len(frame) {
		return 0, "", nil, fmt.Errorf("kv zap: truncated frame (%d < %d)", len(frame), total)
	}
	if msgType != ZAPMsgKVBin {
		return 0, "", nil, fmt.Errorf("kv zap: unsupported request msg_type %d (want %d)", msgType, ZAPMsgKVBin)
	}
	db = binary.LittleEndian.Uint32(frame[rootOff+zapReqDBOffset : rootOff+zapReqDBOffset+4])
	opBytes, ok, err := readZapKVSlice(frame, total, rootOff, zapReqOpOffset)
	if err != nil {
		return 0, "", nil, err
	}
	if !ok {
		return 0, "", nil, errors.New("kv zap: missing command opcode")
	}
	if !utf8.Valid(opBytes) {
		return 0, "", nil, errors.New("kv zap: non-utf8 command opcode")
	}
	op = string(opBytes)
	blob, hasArgs, err := readZapKVSlice(frame, total, rootOff, zapReqArgsOffset)
	if err != nil {
		return 0, "", nil, err
	}
	if hasArgs {
		args, err = decodeZapBinaryArgv(blob)
		if err != nil {
			return 0, "", nil, err
		}
	}
	return db, op, args, nil
}

// EncodeZapKVResponse encodes a pure binary ZAP v1 KV response frame (ZAP_MSG_KV_BIN = 302).
func EncodeZapKVResponse(status uint32, val ZapKVValue) ([]byte, error) {
	body, err := val.EncodeTLV()
	if err != nil {
		return nil, err
	}
	rootOff := ZAPKVHeaderSize
	raw := rootOff + ZAPKVRootSize + len(body)
	total := (raw + 7) &^ 7
	if total > ZAPKVMaxFrame {
		return nil, fmt.Errorf("kv zap: response frame too large (%d > %d)", total, ZAPKVMaxFrame)
	}

	buf := make([]byte, total)
	copy(buf[0:4], zapKVMagic[:])
	binary.LittleEndian.PutUint16(buf[4:6], ZAPKVVersion)
	binary.LittleEndian.PutUint16(buf[6:8], ZAPMsgKVBin)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(rootOff))
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))

	binary.LittleEndian.PutUint32(buf[rootOff+zapRespStatusOffset:rootOff+zapRespStatusOffset+4], status)
	if len(body) > 0 {
		pos := rootOff + zapRespBodyOffset
		rel := int32(ZAPKVRootSize - zapRespBodyOffset)
		binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(rel))
		binary.LittleEndian.PutUint32(buf[pos+4:pos+8], uint32(len(body)))
		copy(buf[rootOff+ZAPKVRootSize:rootOff+ZAPKVRootSize+len(body)], body)
	}
	return buf, nil
}

// DecodeZapKVResponse decodes a pure binary ZAP v1 KV response frame (ZAP_MSG_KV_BIN = 302).
func DecodeZapKVResponse(frame []byte) (status uint32, val ZapKVValue, err error) {
	msgType, rootOff, total, err := parseZapKVFrameHeader(frame)
	if err != nil {
		return 0, ZapKVValue{}, err
	}
	if total > len(frame) {
		return 0, ZapKVValue{}, fmt.Errorf("kv zap: truncated frame (%d < %d)", len(frame), total)
	}
	if msgType != ZAPMsgKVBin {
		return 0, ZapKVValue{}, fmt.Errorf("kv zap: unsupported response msg_type %d (want %d)", msgType, ZAPMsgKVBin)
	}
	status = binary.LittleEndian.Uint32(frame[rootOff+zapRespStatusOffset : rootOff+zapRespStatusOffset+4])
	body, ok, err := readZapKVSlice(frame, total, rootOff, zapRespBodyOffset)
	if err != nil {
		return 0, ZapKVValue{}, err
	}
	if !ok {
		return status, ZapKVValue{Kind: ZAPValNull}, nil
	}
	val, err = DecodeZapKVTLV(body)
	if err != nil {
		return 0, ZapKVValue{}, err
	}
	return status, val, nil
}

// ReadZapKVFrame reads one bounded self-framed ZAP v1 KV frame (ZAP_MSG_KV_BIN = 302)
// directly from r, matching read_kv_frame in hanzoai/node/daemon/src/ha/kv_zap.rs.
func ReadZapKVFrame(r io.Reader) ([]byte, error) {
	var hdr [ZAPKVHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	msgType, _, total, err := parseZapKVFrameHeader(hdr[:])
	if err != nil {
		return nil, err
	}
	if msgType != ZAPMsgKVBin {
		return nil, fmt.Errorf("kv zap: unsupported msg_type %d (want %d)", msgType, ZAPMsgKVBin)
	}
	frame := make([]byte, total)
	copy(frame[:ZAPKVHeaderSize], hdr[:])
	if total > ZAPKVHeaderSize {
		if _, err := io.ReadFull(r, frame[ZAPKVHeaderSize:]); err != nil {
			return nil, err
		}
	}
	return frame, nil
}

// WriteZapKVFrame writes one self-framed ZAP v1 KV frame to w.
func WriteZapKVFrame(w io.Writer, frame []byte) error {
	if len(frame) < ZAPKVHeaderSize+ZAPKVRootSize || len(frame) > ZAPKVMaxFrame {
		return fmt.Errorf("kv zap: invalid outbound frame length %d", len(frame))
	}
	_, err := w.Write(frame)
	return err
}

// ── Fail-Closed Pure-PQ mTLS 1.3 Configuration ───────────────────────────────

// LoadPurePQZAPTLSConfig loads a fail-closed Pure-PQ mTLS 1.3 (ML-KEM-1024 +
// FIPS 204 ML-DSA-65/87) client TLS configuration from tlsDir ({ca.crt, tls.crt, tls.key}).
func LoadPurePQZAPTLSConfig(tlsDir, serverName string) (*tls.Config, error) {
	if strings.TrimSpace(tlsDir) == "" {
		tlsDir = resolveZAPTLSDir("")
	}
	if strings.TrimSpace(serverName) == "" {
		serverName = resolveZAPServerName("")
	}

	caPath := filepath.Join(tlsDir, "ca.crt")
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("%w: read ca.crt: %w", ErrPurePQRequired, err)
	}
	cert, err := tls.LoadX509KeyPair(
		filepath.Join(tlsDir, "tls.crt"),
		filepath.Join(tlsDir, "tls.key"),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: load Pure-PQ client cert/key: %w", ErrPurePQRequired, err)
	}
	if err := verifyPurePQTLSCert(cert); err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("%w: no valid CA certificates in %s", ErrPurePQRequired, caPath)
	}
	return BuildPurePQZAPTLSConfig(cert, roots, serverName), nil
}

// BuildPurePQZAPTLSConfig constructs a fail-closed Pure-PQ mTLS 1.3 client TLS config
// with TLS 1.3 session ticket resumption enabled via a shared LRU cache while
// preserving full-chain PeerCertificates/VerifiedChains verification on every handshake.
func BuildPurePQZAPTLSConfig(cert tls.Certificate, roots *x509.CertPool, serverName string) *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: false,
		ClientSessionCache:     tls.NewLRUClientSessionCache(64),
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		Certificates:           []tls.Certificate{cert},
		RootCAs:                roots,
		ServerName:             serverName,
		VerifyConnection:       verifyPurePQConnectionState,
	}
}

func verifyPurePQConnectionState(cs tls.ConnectionState) error {
	if cs.Version != tls.VersionTLS13 {
		return fmt.Errorf("%w: negotiated TLS 0x%x", ErrPurePQRequired, cs.Version)
	}
	if cs.CurveID != tls.MLKEM1024 {
		return fmt.Errorf("%w: negotiated group %v", ErrPurePQRequired, cs.CurveID)
	}
	if len(cs.PeerCertificates) == 0 {
		return fmt.Errorf("%w: peer presented no certificates", ErrPurePQRequired)
	}
	for _, cert := range cs.PeerCertificates {
		if err := verifyPurePQLeaf(cert); err != nil {
			return err
		}
	}
	for _, chain := range cs.VerifiedChains {
		allPQ := len(chain) > 0
		for _, cert := range chain {
			if err := verifyPurePQLeaf(cert); err != nil {
				allPQ = false
				break
			}
		}
		if allPQ {
			return nil
		}
	}
	if len(cs.VerifiedChains) > 0 {
		return fmt.Errorf("%w: no Pure-PQ ML-DSA verified certificate chain", ErrPurePQRequired)
	}
	return nil
}

func verifyPurePQTLSCert(cert tls.Certificate) error {
	if cert.Leaf != nil {
		return verifyPurePQLeaf(cert.Leaf)
	}
	if len(cert.Certificate) == 0 {
		return fmt.Errorf("%w: empty client certificate chain", ErrPurePQRequired)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return fmt.Errorf("%w: parse client leaf certificate: %w", ErrPurePQRequired, err)
	}
	return verifyPurePQLeaf(leaf)
}

func verifyPurePQLeaf(cert *x509.Certificate) error {
	if cert == nil {
		return fmt.Errorf("%w: nil certificate", ErrPurePQRequired)
	}
	if cert.PublicKeyAlgorithm != x509.MLDSA {
		return fmt.Errorf("%w: certificate key algorithm %s", ErrPurePQRequired, cert.PublicKeyAlgorithm)
	}
	pub, ok := cert.PublicKey.(*mldsa.PublicKey)
	if !ok || pub == nil || (pub.Parameters() != mldsa.MLDSA65() && pub.Parameters() != mldsa.MLDSA87()) {
		return fmt.Errorf("%w: unsupported ML-DSA parameters", ErrPurePQRequired)
	}
	return nil
}

// validateAndHardenPurePQTLSConfig validates a caller-supplied tls.Config and
// rejects any classical/insecure configuration fail-closed.
func validateAndHardenPurePQTLSConfig(cfg *tls.Config, defaultServerName string) (*tls.Config, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil TLS config", ErrPurePQRequired)
	}
	if cfg.InsecureSkipVerify {
		return nil, fmt.Errorf("%w: InsecureSkipVerify is prohibited", ErrPurePQRequired)
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		return nil, fmt.Errorf("%w: MinVersion must be TLS 1.3 (got 0x%x)", ErrPurePQRequired, cfg.MinVersion)
	}
	if cfg.MaxVersion != 0 && cfg.MaxVersion != tls.VersionTLS13 {
		return nil, fmt.Errorf("%w: MaxVersion must be TLS 1.3 (got 0x%x)", ErrPurePQRequired, cfg.MaxVersion)
	}
	if len(cfg.CurvePreferences) == 0 {
		return nil, fmt.Errorf("%w: CurvePreferences must pin MLKEM1024", ErrPurePQRequired)
	}
	for _, curve := range cfg.CurvePreferences {
		if curve != tls.MLKEM1024 {
			return nil, fmt.Errorf("%w: non-PQ curve %v in CurvePreferences", ErrPurePQRequired, curve)
		}
	}
	if len(cfg.Certificates) == 0 && cfg.GetClientCertificate == nil {
		return nil, fmt.Errorf("%w: mTLS client certificate is required", ErrPurePQRequired)
	}
	for _, cert := range cfg.Certificates {
		if err := verifyPurePQTLSCert(cert); err != nil {
			return nil, err
		}
	}
	if cfg.RootCAs == nil {
		return nil, fmt.Errorf("%w: RootCAs must be explicitly configured", ErrPurePQRequired)
	}

	cloned := cfg.Clone()
	cloned.MinVersion = tls.VersionTLS13
	cloned.MaxVersion = tls.VersionTLS13
	cloned.SessionTicketsDisabled = false
	if cloned.ClientSessionCache == nil {
		cloned.ClientSessionCache = tls.NewLRUClientSessionCache(64)
	}
	cloned.NextProtos = nil
	if cloned.ServerName == "" {
		cloned.ServerName = resolveZAPServerName(defaultServerName)
	}
	if origGetCert := cloned.GetClientCertificate; origGetCert != nil {
		cloned.GetClientCertificate = func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := origGetCert(info)
			if err != nil {
				return nil, err
			}
			if cert == nil {
				return nil, fmt.Errorf("%w: nil dynamic client certificate", ErrPurePQRequired)
			}
			if err := verifyPurePQTLSCert(*cert); err != nil {
				return nil, err
			}
			return cert, nil
		}
	}
	origVerify := cloned.VerifyConnection
	cloned.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := verifyPurePQConnectionState(cs); err != nil {
			return err
		}
		if origVerify != nil {
			return origVerify(cs)
		}
		return nil
	}
	return cloned, nil
}

// ── URL & Options Integration ────────────────────────────────────────────────

func isZAPScheme(scheme string) bool {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "zap", "zap+pq", "zap+purepq":
		return true
	default:
		return false
	}
}

func isClusterLocalHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return h == "svc.cluster.local" || strings.HasSuffix(h, ".svc.cluster.local")
}

func isZAPAddrURL(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(s, "zap://") ||
		strings.HasPrefix(s, "zap+pq://") ||
		strings.HasPrefix(s, "zap+purepq://") ||
		strings.HasPrefix(s, "zap+plain://") ||
		strings.HasPrefix(s, "zap+insecure://") ||
		strings.HasPrefix(s, "zap+tls://") ||
		strings.HasPrefix(s, "unix://")
}

func resolveZAPTLSDir(explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if v := strings.TrimSpace(os.Getenv("ZAP_TLS_DIR")); v != "" {
		return v
	}
	return DefaultZAPTLSDir
}

func resolveZAPServerName(explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if v := strings.TrimSpace(os.Getenv("ZAP_TLS_SERVER_NAME")); v != "" {
		return v
	}
	return DefaultZAPServerName
}

func getZAPHostPortWithDefaults(u *url.URL) (string, string) {
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		host = u.Host
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	if host == "" {
		host = "localhost"
	}
	if port == "" {
		port = zapKVDefaultPortStr
	}
	return host, port
}

func setupZAPConn(u *url.URL) (*Options, error) {
	if u.Host == "" && strings.HasPrefix(u.Path, "/") {
		return setupUnixConn(u)
	}

	o := &Options{
		Network: "tcp",
		UseZAP:  true,
	}

	o.Username, o.Password = getUserPassword(u)
	h, p := getZAPHostPortWithDefaults(u)
	if isClusterLocalHost(h) {
		return nil, fmt.Errorf("%w: cluster-local host %q is prohibited (use <host>.zt:9999 or local UDS)", ErrPurePQRequired, h)
	}
	o.Addr = net.JoinHostPort(h, p)

	f := strings.FieldsFunc(u.Path, func(r rune) bool {
		return r == '/'
	})
	switch len(f) {
	case 0:
		o.DB = 0
	case 1:
		db, err := strconv.Atoi(f[0])
		if err != nil || db < 0 {
			return nil, fmt.Errorf("kv: invalid database number: %q", f[0])
		}
		o.DB = db
	default:
		return nil, fmt.Errorf("kv: invalid URL path: %s", u.Path)
	}

	// Extract ZAP-specific query parameters before delegating standard options to setupConnParams.
	rawQ := u.Query()
	tlsDir := ""
	if vs := rawQ["tls_dir"]; len(vs) > 0 {
		tlsDir = vs[len(vs)-1]
		rawQ.Del("tls_dir")
	}
	serverName := ""
	if vs := rawQ["server_name"]; len(vs) > 0 {
		serverName = vs[len(vs)-1]
		rawQ.Del("server_name")
	}
	if vs := rawQ["skip_verify"]; len(vs) > 0 {
		for _, v := range vs {
			sv := strings.TrimSpace(strings.ToLower(v))
			if sv != "" && sv != "false" && sv != "0" {
				return nil, fmt.Errorf("%w: skip_verify=%q is prohibited on ZAP URLs", ErrPurePQRequired, v)
			}
		}
		rawQ.Del("skip_verify")
	}

	uCopy := *u
	uCopy.RawQuery = rawQ.Encode()
	o, err := setupConnParams(&uCopy, o)
	if err != nil {
		return nil, err
	}

	o.ZAPTLSDir = resolveZAPTLSDir(tlsDir)
	o.ZAPServerName = resolveZAPServerName(serverName)

	// Eagerly load Pure-PQ mTLS 1.3 credentials when present on disk; if the cert
	// files do not exist yet, defer fail-closed loading to dial time so callers
	// may inspect Options or attach an explicit Pure-PQ TLSConfig.
	if tlsCfg, loadErr := LoadPurePQZAPTLSConfig(o.ZAPTLSDir, o.ZAPServerName); loadErr == nil {
		o.TLSConfig = tlsCfg
	} else if !errors.Is(loadErr, os.ErrNotExist) {
		return nil, loadErr
	}

	return o, nil
}

// initZAP activates Pure-PQ binary ZAP transport when Options.Addr carries a
// zap://, zap+pq://, or zap+purepq:// URL, or when Options.Network names a ZAP
// scheme, or when Options.UseZAP is already set.
func (opt *Options) initZAP() {
	if isZAPScheme(opt.Network) {
		opt.UseZAP = true
		opt.Network = "tcp"
	}

	if isZAPAddrURL(opt.Addr) {
		opt.UseZAP = true
		parsed, err := ParseURL(opt.Addr)
		if err != nil {
			opt.zapInitErr = err
			return
		}
		opt.Addr = parsed.Addr
		opt.Network = parsed.Network
		if opt.Username == "" {
			opt.Username = parsed.Username
		}
		if opt.Password == "" {
			opt.Password = parsed.Password
		}
		if opt.DB == 0 && parsed.DB != 0 {
			opt.DB = parsed.DB
		}
		if opt.ZAPTLSDir == "" {
			opt.ZAPTLSDir = parsed.ZAPTLSDir
		}
		if opt.ZAPServerName == "" {
			opt.ZAPServerName = parsed.ZAPServerName
		}
		if opt.TLSConfig == nil && parsed.TLSConfig != nil {
			opt.TLSConfig = parsed.TLSConfig
		}
		if opt.DialTimeout == 0 && parsed.DialTimeout != 0 {
			opt.DialTimeout = parsed.DialTimeout
		}
		if opt.ReadTimeout == 0 && parsed.ReadTimeout != 0 {
			opt.ReadTimeout = parsed.ReadTimeout
		}
		if opt.WriteTimeout == 0 && parsed.WriteTimeout != 0 {
			opt.WriteTimeout = parsed.WriteTimeout
		}
		if opt.PoolSize == 0 && parsed.PoolSize != 0 {
			opt.PoolSize = parsed.PoolSize
		}
		if opt.MaxRetries == 0 && parsed.MaxRetries != 0 {
			opt.MaxRetries = parsed.MaxRetries
		}
	}

	if !opt.UseZAP {
		return
	}

	if opt.Network == "unix" || (opt.Network == "" && strings.HasPrefix(opt.Addr, "/")) {
		opt.Network = "unix"
	} else {
		if opt.Addr != "" {
			host, _, err := net.SplitHostPort(opt.Addr)
			if err != nil {
				host = opt.Addr
			}
			host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
			if isClusterLocalHost(host) {
				opt.zapInitErr = fmt.Errorf("%w: cluster-local host %q is prohibited (use <host>.zt:9999 or local UDS)", ErrPurePQRequired, host)
				return
			}
		}
		opt.ZAPTLSDir = resolveZAPTLSDir(opt.ZAPTLSDir)
		opt.ZAPServerName = resolveZAPServerName(opt.ZAPServerName)
	}
	if opt.MaintNotificationsConfig == nil {
		opt.MaintNotificationsConfig = &maintnotifications.Config{
			Mode: maintnotifications.ModeDisabled,
		}
	} else {
		opt.MaintNotificationsConfig.Mode = maintnotifications.ModeDisabled
	}
}

// ── Pooled Pure-PQ ZAP Connection Manager ────────────────────────────────────

type zapConn struct {
	netConn   net.Conn
	rd        *bufio.Reader
	wr        *bufio.Writer
	createdAt time.Time
	usedAt    time.Time
}

func (zc *zapConn) close() {
	if zc != nil && zc.netConn != nil {
		_ = zc.netConn.Close()
	}
}

func (zc *zapConn) isExpired(now time.Time, maxIdle, maxLife time.Duration) bool {
	if maxIdle > 0 && now.Sub(zc.usedAt) > maxIdle {
		return true
	}
	if maxLife > 0 && now.Sub(zc.createdAt) > maxLife {
		return true
	}
	return false
}

type zapConnPool struct {
	opt     *Options
	maxIdle int

	mu     sync.Mutex
	closed bool
	idle   []*zapConn

	tlsMu  sync.Mutex
	tlsCfg *tls.Config
}

func newZapConnPool(opt *Options) *zapConnPool {
	maxIdle := opt.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = opt.PoolSize
	}
	if maxIdle <= 0 {
		maxIdle = 16
	}
	return &zapConnPool{
		opt:     opt,
		maxIdle: maxIdle,
	}
}

func (p *zapConnPool) resolveTLSConfig() (*tls.Config, error) {
	p.tlsMu.Lock()
	defer p.tlsMu.Unlock()

	if p.tlsCfg != nil {
		return p.tlsCfg, nil
	}
	var (
		cfg *tls.Config
		err error
	)
	if p.opt.TLSConfig != nil {
		cfg, err = validateAndHardenPurePQTLSConfig(p.opt.TLSConfig, p.opt.ZAPServerName)
	} else {
		cfg, err = LoadPurePQZAPTLSConfig(p.opt.ZAPTLSDir, p.opt.ZAPServerName)
	}
	if err != nil {
		return nil, err
	}
	p.tlsCfg = cfg
	return cfg, nil
}

func (p *zapConnPool) get(ctx context.Context) (*zapConn, bool, error) {
	if p.opt.zapInitErr != nil {
		return nil, false, p.opt.zapInitErr
	}
	now := time.Now()

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, false, pool.ErrClosed
	}
	for len(p.idle) > 0 {
		n := len(p.idle) - 1
		zc := p.idle[n]
		p.idle[n] = nil
		p.idle = p.idle[:n]
		if zc.isExpired(now, p.opt.ConnMaxIdleTime, p.opt.ConnMaxLifetime) {
			zc.close()
			continue
		}
		p.mu.Unlock()
		return zc, true, nil
	}
	p.mu.Unlock()

	zc, err := p.dial(ctx)
	if err != nil {
		return nil, false, err
	}
	return zc, false, nil
}

func (p *zapConnPool) put(zc *zapConn) {
	if zc == nil {
		return
	}
	now := time.Now()
	zc.usedAt = now

	p.mu.Lock()
	if p.closed || len(p.idle) >= p.maxIdle || zc.isExpired(now, p.opt.ConnMaxIdleTime, p.opt.ConnMaxLifetime) {
		p.mu.Unlock()
		zc.close()
		return
	}
	p.idle = append(p.idle, zc)
	p.mu.Unlock()
}

func (p *zapConnPool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	conns := p.idle
	p.idle = nil
	p.mu.Unlock()

	for _, zc := range conns {
		zc.close()
	}
	return nil
}

func (p *zapConnPool) credentials(ctx context.Context) (string, string, error) {
	if p.opt.CredentialsProviderContext != nil {
		return p.opt.CredentialsProviderContext(ctx)
	}
	if p.opt.CredentialsProvider != nil {
		u, pw := p.opt.CredentialsProvider()
		return u, pw, nil
	}
	return p.opt.Username, p.opt.Password, nil
}

func (p *zapConnPool) dial(ctx context.Context) (*zapConn, error) {
	dialTimeout := p.opt.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 5 * time.Second
	}
	dialCtx := ctx
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); !ok {
		dialCtx, cancel = context.WithTimeout(ctx, dialTimeout)
		defer cancel()
	}

	var (
		conn net.Conn
		err  error
	)
	if p.opt.Network == "unix" {
		if p.opt.Dialer != nil {
			conn, err = p.opt.Dialer(dialCtx, "unix", p.opt.Addr)
		} else {
			netDialer := &net.Dialer{Timeout: dialTimeout}
			conn, err = netDialer.DialContext(dialCtx, "unix", p.opt.Addr)
		}
		if err != nil {
			return nil, err
		}
	} else {
		tlsCfg, err := p.resolveTLSConfig()
		if err != nil {
			return nil, err
		}
		var rawConn net.Conn
		if p.opt.Dialer != nil {
			rawConn, err = p.opt.Dialer(dialCtx, "tcp", p.opt.Addr)
		} else {
			netDialer := &net.Dialer{
				Timeout:   dialTimeout,
				KeepAlive: 5 * time.Minute,
			}
			rawConn, err = netDialer.DialContext(dialCtx, "tcp", p.opt.Addr)
		}
		if err != nil {
			return nil, err
		}
		tlsConn := tls.Client(rawConn, tlsCfg.Clone())
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		if err := verifyPurePQConnectionState(tlsConn.ConnectionState()); err != nil {
			_ = tlsConn.Close()
			return nil, err
		}
		conn = tlsConn
	}

	readBufSz := p.opt.ReadBufferSize
	if readBufSz <= 0 {
		readBufSz = proto.DefaultBufferSize
	}
	writeBufSz := p.opt.WriteBufferSize
	if writeBufSz <= 0 {
		writeBufSz = proto.DefaultBufferSize
	}

	now := time.Now()
	zc := &zapConn{
		netConn:   conn,
		rd:        bufio.NewReaderSize(conn, readBufSz),
		wr:        bufio.NewWriterSize(conn, writeBufSz),
		createdAt: now,
		usedAt:    now,
	}

	user, pass, err := p.credentials(ctx)
	if err != nil {
		zc.close()
		return nil, err
	}
	if pass != "" {
		if err := p.authConn(ctx, zc, user, pass); err != nil {
			zc.close()
			return nil, err
		}
	}
	return zc, nil
}

func (p *zapConnPool) authConn(ctx context.Context, zc *zapConn, user, pass string) error {
	var args [][]byte
	if user != "" {
		args = [][]byte{[]byte(user), []byte(pass)}
	} else {
		args = [][]byte{[]byte(pass)}
	}
	frame, err := EncodeZapKVRequest(0, "AUTH", args)
	if err != nil {
		return err
	}
	if err := p.setDeadline(ctx, zc, p.opt.WriteTimeout); err != nil {
		return err
	}
	if err := WriteZapKVFrame(zc.wr, frame); err != nil {
		return err
	}
	if err := zc.wr.Flush(); err != nil {
		return err
	}
	if err := p.setDeadline(ctx, zc, p.opt.ReadTimeout); err != nil {
		return err
	}
	respFrame, err := ReadZapKVFrame(zc.rd)
	if err != nil {
		return err
	}
	status, val, err := DecodeZapKVResponse(respFrame)
	if err != nil {
		return err
	}
	if val.Kind == ZAPValError {
		return proto.ParseErrorReply([]byte("-" + sanitizeRESPError(val.Err)))
	}
	if status != 0 && status != 200 {
		return proto.ParseErrorReply([]byte(fmt.Sprintf("-ERR AUTH failed (status=%d)", status)))
	}
	return nil
}

func (p *zapConnPool) setDeadline(ctx context.Context, zc *zapConn, timeout time.Duration) error {
	var dl time.Time
	if timeout > 0 {
		dl = time.Now().Add(timeout)
	}
	if ctxDL, ok := ctx.Deadline(); ok {
		if dl.IsZero() || ctxDL.Before(dl) {
			dl = ctxDL
		}
	}
	return zc.netConn.SetDeadline(dl)
}

func (p *zapConnPool) clearDeadline(zc *zapConn) {
	_ = zc.netConn.SetDeadline(time.Time{})
}

func (p *zapConnPool) roundTrip(ctx context.Context, zc *zapConn, reqFrame []byte, writeTimeout, readTimeout time.Duration) (uint32, ZapKVValue, error) {
	if err := p.setDeadline(ctx, zc, writeTimeout); err != nil {
		return 0, ZapKVValue{}, err
	}
	if err := WriteZapKVFrame(zc.wr, reqFrame); err != nil {
		return 0, ZapKVValue{}, err
	}
	if err := zc.wr.Flush(); err != nil {
		return 0, ZapKVValue{}, err
	}
	if err := p.setDeadline(ctx, zc, readTimeout); err != nil {
		return 0, ZapKVValue{}, err
	}
	respFrame, err := ReadZapKVFrame(zc.rd)
	if err != nil {
		return 0, ZapKVValue{}, err
	}
	p.clearDeadline(zc)
	return DecodeZapKVResponse(respFrame)
}

// ── Cmder <-> Binary ZAP 302 Bridge ──────────────────────────────────────────

func encodeCmderZAPArgs(cmd Cmder) (string, [][]byte, error) {
	rawArgs := cmd.Args()
	if len(rawArgs) == 0 {
		return "", nil, errors.New("kv zap: empty command")
	}
	opBytes, err := marshalZAPArg(rawArgs[0])
	if err != nil {
		return "", nil, err
	}
	op := strings.ToUpper(string(opBytes))
	if len(rawArgs) == 1 {
		return op, nil, nil
	}
	args := make([][]byte, len(rawArgs)-1)
	for i := 1; i < len(rawArgs); i++ {
		b, err := marshalZAPArg(rawArgs[i])
		if err != nil {
			return "", nil, err
		}
		args[i-1] = b
	}
	return op, args, nil
}

// marshalZAPArg mirrors internal/proto.Writer.WriteArg byte-for-byte.
func marshalZAPArg(v interface{}) ([]byte, error) {
	switch v := v.(type) {
	case nil:
		return nil, nil
	case string:
		return []byte(v), nil
	case *string:
		if v == nil {
			return nil, nil
		}
		return []byte(*v), nil
	case []byte:
		return v, nil
	case int:
		return strconv.AppendInt(nil, int64(v), 10), nil
	case *int:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendInt(nil, int64(*v), 10), nil
	case int8:
		return strconv.AppendInt(nil, int64(v), 10), nil
	case *int8:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendInt(nil, int64(*v), 10), nil
	case int16:
		return strconv.AppendInt(nil, int64(v), 10), nil
	case *int16:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendInt(nil, int64(*v), 10), nil
	case int32:
		return strconv.AppendInt(nil, int64(v), 10), nil
	case *int32:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendInt(nil, int64(*v), 10), nil
	case int64:
		return strconv.AppendInt(nil, v, 10), nil
	case *int64:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendInt(nil, *v, 10), nil
	case uint:
		return strconv.AppendUint(nil, uint64(v), 10), nil
	case *uint:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendUint(nil, uint64(*v), 10), nil
	case uint8:
		return strconv.AppendUint(nil, uint64(v), 10), nil
	case *uint8:
		if v == nil {
			return nil, nil
		}
		return strconv.AppendUint(nil, uint64(*v), 10), nil
	case uint16:
		return strconv.AppendUint(nil, uint64(v), 10), nil
	case *uint16:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendUint(nil, uint64(*v), 10), nil
	case uint32:
		return strconv.AppendUint(nil, uint64(v), 10), nil
	case *uint32:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendUint(nil, uint64(*v), 10), nil
	case uint64:
		return strconv.AppendUint(nil, v, 10), nil
	case *uint64:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendUint(nil, *v, 10), nil
	case float32:
		return strconv.AppendFloat(nil, float64(v), 'f', -1, 64), nil
	case *float32:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendFloat(nil, float64(*v), 'f', -1, 64), nil
	case float64:
		return strconv.AppendFloat(nil, v, 'f', -1, 64), nil
	case *float64:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendFloat(nil, *v, 'f', -1, 64), nil
	case bool:
		if v {
			return []byte{'1'}, nil
		}
		return []byte{'0'}, nil
	case *bool:
		if v == nil || !*v {
			return []byte{'0'}, nil
		}
		return []byte{'1'}, nil
	case time.Time:
		return v.AppendFormat(nil, time.RFC3339Nano), nil
	case *time.Time:
		if v == nil {
			var zero time.Time
			return zero.AppendFormat(nil, time.RFC3339Nano), nil
		}
		return v.AppendFormat(nil, time.RFC3339Nano), nil
	case time.Duration:
		return strconv.AppendInt(nil, v.Nanoseconds(), 10), nil
	case *time.Duration:
		if v == nil {
			return []byte{'0'}, nil
		}
		return strconv.AppendInt(nil, v.Nanoseconds(), 10), nil
	case encoding.BinaryMarshaler:
		return v.MarshalBinary()
	case net.IP:
		return []byte(v), nil
	default:
		return nil, fmt.Errorf("kv: can't marshal %T (implement encoding.BinaryMarshaler)", v)
	}
}

func sanitizeRESPError(msg string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return ' '
		}
		return r
	}, msg)
}

func appendRESPError(buf []byte, msg string) []byte {
	if strings.ContainsAny(msg, "\r\n") {
		buf = append(buf, proto.RespBlobError)
		buf = strconv.AppendInt(buf, int64(len(msg)), 10)
		buf = append(buf, '\r', '\n')
		buf = append(buf, msg...)
		return append(buf, '\r', '\n')
	}
	buf = append(buf, proto.RespError)
	buf = append(buf, msg...)
	return append(buf, '\r', '\n')
}

// zapValueToRESP converts a decoded binary TLV ZapKVValue into an in-memory RESP
// byte slice solely for populating any Cmder via cmd.readReply(proto.NewReader(...)).
// Zero RESP bytes ever cross the network.
func zapValueToRESP(status uint32, val ZapKVValue) []byte {
	var buf []byte
	if val.Kind == ZAPValError {
		return appendRESPError(buf, val.Err)
	}
	if status != 0 && status != 200 {
		msg := fmt.Sprintf("ERR zap kv status %d", status)
		if val.Kind == ZAPValString && len(val.Bytes) > 0 {
			msg = string(val.Bytes)
		}
		return appendRESPError(buf, msg)
	}
	return appendZapValueAsRESP(buf, val)
}

func appendZapValueAsRESP(buf []byte, val ZapKVValue) []byte {
	switch val.Kind {
	case ZAPValNull:
		return append(buf, proto.RespNil, '\r', '\n')
	case ZAPValString:
		buf = append(buf, proto.RespString)
		buf = strconv.AppendInt(buf, int64(len(val.Bytes)), 10)
		buf = append(buf, '\r', '\n')
		buf = append(buf, val.Bytes...)
		return append(buf, '\r', '\n')
	case ZAPValInt64:
		buf = append(buf, proto.RespInt)
		buf = strconv.AppendInt(buf, val.Int64, 10)
		return append(buf, '\r', '\n')
	case ZAPValError:
		return appendRESPError(buf, val.Err)
	case ZAPValBool:
		if val.Bool {
			return append(buf, proto.RespBool, 't', '\r', '\n')
		}
		return append(buf, proto.RespBool, 'f', '\r', '\n')
	case ZAPValDouble:
		buf = append(buf, proto.RespFloat)
		switch {
		case math.IsNaN(val.Double):
			buf = append(buf, "nan"...)
		case math.IsInf(val.Double, 1):
			buf = append(buf, "inf"...)
		case math.IsInf(val.Double, -1):
			buf = append(buf, "-inf"...)
		default:
			buf = strconv.AppendFloat(buf, val.Double, 'g', -1, 64)
		}
		return append(buf, '\r', '\n')
	case ZAPValArray:
		buf = append(buf, proto.RespArray)
		buf = strconv.AppendInt(buf, int64(len(val.Array)), 10)
		buf = append(buf, '\r', '\n')
		for _, elem := range val.Array {
			buf = appendZapValueAsRESP(buf, elem)
		}
		return buf
	default:
		return appendRESPError(buf, fmt.Sprintf("ERR unsupported zap value kind 0x%02x", val.Kind))
	}
}

func applyZAPReplyToCmder(cmd Cmder, status uint32, val ZapKVValue) error {
	resp := zapValueToRESP(status, val)
	rd := proto.NewReaderSize(bytes.NewReader(resp), max(len(resp), 64))
	err := cmd.readReply(rd)
	cmd.SetErr(err)
	return err
}

// ── baseClient ZAP Execution Hooks ───────────────────────────────────────────

func (c *baseClient) ensureZAPPool() *zapConnPool {
	c.optLock.RLock()
	zp := c.zapPool
	c.optLock.RUnlock()
	if zp != nil {
		return zp
	}
	c.optLock.Lock()
	defer c.optLock.Unlock()
	if c.zapPool == nil {
		c.zapPool = newZapConnPool(c.opt)
	}
	return c.zapPool
}

func (c *baseClient) zapDB() uint32 {
	if c.opt.DB < 0 {
		return 0
	}
	return uint32(c.opt.DB)
}

func (c *baseClient) zapProcess(ctx context.Context, cmd Cmder) error {
	if c.opt.Limiter != nil {
		if err := c.opt.Limiter.Allow(); err != nil {
			cmd.SetErr(err)
			return err
		}
	}

	err := c.zapExecSingle(ctx, cmd)

	if c.opt.Limiter != nil {
		c.opt.Limiter.ReportResult(err)
	}
	return err
}

func (c *baseClient) zapExecSingle(ctx context.Context, cmd Cmder) error {
	if c.opt.zapInitErr != nil {
		cmd.SetErr(c.opt.zapInitErr)
		return c.opt.zapInitErr
	}
	op, args, err := encodeCmderZAPArgs(cmd)
	if err != nil {
		cmd.SetErr(err)
		return err
	}
	reqFrame, err := EncodeZapKVRequest(c.zapDB(), op, args)
	if err != nil {
		cmd.SetErr(err)
		return err
	}

	zp := c.ensureZAPPool()
	readTimeout := c.cmdTimeout(cmd)

	for attempt := 0; attempt < 2; attempt++ {
		zc, fromPool, err := zp.get(ctx)
		if err != nil {
			cmd.SetErr(err)
			return err
		}

		status, val, rtErr := zp.roundTrip(ctx, zc, reqFrame, c.opt.WriteTimeout, readTimeout)
		if rtErr != nil {
			zc.close()
			// Reconnect once if a pooled idle connection went stale (EOF/reset).
			if attempt == 0 && fromPool && ctx.Err() == nil && !errors.Is(rtErr, ErrPurePQRequired) {
				continue
			}
			cmd.SetErr(rtErr)
			return rtErr
		}

		zp.put(zc)
		return applyZAPReplyToCmder(cmd, status, val)
	}

	err = errors.New("kv zap: exhausted reconnect attempts")
	cmd.SetErr(err)
	return err
}

func (c *baseClient) zapProcessPipeline(ctx context.Context, cmds []Cmder) error {
	if len(cmds) == 0 {
		return nil
	}
	if c.opt.zapInitErr != nil {
		setCmdsErr(cmds, c.opt.zapInitErr)
		return c.opt.zapInitErr
	}

	db := c.zapDB()
	frames := make([][]byte, len(cmds))
	for i, cmd := range cmds {
		op, args, err := encodeCmderZAPArgs(cmd)
		if err != nil {
			setCmdsErr(cmds, err)
			return err
		}
		frame, err := EncodeZapKVRequest(db, op, args)
		if err != nil {
			setCmdsErr(cmds, err)
			return err
		}
		frames[i] = frame
	}

	zp := c.ensureZAPPool()

	for attempt := 0; attempt < 2; attempt++ {
		zc, fromPool, err := zp.get(ctx)
		if err != nil {
			setCmdsErr(cmds, err)
			return err
		}

		if err := zp.setDeadline(ctx, zc, c.opt.WriteTimeout); err != nil {
			zc.close()
			setCmdsErr(cmds, err)
			return err
		}
		var writeErr error
		for _, frame := range frames {
			if writeErr = WriteZapKVFrame(zc.wr, frame); writeErr != nil {
				break
			}
		}
		if writeErr == nil {
			writeErr = zc.wr.Flush()
		}
		if writeErr != nil {
			zc.close()
			if attempt == 0 && fromPool && ctx.Err() == nil {
				continue
			}
			setCmdsErr(cmds, writeErr)
			return writeErr
		}

		if err := zp.setDeadline(ctx, zc, c.opt.ReadTimeout); err != nil {
			zc.close()
			setCmdsErr(cmds, err)
			return err
		}
		var readErr error
		for i, cmd := range cmds {
			respFrame, err := ReadZapKVFrame(zc.rd)
			if err != nil {
				readErr = err
				zc.close()
				if i == 0 && attempt == 0 && fromPool && ctx.Err() == nil {
					break
				}
				setCmdsErr(cmds[i:], err)
				return err
			}
			status, val, err := DecodeZapKVResponse(respFrame)
			if err != nil {
				zc.close()
				setCmdsErr(cmds[i:], err)
				return err
			}
			_ = applyZAPReplyToCmder(cmd, status, val)
		}
		if readErr != nil {
			// Retrying once on stale pooled connection before any partial reply.
			continue
		}

		zp.clearDeadline(zc)
		zp.put(zc)
		return cmdsFirstErr(cmds)
	}

	err := errors.New("kv zap: pipeline exhausted reconnect attempts")
	setCmdsErr(cmds, err)
	return err
}

func (c *baseClient) zapProcessTxPipeline(ctx context.Context, cmds []Cmder) error {
	if len(cmds) < 2 {
		return c.zapProcessPipeline(ctx, cmds)
	}
	if c.opt.zapInitErr != nil {
		setCmdsErr(cmds, c.opt.zapInitErr)
		return c.opt.zapInitErr
	}

	db := c.zapDB()
	frames := make([][]byte, len(cmds))
	for i, cmd := range cmds {
		op, args, err := encodeCmderZAPArgs(cmd)
		if err != nil {
			setCmdsErr(cmds, err)
			return err
		}
		frame, err := EncodeZapKVRequest(db, op, args)
		if err != nil {
			setCmdsErr(cmds, err)
			return err
		}
		frames[i] = frame
	}

	zp := c.ensureZAPPool()
	zc, _, err := zp.get(ctx)
	if err != nil {
		setCmdsErr(cmds, err)
		return err
	}

	if err := zp.setDeadline(ctx, zc, c.opt.WriteTimeout); err != nil {
		zc.close()
		setCmdsErr(cmds, err)
		return err
	}
	for _, frame := range frames {
		if err := WriteZapKVFrame(zc.wr, frame); err != nil {
			zc.close()
			setCmdsErr(cmds, err)
			return err
		}
	}
	if err := zc.wr.Flush(); err != nil {
		zc.close()
		setCmdsErr(cmds, err)
		return err
	}

	if err := zp.setDeadline(ctx, zc, c.opt.ReadTimeout); err != nil {
		zc.close()
		setCmdsErr(cmds, err)
		return err
	}

	innerCmds := cmds[1 : len(cmds)-1]

	// Read MULTI + QUEUED replies.
	var firstQueueErr error
	for i := 0; i < len(cmds)-1; i++ {
		respFrame, err := ReadZapKVFrame(zc.rd)
		if err != nil {
			zc.close()
			setCmdsErr(cmds, err)
			return err
		}
		status, val, err := DecodeZapKVResponse(respFrame)
		if err != nil {
			zc.close()
			setCmdsErr(cmds, err)
			return err
		}
		statusCmd := NewStatusCmd(ctx)
		replyErr := applyZAPReplyToCmder(statusCmd, status, val)
		if replyErr != nil {
			cmds[i].SetErr(replyErr)
			if firstQueueErr == nil {
				firstQueueErr = replyErr
			}
		}
	}

	// Read EXEC reply.
	execFrame, err := ReadZapKVFrame(zc.rd)
	if err != nil {
		zc.close()
		setCmdsErr(cmds, err)
		return err
	}
	execStatus, execVal, err := DecodeZapKVResponse(execFrame)
	if err != nil {
		zc.close()
		setCmdsErr(cmds, err)
		return err
	}
	zp.clearDeadline(zc)
	zp.put(zc)

	if firstQueueErr != nil {
		setCmdsErr(cmds, firstQueueErr)
		return firstQueueErr
	}
	if execVal.Kind == ZAPValNull {
		setCmdsErr(cmds, TxFailedErr)
		return TxFailedErr
	}
	if execVal.Kind == ZAPValError || (execStatus != 0 && execStatus != 200) {
		execErr := applyZAPReplyToCmder(cmds[len(cmds)-1], execStatus, execVal)
		setCmdsErr(cmds, execErr)
		return execErr
	}
	if execVal.Kind != ZAPValArray || len(execVal.Array) != len(innerCmds) {
		err := fmt.Errorf("kv zap: unexpected EXEC reply (kind=0x%02x, len=%d, want=%d)", execVal.Kind, len(execVal.Array), len(innerCmds))
		setCmdsErr(cmds, err)
		return err
	}
	for i, cmd := range innerCmds {
		_ = applyZAPReplyToCmder(cmd, 200, execVal.Array[i])
	}
	return cmdsFirstErr(innerCmds)
}
