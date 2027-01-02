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
	"sync/atomic"
	"time"
	"unicode/utf8"

	"hanzo.ai/kv/internal/pool"
	"hanzo.ai/kv/internal/proto"
	"hanzo.ai/kv/internal/util"
	"hanzo.ai/kv/maintnotifications"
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

	zapMaxTLVDepth   = 32
	zapPoolMaxBufCap = 64 * 1024
)

var (
	zapZeroHeaderRoot [ZAPKVHeaderSize + ZAPKVRootSize]byte
	zapZeroPad        [8]byte
	zapOKBytes        = []byte("OK")
	zapPONGBytes      = []byte("PONG")

	zapBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 512)
			return &b
		},
	}

	zapRespReaderPool = sync.Pool{
		New: func() any {
			r := &zapPooledRespReader{}
			r.pr = proto.NewReaderSize(&r.br, 256)
			return r
		},
	}
)

type zapPooledRespReader struct {
	br bytes.Reader
	pr *proto.Reader
}

func getZapBuf() *[]byte {
	return zapBufPool.Get().(*[]byte)
}

func putZapBuf(bp *[]byte) {
	if bp == nil {
		return
	}
	if cap(*bp) <= zapPoolMaxBufCap {
		*bp = (*bp)[:0]
		zapBufPool.Put(bp)
	}
}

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
	n, err := v.encodedTLVLen(0)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, n)
	return v.appendTLV(out, 0)
}

func (v ZapKVValue) encodedTLVLen(depth int) (int, error) {
	if depth > zapMaxTLVDepth {
		return 0, errors.New("kv zap: TLV nesting depth exceeded")
	}
	switch v.Kind {
	case ZAPValNull:
		return 1, nil
	case ZAPValString:
		if uint64(len(v.Bytes)) > math.MaxUint32 {
			return 0, errors.New("kv zap: TLV string too large")
		}
		return 5 + len(v.Bytes), nil
	case ZAPValInt64:
		return 9, nil
	case ZAPValError:
		if uint64(len(v.Err)) > math.MaxUint32 {
			return 0, errors.New("kv zap: TLV error too large")
		}
		return 5 + len(v.Err), nil
	case ZAPValArray:
		if uint64(len(v.Array)) > math.MaxUint32 {
			return 0, errors.New("kv zap: TLV array too large")
		}
		total := 5
		for _, elem := range v.Array {
			n, err := elem.encodedTLVLen(depth + 1)
			if err != nil {
				return 0, err
			}
			if n > math.MaxInt-total {
				return 0, errors.New("kv zap: TLV array too large")
			}
			total += n
		}
		return total, nil
	case ZAPValBool:
		return 2, nil
	case ZAPValDouble:
		return 9, nil
	default:
		return 0, fmt.Errorf("kv zap: unknown TLV kind 0x%02x", v.Kind)
	}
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
	return decodeZapKVTLV(data, true)
}

func decodeZapKVTLV(data []byte, copyStrings bool) (ZapKVValue, error) {
	if len(data) == 0 {
		return ZapKVValue{Kind: ZAPValNull}, nil
	}
	val, rest, err := decodeZapKVTLVDepth(data, 0, copyStrings)
	if err != nil {
		return ZapKVValue{}, err
	}
	if len(rest) != 0 {
		return ZapKVValue{}, fmt.Errorf("kv zap: trailing %d bytes in TLV reply", len(rest))
	}
	return val, nil
}

func decodeZapKVTLVDepth(data []byte, depth int, copyStrings bool) (ZapKVValue, []byte, error) {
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
			if copyStrings {
				cp := make([]byte, n)
				copy(cp, payload)
				return ZapKVValue{Kind: ZAPValString, Bytes: cp}, tail, nil
			}
			return ZapKVValue{Kind: ZAPValString, Bytes: payload}, tail, nil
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
			items[i], cur, err = decodeZapKVTLVDepth(cur, depth+1, copyStrings)
			if err != nil {
				return ZapKVValue{}, nil, err
			}
		}
		return ZapKVValue{Kind: ZAPValArray, Array: items}, cur, nil
	default:
		return ZapKVValue{}, nil, fmt.Errorf("kv zap: unknown TLV tag 0x%02x", tag)
	}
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
// matching encode_kv_request in hanzoai/node/daemon/src/ha/kv_zap.rs byte-for-byte
// in a single allocation without an intermediate argv buffer.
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
	argsBlobLen := 0
	if len(args) > 0 {
		if len(args) > ZAPKVMaxArgs {
			return nil, fmt.Errorf("kv zap: too many args (%d > %d)", len(args), ZAPKVMaxArgs)
		}
		argsBlobLen = 4
		for _, a := range args {
			if len(a) > ZAPKVMaxFrame {
				return nil, errors.New("kv zap: arg too large")
			}
			argsBlobLen += 4 + len(a)
			if argsBlobLen > ZAPKVMaxFrame {
				return nil, errors.New("kv zap: args exceed max frame size")
			}
		}
	}
	rootOff := ZAPKVHeaderSize
	opOff := rootOff + ZAPKVRootSize
	argsOff := opOff + len(op)
	raw := argsOff + argsBlobLen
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

	if argsBlobLen > 0 {
		argsPos := rootOff + zapReqArgsOffset
		argsRel := int32(argsOff - argsPos)
		binary.LittleEndian.PutUint32(buf[argsPos:argsPos+4], uint32(argsRel))
		binary.LittleEndian.PutUint32(buf[argsPos+4:argsPos+8], uint32(argsBlobLen))
		off := argsOff
		binary.LittleEndian.PutUint32(buf[off:off+4], uint32(len(args)))
		off += 4
		for _, a := range args {
			binary.LittleEndian.PutUint32(buf[off:off+4], uint32(len(a)))
			off += 4
			off += copy(buf[off:], a)
		}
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

// EncodeZapKVResponse encodes a pure binary ZAP v1 KV response frame (ZAP_MSG_KV_BIN = 302)
// directly into a single allocation without an intermediate TLV buffer.
func EncodeZapKVResponse(status uint32, val ZapKVValue) ([]byte, error) {
	bodyLen, err := val.encodedTLVLen(0)
	if err != nil {
		return nil, err
	}
	const rootOff = ZAPKVHeaderSize
	const bodyOff = rootOff + ZAPKVRootSize
	raw := bodyOff + bodyLen
	total := (raw + 7) &^ 7
	if total > ZAPKVMaxFrame {
		return nil, fmt.Errorf("kv zap: response frame too large (%d > %d)", total, ZAPKVMaxFrame)
	}

	buf := make([]byte, bodyOff, total)
	buf, err = val.appendTLV(buf, 0)
	if err != nil {
		return nil, err
	}
	if pad := total - len(buf); pad > 0 {
		buf = append(buf, zapZeroPad[:pad]...)
	}

	copy(buf[0:4], zapKVMagic[:])
	binary.LittleEndian.PutUint16(buf[4:6], ZAPKVVersion)
	binary.LittleEndian.PutUint16(buf[6:8], ZAPMsgKVBin)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(rootOff))
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))

	binary.LittleEndian.PutUint32(buf[rootOff+zapRespStatusOffset:rootOff+zapRespStatusOffset+4], status)
	if bodyLen > 0 {
		pos := rootOff + zapRespBodyOffset
		rel := int32(ZAPKVRootSize - zapRespBodyOffset)
		binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(rel))
		binary.LittleEndian.PutUint32(buf[pos+4:pos+8], uint32(bodyLen))
	}
	return buf, nil
}

// DecodeZapKVResponse decodes a pure binary ZAP v1 KV response frame (ZAP_MSG_KV_BIN = 302).
func DecodeZapKVResponse(frame []byte) (status uint32, val ZapKVValue, err error) {
	return decodeZapKVResponse(frame, true)
}

func decodeZapKVResponseView(frame []byte) (status uint32, val ZapKVValue, err error) {
	return decodeZapKVResponse(frame, false)
}

func decodeZapKVResponse(frame []byte, copyStrings bool) (status uint32, val ZapKVValue, err error) {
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
	val, err = decodeZapKVTLV(body, copyStrings)
	if err != nil {
		return 0, ZapKVValue{}, err
	}
	return status, val, nil
}

// ReadZapKVFrame reads one bounded self-framed ZAP v1 KV frame (ZAP_MSG_KV_BIN = 302)
// directly from r, matching read_kv_frame in hanzoai/node/daemon/src/ha/kv_zap.rs.
func ReadZapKVFrame(r io.Reader) ([]byte, error) {
	return readZapKVFrameInto(r, nil)
}

func readZapKVFrameInto(r io.Reader, buf []byte) ([]byte, error) {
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
	var frame []byte
	if cap(buf) >= total {
		frame = buf[:total]
	} else {
		frame = make([]byte, total)
	}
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
	netConn          net.Conn
	rd               *bufio.Reader
	rxBuf            []byte
	readDeadlineSet  bool
	writeDeadlineSet bool
	createdAt        time.Time
	usedAt           time.Time
}

func (zc *zapConn) shrinkRxBuf() {
	if cap(zc.rxBuf) > zapPoolMaxBufCap {
		zc.rxBuf = nil
	}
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

	hits       atomic.Uint32
	misses     atomic.Uint32
	totalConns atomic.Int32
	staleConns atomic.Uint32

	tlsMu     sync.Mutex
	tlsCached atomic.Pointer[tls.Config]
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
		idle:    make([]*zapConn, 0, maxIdle),
	}
}

func (p *zapConnPool) resolveTLSConfig() (*tls.Config, error) {
	if cfg := p.tlsCached.Load(); cfg != nil {
		return cfg, nil
	}
	p.tlsMu.Lock()
	defer p.tlsMu.Unlock()

	if cfg := p.tlsCached.Load(); cfg != nil {
		return cfg, nil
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
	p.tlsCached.Store(cfg)
	return cfg, nil
}

func (p *zapConnPool) get(ctx context.Context) (*zapConn, bool, error) {
	if p.opt.zapInitErr != nil {
		return nil, false, p.opt.zapInitErr
	}

	checkExpiry := p.opt.ConnMaxIdleTime > 0 || p.opt.ConnMaxLifetime > 0
	var now time.Time
	if checkExpiry {
		now = time.Now()
	}

	var expiredBuf [4]*zapConn
	expired := expiredBuf[:0]
	var got *zapConn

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
		if checkExpiry && zc.isExpired(now, p.opt.ConnMaxIdleTime, p.opt.ConnMaxLifetime) {
			expired = append(expired, zc)
			continue
		}
		got = zc
		break
	}
	p.mu.Unlock()

	// Close expired connections outside the pool mutex to avoid blocking other goroutines on TLS close I/O.
	if len(expired) > 0 {
		p.staleConns.Add(uint32(len(expired)))
		p.totalConns.Add(-int32(len(expired)))
		for _, exp := range expired {
			exp.close()
		}
	}

	if got != nil {
		p.hits.Add(1)
		return got, true, nil
	}

	p.misses.Add(1)
	zc, err := p.dial(ctx)
	if err != nil {
		return nil, false, err
	}
	p.totalConns.Add(1)
	return zc, false, nil
}

func (p *zapConnPool) put(zc *zapConn) {
	if zc == nil {
		return
	}
	checkExpiry := p.opt.ConnMaxIdleTime > 0 || p.opt.ConnMaxLifetime > 0
	if checkExpiry {
		now := time.Now()
		zc.usedAt = now
		if zc.isExpired(now, p.opt.ConnMaxIdleTime, p.opt.ConnMaxLifetime) {
			p.staleConns.Add(1)
			p.totalConns.Add(-1)
			zc.close()
			return
		}
	}

	p.mu.Lock()
	if p.closed || len(p.idle) >= p.maxIdle {
		p.mu.Unlock()
		p.totalConns.Add(-1)
		zc.close()
		return
	}
	p.idle = append(p.idle, zc)
	p.mu.Unlock()
}

func (p *zapConnPool) discard(zc *zapConn) {
	if zc == nil {
		return
	}
	p.staleConns.Add(1)
	p.totalConns.Add(-1)
	zc.close()
}

func (p *zapConnPool) Stats() *pool.Stats {
	p.mu.Lock()
	idleLen := len(p.idle)
	p.mu.Unlock()

	total := p.totalConns.Load()
	if total < 0 {
		total = 0
	}
	return &pool.Stats{
		Hits:       p.hits.Load(),
		Misses:     p.misses.Load(),
		TotalConns: uint32(total),
		IdleConns:  uint32(idleLen),
		StaleConns: p.staleConns.Load(),
	}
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

	if len(conns) > 0 {
		p.totalConns.Add(-int32(len(conns)))
		for _, zc := range conns {
			zc.close()
		}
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
		tlsConn := tls.Client(rawConn, tlsCfg)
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

	now := time.Now()
	zc := &zapConn{
		netConn:   conn,
		rd:        bufio.NewReaderSize(conn, readBufSz),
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
	if err := p.setWriteDeadline(ctx, zc, p.opt.WriteTimeout); err != nil {
		return err
	}
	if err := WriteZapKVFrame(zc.netConn, frame); err != nil {
		return err
	}
	if err := p.setReadDeadline(ctx, zc, p.opt.ReadTimeout); err != nil {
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
		return proto.ParseErrorMessage(sanitizeRESPError(val.Err))
	}
	if status != 0 && status != 200 {
		return proto.ParseErrorMessage(fmt.Sprintf("ERR AUTH failed (status=%d)", status))
	}
	return nil
}

func (p *zapConnPool) resolveDeadline(ctx context.Context, timeout time.Duration) (time.Time, bool) {
	if timeout < 0 {
		if ctxDL, ok := ctx.Deadline(); ok {
			return ctxDL, true
		}
		return time.Time{}, false
	}
	var dl time.Time
	if timeout > 0 {
		dl = time.Now().Add(timeout)
	}
	if ctxDL, ok := ctx.Deadline(); ok {
		if dl.IsZero() || ctxDL.Before(dl) {
			dl = ctxDL
		}
	}
	return dl, !dl.IsZero()
}

func (p *zapConnPool) setWriteDeadline(ctx context.Context, zc *zapConn, timeout time.Duration) error {
	dl, hasDL := p.resolveDeadline(ctx, timeout)
	if !hasDL {
		if !zc.writeDeadlineSet {
			return nil
		}
		zc.writeDeadlineSet = false
		return zc.netConn.SetWriteDeadline(time.Time{})
	}
	zc.writeDeadlineSet = true
	return zc.netConn.SetWriteDeadline(dl)
}

func (p *zapConnPool) setReadDeadline(ctx context.Context, zc *zapConn, timeout time.Duration) error {
	dl, hasDL := p.resolveDeadline(ctx, timeout)
	if !hasDL {
		if !zc.readDeadlineSet {
			return nil
		}
		zc.readDeadlineSet = false
		return zc.netConn.SetReadDeadline(time.Time{})
	}
	zc.readDeadlineSet = true
	return zc.netConn.SetReadDeadline(dl)
}

func (p *zapConnPool) roundTripFrame(ctx context.Context, zc *zapConn, reqFrame []byte, writeTimeout, readTimeout time.Duration) ([]byte, error) {
	if err := p.setWriteDeadline(ctx, zc, writeTimeout); err != nil {
		return nil, err
	}
	if err := WriteZapKVFrame(zc.netConn, reqFrame); err != nil {
		return nil, err
	}
	if err := p.setReadDeadline(ctx, zc, readTimeout); err != nil {
		return nil, err
	}
	respFrame, err := readZapKVFrameInto(zc.rd, zc.rxBuf)
	if err != nil {
		return nil, err
	}
	zc.rxBuf = respFrame
	return respFrame, nil
}

// ── Cmder <-> Binary ZAP 302 Bridge ──────────────────────────────────────────

// appendCmderZapFrame encodes cmd directly into dst as one 8-byte aligned
// binary ZAP v1 KV frame (ZAP_MSG_KV_BIN = 302) with zero intermediate slices.
func appendCmderZapFrame(dst []byte, db uint32, cmd Cmder) ([]byte, error) {
	rawArgs := cmd.Args()
	if len(rawArgs) == 0 {
		return nil, errors.New("kv zap: empty command")
	}

	start := len(dst)
	buf := append(dst, zapZeroHeaderRoot[:]...)

	const rootOff = ZAPKVHeaderSize
	const opOff = rootOff + ZAPKVRootSize
	opAbs := start + opOff

	var err error
	buf, err = appendZAPArg(buf, rawArgs[0])
	if err != nil {
		return nil, err
	}
	opLen := len(buf) - opAbs
	if opLen == 0 || opLen > ZAPKVMaxCmdLen {
		return nil, fmt.Errorf("kv zap: invalid command opcode length %d", opLen)
	}
	for i := opAbs; i < opAbs+opLen; i++ {
		ch := buf[i]
		if ch >= 'a' && ch <= 'z' {
			ch -= 'a' - 'A'
			buf[i] = ch
		}
		if ch < 0x21 || ch > 0x7E || ch == '/' || ch == '{' {
			return nil, errors.New("kv zap: invalid command opcode characters")
		}
	}

	argsOff := 0
	argsBlobLen := 0
	if argc := len(rawArgs) - 1; argc > 0 {
		if argc > ZAPKVMaxArgs {
			return nil, fmt.Errorf("kv zap: too many args (%d > %d)", argc, ZAPKVMaxArgs)
		}
		argsAbs := len(buf)
		argsOff = argsAbs - start
		buf = binary.LittleEndian.AppendUint32(buf, uint32(argc))
		for i := 1; i < len(rawArgs); i++ {
			lenPos := len(buf)
			buf = append(buf, 0, 0, 0, 0)
			valStart := len(buf)
			buf, err = appendZAPArg(buf, rawArgs[i])
			if err != nil {
				return nil, err
			}
			argLen := len(buf) - valStart
			if argLen > ZAPKVMaxFrame {
				return nil, errors.New("kv zap: arg too large")
			}
			if len(buf)-argsAbs > ZAPKVMaxFrame {
				return nil, errors.New("kv zap: args exceed max frame size")
			}
			binary.LittleEndian.PutUint32(buf[lenPos:lenPos+4], uint32(argLen))
		}
		argsBlobLen = len(buf) - argsAbs
	}

	frameLen := len(buf) - start
	if rem := frameLen & 7; rem != 0 {
		pad := 8 - rem
		buf = append(buf, zapZeroPad[:pad]...)
		frameLen += pad
	}
	if frameLen > ZAPKVMaxFrame {
		return nil, fmt.Errorf("kv zap: request frame too large (%d > %d)", frameLen, ZAPKVMaxFrame)
	}

	f := buf[start : start+frameLen]
	copy(f[0:4], zapKVMagic[:])
	binary.LittleEndian.PutUint16(f[4:6], ZAPKVVersion)
	binary.LittleEndian.PutUint16(f[6:8], ZAPMsgKVBin)
	binary.LittleEndian.PutUint32(f[8:12], uint32(rootOff))
	binary.LittleEndian.PutUint32(f[12:16], uint32(frameLen))
	binary.LittleEndian.PutUint32(f[rootOff+zapReqDBOffset:rootOff+zapReqDBOffset+4], db)

	opPos := rootOff + zapReqOpOffset
	binary.LittleEndian.PutUint32(f[opPos:opPos+4], uint32(int32(opOff-opPos)))
	binary.LittleEndian.PutUint32(f[opPos+4:opPos+8], uint32(opLen))

	if argsBlobLen > 0 {
		argsPos := rootOff + zapReqArgsOffset
		binary.LittleEndian.PutUint32(f[argsPos:argsPos+4], uint32(int32(argsOff-argsPos)))
		binary.LittleEndian.PutUint32(f[argsPos+4:argsPos+8], uint32(argsBlobLen))
	}

	return buf, nil
}

// appendZAPArg appends the wire representation of v into dst, matching
// internal/proto.Writer.WriteArg byte-for-byte with zero intermediate heap allocs.
func appendZAPArg(dst []byte, v interface{}) ([]byte, error) {
	switch v := v.(type) {
	case nil:
		return dst, nil
	case string:
		return append(dst, v...), nil
	case *string:
		if v == nil {
			return dst, nil
		}
		return append(dst, *v...), nil
	case []byte:
		return append(dst, v...), nil
	case int:
		return strconv.AppendInt(dst, int64(v), 10), nil
	case *int:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendInt(dst, int64(*v), 10), nil
	case int8:
		return strconv.AppendInt(dst, int64(v), 10), nil
	case *int8:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendInt(dst, int64(*v), 10), nil
	case int16:
		return strconv.AppendInt(dst, int64(v), 10), nil
	case *int16:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendInt(dst, int64(*v), 10), nil
	case int32:
		return strconv.AppendInt(dst, int64(v), 10), nil
	case *int32:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendInt(dst, int64(*v), 10), nil
	case int64:
		return strconv.AppendInt(dst, v, 10), nil
	case *int64:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendInt(dst, *v, 10), nil
	case uint:
		return strconv.AppendUint(dst, uint64(v), 10), nil
	case *uint:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendUint(dst, uint64(*v), 10), nil
	case uint8:
		return strconv.AppendUint(dst, uint64(v), 10), nil
	case *uint8:
		if v == nil {
			return dst, nil
		}
		return strconv.AppendUint(dst, uint64(*v), 10), nil
	case uint16:
		return strconv.AppendUint(dst, uint64(v), 10), nil
	case *uint16:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendUint(dst, uint64(*v), 10), nil
	case uint32:
		return strconv.AppendUint(dst, uint64(v), 10), nil
	case *uint32:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendUint(dst, uint64(*v), 10), nil
	case uint64:
		return strconv.AppendUint(dst, v, 10), nil
	case *uint64:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendUint(dst, *v, 10), nil
	case float32:
		return strconv.AppendFloat(dst, float64(v), 'f', -1, 64), nil
	case *float32:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendFloat(dst, float64(*v), 'f', -1, 64), nil
	case float64:
		return strconv.AppendFloat(dst, v, 'f', -1, 64), nil
	case *float64:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendFloat(dst, *v, 'f', -1, 64), nil
	case bool:
		if v {
			return append(dst, '1'), nil
		}
		return append(dst, '0'), nil
	case *bool:
		if v == nil || !*v {
			return append(dst, '0'), nil
		}
		return append(dst, '1'), nil
	case time.Time:
		return v.AppendFormat(dst, time.RFC3339Nano), nil
	case *time.Time:
		if v == nil {
			var zero time.Time
			return zero.AppendFormat(dst, time.RFC3339Nano), nil
		}
		return v.AppendFormat(dst, time.RFC3339Nano), nil
	case time.Duration:
		return strconv.AppendInt(dst, v.Nanoseconds(), 10), nil
	case *time.Duration:
		if v == nil {
			return append(dst, '0'), nil
		}
		return strconv.AppendInt(dst, v.Nanoseconds(), 10), nil
	case encoding.BinaryMarshaler:
		b, err := v.MarshalBinary()
		if err != nil {
			return nil, err
		}
		return append(dst, b...), nil
	case net.IP:
		return append(dst, v...), nil
	default:
		return nil, fmt.Errorf("kv: can't marshal %T (implement encoding.BinaryMarshaler)", v)
	}
}

func sanitizeRESPError(msg string) string {
	if !strings.ContainsAny(msg, "\r\n") {
		return msg
	}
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

func parseZAPError(msg string) error {
	return proto.ParseErrorMessage(msg)
}

func zapBytesToOwnedString(b []byte) string {
	switch len(b) {
	case 0:
		return ""
	case 2:
		if bytes.Equal(b, zapOKBytes) {
			return "OK"
		}
	case 4:
		if bytes.Equal(b, zapPONGBytes) {
			return "PONG"
		}
	}
	return string(b)
}

func zapValueToString(val ZapKVValue) (string, bool) {
	switch val.Kind {
	case ZAPValString:
		return zapBytesToOwnedString(val.Bytes), true
	case ZAPValInt64:
		return strconv.FormatInt(val.Int64, 10), true
	case ZAPValBool:
		return strconv.FormatBool(val.Bool), true
	case ZAPValDouble:
		switch {
		case math.IsNaN(val.Double):
			return "nan", true
		case math.IsInf(val.Double, 1):
			return "inf", true
		case math.IsInf(val.Double, -1):
			return "-inf", true
		default:
			return strconv.FormatFloat(val.Double, 'g', -1, 64), true
		}
	default:
		return "", false
	}
}

func zapValueToSliceElement(val ZapKVValue) (interface{}, bool) {
	switch val.Kind {
	case ZAPValNull:
		return nil, true
	case ZAPValString:
		return zapBytesToOwnedString(val.Bytes), true
	case ZAPValInt64:
		return val.Int64, true
	case ZAPValBool:
		return val.Bool, true
	case ZAPValDouble:
		return val.Double, true
	case ZAPValArray:
		out := make([]interface{}, len(val.Array))
		for i, elem := range val.Array {
			v, ok := zapValueToSliceElement(elem)
			if !ok {
				return nil, false
			}
			out[i] = v
		}
		return out, true
	default:
		return nil, false
	}
}

func appendZapValueToRESP(dst []byte, status uint32, val ZapKVValue) []byte {
	if val.Kind == ZAPValError {
		return appendRESPError(dst, val.Err)
	}
	if status != 0 && status != 200 {
		msg := fmt.Sprintf("ERR zap kv status %d", status)
		if val.Kind == ZAPValString && len(val.Bytes) > 0 {
			msg = string(val.Bytes)
		}
		return appendRESPError(dst, msg)
	}
	return appendZapValueAsRESP(dst, val)
}

func applyZAPReplyToCmder(cmd Cmder, status uint32, val ZapKVValue) error {
	if val.Kind == ZAPValError {
		err := parseZAPError(val.Err)
		cmd.SetErr(err)
		return err
	}
	if status != 0 && status != 200 {
		msg := fmt.Sprintf("ERR zap kv status %d", status)
		if val.Kind == ZAPValString && len(val.Bytes) > 0 {
			msg = string(val.Bytes)
		}
		err := parseZAPError(msg)
		cmd.SetErr(err)
		return err
	}

	switch c := cmd.(type) {
	case *StringCmd:
		if val.Kind == ZAPValNull {
			c.val = ""
			c.SetErr(Nil)
			return Nil
		}
		if s, ok := zapValueToString(val); ok {
			c.val = s
			c.SetErr(nil)
			return nil
		}
	case *StatusCmd:
		if val.Kind == ZAPValNull {
			c.val = ""
			c.SetErr(Nil)
			return Nil
		}
		if s, ok := zapValueToString(val); ok {
			c.val = s
			c.SetErr(nil)
			return nil
		}
	case *IntCmd:
		switch val.Kind {
		case ZAPValNull:
			c.val = 0
			c.SetErr(Nil)
			return Nil
		case ZAPValInt64:
			c.val = val.Int64
			c.SetErr(nil)
			return nil
		case ZAPValString:
			if n, err := util.ParseInt(val.Bytes, 10, 64); err == nil {
				c.val = n
				c.SetErr(nil)
				return nil
			}
		}
	case *BoolCmd:
		switch val.Kind {
		case ZAPValNull:
			c.val = false
			c.SetErr(nil)
			return nil
		case ZAPValBool:
			c.val = val.Bool
			c.SetErr(nil)
			return nil
		case ZAPValInt64:
			c.val = val.Int64 == 1
			c.SetErr(nil)
			return nil
		case ZAPValString:
			s := util.BytesToString(val.Bytes)
			c.val = s == "OK" || s == "1" || s == "true"
			c.SetErr(nil)
			return nil
		}
	case *FloatCmd:
		switch val.Kind {
		case ZAPValNull:
			c.val = 0
			c.SetErr(Nil)
			return Nil
		case ZAPValDouble:
			c.val = val.Double
			c.SetErr(nil)
			return nil
		case ZAPValString:
			if f, err := strconv.ParseFloat(util.BytesToString(val.Bytes), 64); err == nil {
				c.val = f
				c.SetErr(nil)
				return nil
			}
		}
	case *StringSliceCmd:
		switch val.Kind {
		case ZAPValNull:
			c.SetErr(Nil)
			return Nil
		case ZAPValArray:
			out := make([]string, len(val.Array))
			okAll := true
			for i, elem := range val.Array {
				if elem.Kind == ZAPValNull {
					out[i] = ""
					continue
				}
				s, ok := zapValueToString(elem)
				if !ok {
					okAll = false
					break
				}
				out[i] = s
			}
			if okAll {
				c.val = out
				c.SetErr(nil)
				return nil
			}
		}
	case *SliceCmd:
		switch val.Kind {
		case ZAPValNull:
			c.SetErr(Nil)
			return Nil
		case ZAPValArray:
			out := make([]interface{}, len(val.Array))
			okAll := true
			for i, elem := range val.Array {
				v, ok := zapValueToSliceElement(elem)
				if !ok {
					okAll = false
					break
				}
				out[i] = v
			}
			if okAll {
				c.val = out
				c.SetErr(nil)
				return nil
			}
		}
	case *DurationCmd:
		switch val.Kind {
		case ZAPValNull:
			c.val = 0
			c.SetErr(Nil)
			return Nil
		case ZAPValInt64:
			if val.Int64 == -2 || val.Int64 == -1 {
				c.val = time.Duration(val.Int64)
			} else {
				c.val = time.Duration(val.Int64) * c.precision
			}
			c.SetErr(nil)
			return nil
		case ZAPValString:
			if n, err := util.ParseInt(val.Bytes, 10, 64); err == nil {
				if n == -2 || n == -1 {
					c.val = time.Duration(n)
				} else {
					c.val = time.Duration(n) * c.precision
				}
				c.SetErr(nil)
				return nil
			}
		}
	case *MapStringStringCmd:
		switch val.Kind {
		case ZAPValNull:
			c.SetErr(Nil)
			return Nil
		case ZAPValArray:
			if len(val.Array)%2 == 0 {
				m := make(map[string]string, len(val.Array)/2)
				okAll := true
				for i := 0; i < len(val.Array); i += 2 {
					k, okK := zapValueToString(val.Array[i])
					v, okV := zapValueToString(val.Array[i+1])
					if !okK || !okV {
						okAll = false
						break
					}
					m[k] = v
				}
				if okAll {
					c.val = m
					c.SetErr(nil)
					return nil
				}
			}
		}
	case *ScanCmd:
		switch val.Kind {
		case ZAPValNull:
			c.SetErr(Nil)
			return Nil
		case ZAPValArray:
			if len(val.Array) == 2 && val.Array[1].Kind == ZAPValArray {
				var (
					cursor uint64
					okCur  bool
				)
				switch curVal := val.Array[0]; curVal.Kind {
				case ZAPValInt64:
					if curVal.Int64 >= 0 {
						cursor = uint64(curVal.Int64)
						okCur = true
					}
				case ZAPValString:
					if u, err := util.ParseUint(curVal.Bytes, 10, 64); err == nil {
						cursor = u
						okCur = true
					}
				}
				if okCur {
					keysArr := val.Array[1].Array
					page := make([]string, len(keysArr))
					okAll := true
					for i, elem := range keysArr {
						s, ok := zapValueToString(elem)
						if !ok {
							okAll = false
							break
						}
						page[i] = s
					}
					if okAll {
						c.cursor = cursor
						c.page = page
						c.SetErr(nil)
						return nil
					}
				}
			}
		}
	case *IntSliceCmd:
		switch val.Kind {
		case ZAPValNull:
			c.SetErr(Nil)
			return Nil
		case ZAPValArray:
			out := make([]int64, len(val.Array))
			okAll := true
			for i, elem := range val.Array {
				switch elem.Kind {
				case ZAPValInt64:
					out[i] = elem.Int64
				case ZAPValString:
					n, err := util.ParseInt(elem.Bytes, 10, 64)
					if err != nil {
						okAll = false
					} else {
						out[i] = n
					}
				default:
					okAll = false
				}
				if !okAll {
					break
				}
			}
			if okAll {
				c.val = out
				c.SetErr(nil)
				return nil
			}
		}
	case *BoolSliceCmd:
		switch val.Kind {
		case ZAPValNull:
			c.SetErr(Nil)
			return Nil
		case ZAPValArray:
			out := make([]bool, len(val.Array))
			okAll := true
			for i, elem := range val.Array {
				switch elem.Kind {
				case ZAPValBool:
					out[i] = elem.Bool
				case ZAPValInt64:
					out[i] = elem.Int64 == 1
				case ZAPValString:
					s := util.BytesToString(elem.Bytes)
					out[i] = s == "OK" || s == "1" || s == "true"
				default:
					okAll = false
				}
				if !okAll {
					break
				}
			}
			if okAll {
				c.val = out
				c.SetErr(nil)
				return nil
			}
		}
	case *FloatSliceCmd:
		switch val.Kind {
		case ZAPValNull:
			c.SetErr(Nil)
			return Nil
		case ZAPValArray:
			out := make([]float64, len(val.Array))
			okAll := true
			for i, elem := range val.Array {
				switch elem.Kind {
				case ZAPValNull:
					out[i] = 0
				case ZAPValDouble:
					out[i] = elem.Double
				case ZAPValString:
					f, err := util.ParseFloat(elem.Bytes, 64)
					if err != nil {
						okAll = false
					} else {
						out[i] = f
					}
				default:
					okAll = false
				}
				if !okAll {
					break
				}
			}
			if okAll {
				c.val = out
				c.SetErr(nil)
				return nil
			}
		}
	case *Cmd:
		if val.Kind == ZAPValNull {
			c.val = nil
			c.SetErr(Nil)
			return Nil
		}
		if v, ok := zapValueToSliceElement(val); ok {
			c.val = v
			c.SetErr(nil)
			return nil
		}
	}

	return applyZAPReplyViaRESP(cmd, status, val)
}

func applyZAPReplyViaRESP(cmd Cmder, status uint32, val ZapKVValue) error {
	bp := getZapBuf()
	resp := appendZapValueToRESP((*bp)[:0], status, val)
	*bp = resp

	rr := zapRespReaderPool.Get().(*zapPooledRespReader)
	rr.br.Reset(resp)
	rr.pr.Reset(&rr.br)
	err := cmd.readReply(rr.pr)
	rr.br.Reset(nil)
	zapRespReaderPool.Put(rr)
	putZapBuf(bp)

	cmd.SetErr(err)
	return err
}

// ── baseClient ZAP Execution Hooks ───────────────────────────────────────────

func (c *baseClient) ensureZAPPool() *zapConnPool {
	if zp := c.zapPool.Load(); zp != nil {
		return zp
	}
	c.optLock.Lock()
	defer c.optLock.Unlock()
	if zp := c.zapPool.Load(); zp != nil {
		return zp
	}
	zp := newZapConnPool(c.opt)
	c.zapPool.Store(zp)
	return zp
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
	bp := getZapBuf()
	reqFrame, err := appendCmderZapFrame((*bp)[:0], c.zapDB(), cmd)
	if err != nil {
		putZapBuf(bp)
		cmd.SetErr(err)
		return err
	}
	*bp = reqFrame
	defer putZapBuf(bp)

	zp := c.ensureZAPPool()
	readTimeout := c.cmdTimeout(cmd)

	for attempt := 0; attempt < 2; attempt++ {
		zc, fromPool, err := zp.get(ctx)
		if err != nil {
			cmd.SetErr(err)
			return err
		}

		respFrame, rtErr := zp.roundTripFrame(ctx, zc, reqFrame, c.opt.WriteTimeout, readTimeout)
		var (
			status uint32
			val    ZapKVValue
		)
		if rtErr == nil {
			status, val, rtErr = decodeZapKVResponseView(respFrame)
		}
		if rtErr != nil {
			zp.discard(zc)
			// Reconnect once if a pooled idle connection went stale (EOF/reset).
			if attempt == 0 && fromPool && ctx.Err() == nil && !errors.Is(rtErr, ErrPurePQRequired) {
				continue
			}
			cmd.SetErr(rtErr)
			return rtErr
		}

		applyErr := applyZAPReplyToCmder(cmd, status, val)
		zc.shrinkRxBuf()
		zp.put(zc)
		return applyErr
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
	bp := getZapBuf()
	batch := (*bp)[:0]
	for _, cmd := range cmds {
		var err error
		batch, err = appendCmderZapFrame(batch, db, cmd)
		if err != nil {
			*bp = batch
			putZapBuf(bp)
			setCmdsErr(cmds, err)
			return err
		}
	}
	*bp = batch
	defer putZapBuf(bp)

	zp := c.ensureZAPPool()

	for attempt := 0; attempt < 2; attempt++ {
		zc, fromPool, err := zp.get(ctx)
		if err != nil {
			setCmdsErr(cmds, err)
			return err
		}

		if err := zp.setWriteDeadline(ctx, zc, c.opt.WriteTimeout); err != nil {
			zp.discard(zc)
			setCmdsErr(cmds, err)
			return err
		}
		_, writeErr := zc.netConn.Write(batch)
		if writeErr != nil {
			zp.discard(zc)
			if attempt == 0 && fromPool && ctx.Err() == nil {
				continue
			}
			setCmdsErr(cmds, writeErr)
			return writeErr
		}

		if err := zp.setReadDeadline(ctx, zc, c.opt.ReadTimeout); err != nil {
			zp.discard(zc)
			setCmdsErr(cmds, err)
			return err
		}
		var readErr error
		for i, cmd := range cmds {
			respFrame, err := readZapKVFrameInto(zc.rd, zc.rxBuf)
			if err != nil {
				readErr = err
				zp.discard(zc)
				if i == 0 && attempt == 0 && fromPool && ctx.Err() == nil {
					break
				}
				setCmdsErr(cmds[i:], err)
				return err
			}
			zc.rxBuf = respFrame
			status, val, err := decodeZapKVResponseView(respFrame)
			if err != nil {
				zp.discard(zc)
				setCmdsErr(cmds[i:], err)
				return err
			}
			_ = applyZAPReplyToCmder(cmd, status, val)
		}
		if readErr != nil {
			// Retrying once on stale pooled connection before any partial reply.
			continue
		}

		zc.shrinkRxBuf()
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
	bp := getZapBuf()
	batch := (*bp)[:0]
	for _, cmd := range cmds {
		var err error
		batch, err = appendCmderZapFrame(batch, db, cmd)
		if err != nil {
			*bp = batch
			putZapBuf(bp)
			setCmdsErr(cmds, err)
			return err
		}
	}
	*bp = batch
	defer putZapBuf(bp)

	zp := c.ensureZAPPool()
	innerCmds := cmds[1 : len(cmds)-1]

	for attempt := 0; attempt < 2; attempt++ {
		zc, fromPool, err := zp.get(ctx)
		if err != nil {
			setCmdsErr(cmds, err)
			return err
		}

		if err := zp.setWriteDeadline(ctx, zc, c.opt.WriteTimeout); err != nil {
			zp.discard(zc)
			setCmdsErr(cmds, err)
			return err
		}
		if _, err := zc.netConn.Write(batch); err != nil {
			zp.discard(zc)
			if attempt == 0 && fromPool && ctx.Err() == nil {
				continue
			}
			setCmdsErr(cmds, err)
			return err
		}

		if err := zp.setReadDeadline(ctx, zc, c.opt.ReadTimeout); err != nil {
			zp.discard(zc)
			setCmdsErr(cmds, err)
			return err
		}

		// Read MULTI + QUEUED replies reusing a single stack StatusCmd.
		var (
			firstQueueErr error
			retryConn     bool
			statusCmd     StatusCmd
		)
		for i := 0; i < len(cmds)-1; i++ {
			respFrame, err := readZapKVFrameInto(zc.rd, zc.rxBuf)
			if err != nil {
				zp.discard(zc)
				if i == 0 && attempt == 0 && fromPool && ctx.Err() == nil {
					retryConn = true
					break
				}
				setCmdsErr(cmds, err)
				return err
			}
			zc.rxBuf = respFrame
			status, val, err := decodeZapKVResponseView(respFrame)
			if err != nil {
				zp.discard(zc)
				setCmdsErr(cmds, err)
				return err
			}
			statusCmd.val = ""
			statusCmd.err = nil
			replyErr := applyZAPReplyToCmder(&statusCmd, status, val)
			if replyErr != nil {
				cmds[i].SetErr(replyErr)
				if firstQueueErr == nil {
					firstQueueErr = replyErr
				}
			}
		}
		if retryConn {
			continue
		}

		// Read EXEC reply.
		execFrame, err := readZapKVFrameInto(zc.rd, zc.rxBuf)
		if err != nil {
			zp.discard(zc)
			setCmdsErr(cmds, err)
			return err
		}
		zc.rxBuf = execFrame
		execStatus, execVal, err := decodeZapKVResponseView(execFrame)
		if err != nil {
			zp.discard(zc)
			setCmdsErr(cmds, err)
			return err
		}

		if firstQueueErr != nil {
			zc.shrinkRxBuf()
			zp.put(zc)
			setCmdsErr(cmds, firstQueueErr)
			return firstQueueErr
		}
		if execVal.Kind == ZAPValNull {
			zc.shrinkRxBuf()
			zp.put(zc)
			setCmdsErr(cmds, TxFailedErr)
			return TxFailedErr
		}
		if execVal.Kind == ZAPValError || (execStatus != 0 && execStatus != 200) {
			execErr := applyZAPReplyToCmder(cmds[len(cmds)-1], execStatus, execVal)
			zc.shrinkRxBuf()
			zp.put(zc)
			setCmdsErr(cmds, execErr)
			return execErr
		}
		if execVal.Kind != ZAPValArray || len(execVal.Array) != len(innerCmds) {
			err := fmt.Errorf("kv zap: unexpected EXEC reply (kind=0x%02x, len=%d, want=%d)", execVal.Kind, len(execVal.Array), len(innerCmds))
			zc.shrinkRxBuf()
			zp.put(zc)
			setCmdsErr(cmds, err)
			return err
		}
		for i, cmd := range innerCmds {
			_ = applyZAPReplyToCmder(cmd, 200, execVal.Array[i])
		}
		zc.shrinkRxBuf()
		zp.put(zc)
		return cmdsFirstErr(innerCmds)
	}

	err := errors.New("kv zap: tx pipeline exhausted reconnect attempts")
	setCmdsErr(cmds, err)
	return err
}
