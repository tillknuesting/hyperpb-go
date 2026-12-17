// Copyright 2025 Buf Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hyperpb

import (
	"cmp"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"sync"
	"unicode/utf8"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/runtime/protoiface"

	"buf.build/go/hyperpb/internal/arena/slice"
	"buf.build/go/hyperpb/internal/swiss"
	"buf.build/go/hyperpb/internal/tdp"
	"buf.build/go/hyperpb/internal/tdp/dynamic"
	"buf.build/go/hyperpb/internal/tdp/maps"
	"buf.build/go/hyperpb/internal/tdp/repeated"
	"buf.build/go/hyperpb/internal/xunsafe"
	"buf.build/go/hyperpb/internal/zc"
	"buf.build/go/hyperpb/internal/zigzag"
)

var (
	errInvalidUTF8      = errors.New("hyperpb: string field contains invalid UTF-8")
	errMaxDepthExceeded = errors.New("hyperpb: exceeded max recursion depth")
	errMessageTooLarge  = errors.New("hyperpb: marshaled message exceeds 2 GiB Protobuf limit")
)

const (
	marshalBufInitCap = 4096
	marshalBufMaxPool = 256 * 1024
	maxMarshalDepth   = 10000
	maxMarshalSize    = math.MaxInt32
)

type marshalScratch struct {
	buf []byte
}

var marshalPool = sync.Pool{
	New: func() any {
		return &marshalScratch{buf: make([]byte, marshalBufInitCap)}
	},
}

// backwardEncoder writes Protobuf wire format from the end of buf towards index 0,
// eliminating the need for a separate Size() pass or second map iteration.
type backwardEncoder struct {
	buf           []byte
	pos           int
	depth         int
	deterministic bool
}

func (e *backwardEncoder) ensure(n int) {
	if e.pos >= n {
		return
	}
	e.grow(n)
}

//go:noinline
func (e *backwardEncoder) grow(n int) {
	used := len(e.buf) - e.pos
	if n < 0 || used > maxMarshalSize-n {
		panic(errMessageTooLarge)
	}
	need := used + n
	newCap := len(e.buf) * 2
	if newCap < need {
		newCap = need + 4096
	}
	if newCap > maxMarshalSize {
		newCap = maxMarshalSize
	}
	nb := make([]byte, newCap)
	newPos := newCap - used
	copy(nb[newPos:], e.buf[e.pos:])
	e.buf = nb
	e.pos = newPos
}

// putVarintBuf writes v as a protobuf varint immediately before pos in buf,
// returning the new pos. Caller must guarantee pos >= 10.
func putVarintBuf(buf []byte, pos int, v uint64) int {
	if v < 0x80 {
		pos--
		buf[pos] = byte(v)
		return pos
	}
	if v < 0x4000 {
		pos -= 2
		buf[pos] = byte(v) | 0x80
		buf[pos+1] = byte(v >> 7)
		return pos
	}
	return putVarintBufSlow(buf, pos, v)
}

func putVarintBufSlow(buf []byte, pos int, v uint64) int {
	var tmp [10]byte
	n := 0
	for v >= 0x80 {
		tmp[n] = byte(v) | 0x80
		v >>= 7
		n++
	}
	tmp[n] = byte(v)
	n++
	pos -= n
	copy(buf[pos:], tmp[:n])
	return pos
}

func (e *backwardEncoder) putByte(b byte) {
	e.ensure(1)
	e.pos--
	e.buf[e.pos] = b
}

func (e *backwardEncoder) putVarint(v uint64) {
	if v < 0x80 {
		e.ensure(1)
		e.pos--
		e.buf[e.pos] = byte(v)
		return
	}
	if v < 0x4000 {
		e.ensure(2)
		e.pos -= 2
		e.buf[e.pos] = byte(v) | 0x80
		e.buf[e.pos+1] = byte(v >> 7)
		return
	}
	e.ensure(10)
	e.pos = putVarintBufSlow(e.buf, e.pos, v)
}

func (e *backwardEncoder) putFixed32(v uint32) {
	e.ensure(4)
	e.pos -= 4
	binary.LittleEndian.PutUint32(e.buf[e.pos:], v)
}

func (e *backwardEncoder) putFixed64(v uint64) {
	e.ensure(8)
	e.pos -= 8
	binary.LittleEndian.PutUint64(e.buf[e.pos:], v)
}

func (e *backwardEncoder) putBytesRaw(b []byte) {
	n := len(b)
	if n == 0 {
		return
	}
	e.ensure(n)
	e.pos -= n
	copy(e.buf[e.pos:], b)
}

// putUTF8Raw copies b backwards into e.buf while validating UTF-8 in a single
// SWAR pass over 8-byte chunks (falling back to unicode/utf8 on any non-ASCII byte).
func (e *backwardEncoder) putUTF8Raw(b []byte) error {
	n := len(b)
	if n == 0 {
		return nil
	}
	e.ensure(n)
	e.pos -= n
	dst := e.buf[e.pos : e.pos+n]
	if !copyAndValidateUTF8(dst, b) {
		return errInvalidUTF8
	}
	return nil
}

// copyAndValidateUTF8 copies src into dst and returns true iff src is valid UTF-8.
// Uses 8-byte SWAR reads so ASCII strings are copied & validated in one memory pass.
func copyAndValidateUTF8(dst, src []byte) bool {
	n := len(src)
	if n == 0 {
		return true
	}
	_ = dst[n-1]
	_ = src[n-1]
	var acc uint64
	i := 0
	for ; i+8 <= n; i += 8 {
		w := binary.LittleEndian.Uint64(src[i : i+8])
		binary.LittleEndian.PutUint64(dst[i:i+8], w)
		acc |= w
	}
	if i+4 <= n {
		w := binary.LittleEndian.Uint32(src[i : i+4])
		binary.LittleEndian.PutUint32(dst[i:i+4], w)
		acc |= uint64(w)
		i += 4
	}
	for ; i < n; i++ {
		b := src[i]
		dst[i] = b
		acc |= uint64(b)
	}
	if acc&0x8080_8080_8080_8080 == 0 {
		return true
	}
	return utf8.Valid(src)
}

// Marshal serializes m to Protobuf wire format in a single backward pass.
func (m *Message) Marshal() ([]byte, error) {
	out, err := m.marshal(nil, false)
	if err == nil && m.IsValid() && m.impl.Type().Required != nil {
		if initErr := m.Initialized(); initErr != nil {
			return out, initErr
		}
	}
	return out, err
}

// MarshalDeterministic serializes m to Protobuf wire format deterministically
// (sorting map keys).
func (m *Message) MarshalDeterministic() ([]byte, error) {
	out, err := m.marshal(nil, true)
	if err == nil && m.IsValid() && m.impl.Type().Required != nil {
		if initErr := m.Initialized(); initErr != nil {
			return out, initErr
		}
	}
	return out, err
}

// MarshalAppend appends m's Protobuf wire encoding to dst in a single backward
// pass, avoiding output allocations when cap(dst) is sufficient.
func (m *Message) MarshalAppend(dst []byte) ([]byte, error) {
	out, err := m.marshal(dst, false)
	if err == nil && m.IsValid() && m.impl.Type().Required != nil {
		if initErr := m.Initialized(); initErr != nil {
			return out, initErr
		}
	}
	return out, err
}

func (m *Message) marshal(dst []byte, deterministic bool) ([]byte, error) {
	if !m.IsValid() {
		if dst == nil {
			return []byte{}, nil
		}
		return dst, nil
	}
	sc := marshalPool.Get().(*marshalScratch)
	enc := backwardEncoder{
		buf:           sc.buf,
		pos:           len(sc.buf),
		deterministic: deterministic,
	}
	err := enc.marshalMessage(&m.impl)
	var out []byte
	if err == nil {
		src := enc.buf[enc.pos:]
		if len(src) == 0 {
			if dst == nil {
				out = []byte{}
			} else {
				out = dst
			}
		} else if len(dst) == 0 && cap(dst) < len(src) {
			// Go compiles make+copy of exact len(src) into runtime.makeslicecopy
			// (unzeroed mallocgc + memmove).
			out = make([]byte, len(src))
			copy(out, src)
		} else {
			out = append(dst, src...)
		}
	} else {
		out = dst
	}
	if cap(enc.buf) <= marshalBufMaxPool {
		sc.buf = enc.buf
		marshalPool.Put(sc)
	}
	return out, err
}

// marshalShim implements [protoiface.Methods].Marshal.
// Because Methods.Size is intentionally left nil, proto.Marshal calls this
// directly in a single pass with zero Size() walk and zero buffer pre-zeroing.
func marshalShim(in protoiface.MarshalInput) (protoiface.MarshalOutput, error) {
	m := in.Message.(*Message)
	det := in.Flags&protoiface.MarshalDeterministic != 0
	buf, err := m.marshal(in.Buf, det)
	return protoiface.MarshalOutput{Buf: buf}, err
}

func (e *backwardEncoder) marshalMessage(m *dynamic.Message) error {
	if m == nil {
		return nil
	}
	if e.depth >= maxMarshalDepth {
		return errMaxDepthExceeded
	}
	if len(e.buf)-e.pos > maxMarshalSize {
		return errMessageTooLarge
	}
	e.depth++
	err := e.marshalMessageBody(m)
	e.depth--
	return err
}

func (e *backwardEncoder) marshalMessageBody(m *dynamic.Message) error {
	src := m.Shared.Src

	// Unknown fields are appended at the end of the wire message, so write them
	// FIRST when encoding backwards.
	if cold := m.Cold(); cold != nil && cold.Unknown.Len() > 0 {
		unk := cold.Unknown.Raw()
		for i := len(unk) - 1; i >= 0; i-- {
			e.putBytesRaw(unk[i].Bytes(src))
		}
	}

	fields := m.Type().MarshalFields
	for i := len(fields) - 1; i >= 0; i-- {
		f := &fields[i]
		flags := f.Flags
		hasPres := flags&tdp.MarshalFlagHasPresence != 0
		isOneof := flags&tdp.MarshalFlagOneof != 0

		// Presence check for optional / oneof non-composite fields.
		if isOneof {
			if xunsafe.ByteLoad[uint32](m, f.Offset.Bit) != f.Offset.Number {
				continue
			}
		} else if hasPres {
			if !m.GetBit(f.Offset.Bit) {
				continue
			}
		}

		switch f.Op {
		case tdp.MarshalOpInt32SignExt:
			p := dynamic.GetField[int32](m, f.Offset)
			if p == nil {
				continue
			}
			v := *p
			if v == 0 && !hasPres && !isOneof {
				continue
			}
			e.ensure(20)
			pos := putVarintBuf(e.buf, e.pos, uint64(int64(v)))
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpUint32:
			p := dynamic.GetField[uint32](m, f.Offset)
			if p == nil {
				continue
			}
			v := *p
			if v == 0 && !hasPres && !isOneof {
				continue
			}
			e.ensure(20)
			pos := putVarintBuf(e.buf, e.pos, uint64(v))
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpVarint64:
			p := dynamic.GetField[uint64](m, f.Offset)
			if p == nil {
				continue
			}
			v := *p
			if v == 0 && !hasPres && !isOneof {
				continue
			}
			e.ensure(20)
			pos := putVarintBuf(e.buf, e.pos, v)
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpSint32:
			p := dynamic.GetField[int32](m, f.Offset)
			if p == nil {
				continue
			}
			v := *p
			if v == 0 && !hasPres && !isOneof {
				continue
			}
			e.ensure(20)
			pos := putVarintBuf(e.buf, e.pos, uint64(uint32(zigzag.Encode(v))))
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpSint64:
			p := dynamic.GetField[int64](m, f.Offset)
			if p == nil {
				continue
			}
			v := *p
			if v == 0 && !hasPres && !isOneof {
				continue
			}
			e.ensure(20)
			pos := putVarintBuf(e.buf, e.pos, uint64(zigzag.Encode(v)))
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpFixed32:
			p := dynamic.GetField[uint32](m, f.Offset)
			if p == nil {
				continue
			}
			v := *p
			if v == 0 && !hasPres && !isOneof {
				continue
			}
			e.ensure(14)
			pos := e.pos - 4
			binary.LittleEndian.PutUint32(e.buf[pos:], v)
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpFixed64:
			p := dynamic.GetField[uint64](m, f.Offset)
			if p == nil {
				continue
			}
			v := *p
			if v == 0 && !hasPres && !isOneof {
				continue
			}
			e.ensure(18)
			pos := e.pos - 8
			binary.LittleEndian.PutUint64(e.buf[pos:], v)
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpBool:
			var b bool
			if isOneof {
				p := dynamic.GetField[byte](m, f.Offset)
				if p == nil {
					continue
				}
				b = *p != 0
			} else if hasPres {
				b = m.GetBit(f.Offset.Bit + 1)
			} else {
				b = m.GetBit(f.Offset.Bit)
				if !b {
					continue
				}
			}
			e.ensure(11)
			pos := e.pos - 1
			if b {
				e.buf[pos] = 1
			} else {
				e.buf[pos] = 0
			}
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpString:
			p := dynamic.GetField[zc.Range](m, f.Offset)
			if p == nil {
				if !hasPres && !isOneof {
					continue
				}
				e.ensure(11)
				pos := e.pos - 1
				e.buf[pos] = 0
				e.pos = putVarintBuf(e.buf, pos, f.WireTag)
				continue
			}
			b := p.Bytes(src)
			n := len(b)
			if n == 0 {
				if !hasPres && !isOneof {
					continue
				}
				e.ensure(11)
				pos := e.pos - 1
				e.buf[pos] = 0
				e.pos = putVarintBuf(e.buf, pos, f.WireTag)
				continue
			}
			e.ensure(n + 20)
			pos := e.pos - n
			if flags&tdp.MarshalFlagCheckUTF8 != 0 {
				if !copyAndValidateUTF8(e.buf[pos:pos+n], b) {
					return errInvalidUTF8
				}
			} else {
				copy(e.buf[pos:], b)
			}
			pos = putVarintBuf(e.buf, pos, uint64(n))
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpBytes:
			p := dynamic.GetField[zc.Range](m, f.Offset)
			if p == nil {
				if !hasPres && !isOneof {
					continue
				}
				e.ensure(11)
				pos := e.pos - 1
				e.buf[pos] = 0
				e.pos = putVarintBuf(e.buf, pos, f.WireTag)
				continue
			}
			b := p.Bytes(src)
			n := len(b)
			if n == 0 {
				if !hasPres && !isOneof {
					continue
				}
				e.ensure(11)
				pos := e.pos - 1
				e.buf[pos] = 0
				e.pos = putVarintBuf(e.buf, pos, f.WireTag)
				continue
			}
			e.ensure(n + 20)
			pos := e.pos - n
			copy(e.buf[pos:], b)
			pos = putVarintBuf(e.buf, pos, uint64(n))
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpMessage:
			p := dynamic.GetField[*dynamic.Message](m, f.Offset)
			if p == nil || *p == nil {
				continue
			}
			end := len(e.buf) - e.pos
			if err := e.marshalMessage(*p); err != nil {
				return err
			}
			msgLen := (len(e.buf) - e.pos) - end
			e.ensure(20)
			pos := putVarintBuf(e.buf, e.pos, uint64(msgLen))
			e.pos = putVarintBuf(e.buf, pos, f.WireTag)

		case tdp.MarshalOpMap:
			if err := e.marshalMapField(m, f); err != nil {
				return err
			}

		default:
			if err := e.marshalFieldSlow(m, f); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *backwardEncoder) marshalFieldSlow(m *dynamic.Message, f *tdp.MarshalField) error {
	flags := f.Flags
	switch f.Op {
	case tdp.MarshalOpGroup:
		p := dynamic.GetField[*dynamic.Message](m, f.Offset)
		if p == nil || *p == nil {
			return nil
		}
		e.putVarint(f.EndTag)
		if err := e.marshalMessage(*p); err != nil {
			return err
		}
		e.putVarint(f.WireTag)

	// --- Repeated fields --------------------------------------------------

	case tdp.MarshalOpRepInt32SignExt:
		p := dynamic.GetField[repeated.Scalars[byte, int32]](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		packed := flags&tdp.MarshalFlagPacked != 0
		if p.IsZC() {
			raw := slice.CastUntyped[byte](p.Raw).Raw()
			if packed {
				e.putBytesRaw(raw)
				e.putVarint(uint64(len(raw)))
				e.putVarint(f.WireTag)
			} else {
				for i := len(raw) - 1; i >= 0; i-- {
					e.putByte(raw[i])
					e.putVarint(f.WireTag)
				}
			}
			return nil
		}
		raw := slice.CastUntyped[int32](p.Raw).Raw()
		if packed {
			end := len(e.buf) - e.pos
			for i := len(raw) - 1; i >= 0; i-- {
				e.putVarint(uint64(int64(raw[i])))
			}
			e.putVarint(uint64((len(e.buf) - e.pos) - end))
			e.putVarint(f.WireTag)
		} else {
			for i := len(raw) - 1; i >= 0; i-- {
				e.putVarint(uint64(int64(raw[i])))
				e.putVarint(f.WireTag)
			}
		}

	case tdp.MarshalOpRepUint32:
		p := dynamic.GetField[repeated.Scalars[byte, uint32]](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		packed := flags&tdp.MarshalFlagPacked != 0
		if p.IsZC() {
			raw := slice.CastUntyped[byte](p.Raw).Raw()
			if packed {
				e.putBytesRaw(raw)
				e.putVarint(uint64(len(raw)))
				e.putVarint(f.WireTag)
			} else {
				for i := len(raw) - 1; i >= 0; i-- {
					e.putByte(raw[i])
					e.putVarint(f.WireTag)
				}
			}
			return nil
		}
		raw := slice.CastUntyped[uint32](p.Raw).Raw()
		if packed {
			end := len(e.buf) - e.pos
			for i := len(raw) - 1; i >= 0; i-- {
				e.putVarint(uint64(raw[i]))
			}
			e.putVarint(uint64((len(e.buf) - e.pos) - end))
			e.putVarint(f.WireTag)
		} else {
			for i := len(raw) - 1; i >= 0; i-- {
				e.putVarint(uint64(raw[i]))
				e.putVarint(f.WireTag)
			}
		}

	case tdp.MarshalOpRepVarint64:
		p := dynamic.GetField[repeated.Scalars[byte, uint64]](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		packed := flags&tdp.MarshalFlagPacked != 0
		if p.IsZC() {
			raw := slice.CastUntyped[byte](p.Raw).Raw()
			if packed {
				e.putBytesRaw(raw)
				e.putVarint(uint64(len(raw)))
				e.putVarint(f.WireTag)
			} else {
				for i := len(raw) - 1; i >= 0; i-- {
					e.putByte(raw[i])
					e.putVarint(f.WireTag)
				}
			}
			return nil
		}
		raw := slice.CastUntyped[uint64](p.Raw).Raw()
		if packed {
			end := len(e.buf) - e.pos
			for i := len(raw) - 1; i >= 0; i-- {
				e.putVarint(raw[i])
			}
			e.putVarint(uint64((len(e.buf) - e.pos) - end))
			e.putVarint(f.WireTag)
		} else {
			for i := len(raw) - 1; i >= 0; i-- {
				e.putVarint(raw[i])
				e.putVarint(f.WireTag)
			}
		}

	case tdp.MarshalOpRepSint32:
		// NOTE: repeated.Zigzags stores elements ALREADY zigzag-encoded!
		p := dynamic.GetField[repeated.Zigzags[byte, uint32]](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		packed := flags&tdp.MarshalFlagPacked != 0
		if p.IsZC() {
			raw := slice.CastUntyped[byte](p.Raw).Raw()
			if packed {
				e.putBytesRaw(raw)
				e.putVarint(uint64(len(raw)))
				e.putVarint(f.WireTag)
			} else {
				for i := len(raw) - 1; i >= 0; i-- {
					e.putByte(raw[i])
					e.putVarint(f.WireTag)
				}
			}
			return nil
		}
		raw := slice.CastUntyped[uint32](p.Raw).Raw()
		if packed {
			end := len(e.buf) - e.pos
			for i := len(raw) - 1; i >= 0; i-- {
				e.putVarint(uint64(raw[i]))
			}
			e.putVarint(uint64((len(e.buf) - e.pos) - end))
			e.putVarint(f.WireTag)
		} else {
			for i := len(raw) - 1; i >= 0; i-- {
				e.putVarint(uint64(raw[i]))
				e.putVarint(f.WireTag)
			}
		}

	case tdp.MarshalOpRepSint64:
		// NOTE: repeated.Zigzags stores elements ALREADY zigzag-encoded!
		p := dynamic.GetField[repeated.Zigzags[byte, uint64]](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		packed := flags&tdp.MarshalFlagPacked != 0
		if p.IsZC() {
			raw := slice.CastUntyped[byte](p.Raw).Raw()
			if packed {
				e.putBytesRaw(raw)
				e.putVarint(uint64(len(raw)))
				e.putVarint(f.WireTag)
			} else {
				for i := len(raw) - 1; i >= 0; i-- {
					e.putByte(raw[i])
					e.putVarint(f.WireTag)
				}
			}
			return nil
		}
		raw := slice.CastUntyped[uint64](p.Raw).Raw()
		if packed {
			end := len(e.buf) - e.pos
			for i := len(raw) - 1; i >= 0; i-- {
				e.putVarint(raw[i])
			}
			e.putVarint(uint64((len(e.buf) - e.pos) - end))
			e.putVarint(f.WireTag)
		} else {
			for i := len(raw) - 1; i >= 0; i-- {
				e.putVarint(raw[i])
				e.putVarint(f.WireTag)
			}
		}

	case tdp.MarshalOpRepFixed32:
		p := dynamic.GetField[repeated.Scalars[uint32, uint32]](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		raw := slice.CastUntyped[uint32](p.Raw).Raw()
		if flags&tdp.MarshalFlagPacked != 0 {
			// hyperpb only runs on little-endian amd64/arm64: direct bulk copy!
			nBytes := len(raw) * 4
			rawBytes := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(raw))), nBytes)
			e.putBytesRaw(rawBytes)
			e.putVarint(uint64(nBytes))
			e.putVarint(f.WireTag)
		} else {
			for i := len(raw) - 1; i >= 0; i-- {
				e.putFixed32(raw[i])
				e.putVarint(f.WireTag)
			}
		}

	case tdp.MarshalOpRepFixed64:
		p := dynamic.GetField[repeated.Scalars[uint64, uint64]](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		raw := slice.CastUntyped[uint64](p.Raw).Raw()
		if flags&tdp.MarshalFlagPacked != 0 {
			nBytes := len(raw) * 8
			rawBytes := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(raw))), nBytes)
			e.putBytesRaw(rawBytes)
			e.putVarint(uint64(nBytes))
			e.putVarint(f.WireTag)
		} else {
			for i := len(raw) - 1; i >= 0; i-- {
				e.putFixed64(raw[i])
				e.putVarint(f.WireTag)
			}
		}

	case tdp.MarshalOpRepBool:
		p := dynamic.GetField[repeated.Bools](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		raw := slice.CastUntyped[byte](p.Raw).Raw()
		if flags&tdp.MarshalFlagPacked != 0 {
			// Every bool element is stored as 0 or 1 byte; validate/copy.
			e.ensure(len(raw))
			e.pos -= len(raw)
			dst := e.buf[e.pos : e.pos+len(raw)]
			for i, v := range raw {
				if v != 0 {
					dst[i] = 1
				} else {
					dst[i] = 0
				}
			}
			e.putVarint(uint64(len(raw)))
			e.putVarint(f.WireTag)
		} else {
			for i := len(raw) - 1; i >= 0; i-- {
				if raw[i] != 0 {
					e.putByte(1)
				} else {
					e.putByte(0)
				}
				e.putVarint(f.WireTag)
			}
		}

	case tdp.MarshalOpRepString:
		p := dynamic.GetField[repeated.Strings](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		raw := p.Raw.Raw()
		checkUTF8 := flags&tdp.MarshalFlagCheckUTF8 != 0
		for i := len(raw) - 1; i >= 0; i-- {
			b := raw[i].Bytes(p.Src)
			if checkUTF8 {
				if err := e.putUTF8Raw(b); err != nil {
					return err
				}
			} else {
				e.putBytesRaw(b)
			}
			e.putVarint(uint64(len(b)))
			e.putVarint(f.WireTag)
		}

	case tdp.MarshalOpRepBytes:
		p := dynamic.GetField[repeated.Bytes](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		raw := p.Raw.Raw()
		for i := len(raw) - 1; i >= 0; i-- {
			b := raw[i].Bytes(p.Src)
			e.putBytesRaw(b)
			e.putVarint(uint64(len(b)))
			e.putVarint(f.WireTag)
		}

	case tdp.MarshalOpRepMessage:
		p := dynamic.GetField[repeated.Messages[dynamic.Message]](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		if p.Stride != 0 {
			stride := int(p.Stride)
			base := p.Raw.Ptr.AssertValid()
			for off := int(p.Raw.Len) - stride; off >= 0; off -= stride {
				sub := xunsafe.ByteAdd[dynamic.Message](base, off)
				end := len(e.buf) - e.pos
				if err := e.marshalMessage(sub); err != nil {
					return err
				}
				e.putVarint(uint64((len(e.buf) - e.pos) - end))
				e.putVarint(f.WireTag)
			}
		} else {
			ptrs := slice.CastUntyped[*dynamic.Message](p.Raw).Raw()
			for i := len(ptrs) - 1; i >= 0; i-- {
				end := len(e.buf) - e.pos
				if err := e.marshalMessage(ptrs[i]); err != nil {
					return err
				}
				e.putVarint(uint64((len(e.buf) - e.pos) - end))
				e.putVarint(f.WireTag)
			}
		}

	case tdp.MarshalOpRepGroup:
		p := dynamic.GetField[repeated.Messages[dynamic.Message]](m, f.Offset)
		if p == nil || p.Len() == 0 {
			return nil
		}
		if p.Stride != 0 {
			stride := int(p.Stride)
			base := p.Raw.Ptr.AssertValid()
			for off := int(p.Raw.Len) - stride; off >= 0; off -= stride {
				sub := xunsafe.ByteAdd[dynamic.Message](base, off)
				e.putVarint(f.EndTag)
				if err := e.marshalMessage(sub); err != nil {
					return err
				}
				e.putVarint(f.WireTag)
			}
		} else {
			ptrs := slice.CastUntyped[*dynamic.Message](p.Raw).Raw()
			for i := len(ptrs) - 1; i >= 0; i-- {
				e.putVarint(f.EndTag)
				if err := e.marshalMessage(ptrs[i]); err != nil {
					return err
				}
				e.putVarint(f.WireTag)
			}
		}
	}

	return nil
}

// --- Direct swiss.Table map marshaling -----------------------------------

func (e *backwardEncoder) marshalMapField(m *dynamic.Message, f *tdp.MarshalField) error {
	pp := dynamic.GetField[unsafe.Pointer](m, f.Offset)
	if pp == nil || *pp == nil {
		return nil
	}
	ptr := *pp

	// Ultra-hot fast path for map<string, string>.
	if f.KeyKind == protoreflect.StringKind && f.ValKind == protoreflect.StringKind {
		return e.marshalMapStringString((*maps.StringToString)(ptr), f)
	}

	kw := kindStorageWidth(f.KeyKind)
	vw := kindStorageWidth(f.ValKind)

	switch kw<<4 | vw {
	case 0x11:
		return marshalGenericSwissMap[uint8, uint8](e, (*swiss.Table[uint8, uint8])(ptr), f)
	case 0x14:
		return marshalGenericSwissMap[uint8, uint32](e, (*swiss.Table[uint8, uint32])(ptr), f)
	case 0x18:
		return marshalGenericSwissMap[uint8, uint64](e, (*swiss.Table[uint8, uint64])(ptr), f)
	case 0x41:
		return marshalGenericSwissMap[uint32, uint8](e, (*swiss.Table[uint32, uint8])(ptr), f)
	case 0x44:
		return marshalGenericSwissMap[uint32, uint32](e, (*swiss.Table[uint32, uint32])(ptr), f)
	case 0x48:
		return marshalGenericSwissMap[uint32, uint64](e, (*swiss.Table[uint32, uint64])(ptr), f)
	case 0x81:
		return marshalGenericSwissMap[uint64, uint8](e, (*swiss.Table[uint64, uint8])(ptr), f)
	case 0x84:
		return marshalGenericSwissMap[uint64, uint32](e, (*swiss.Table[uint64, uint32])(ptr), f)
	case 0x88:
		return marshalGenericSwissMap[uint64, uint64](e, (*swiss.Table[uint64, uint64])(ptr), f)
	}
	return nil
}

func (e *backwardEncoder) marshalMapStringString(mp *maps.StringToString, f *tdp.MarshalField) error {
	t := mp.Table()
	if t.Len() == 0 {
		return nil
	}
	src := t.Scratch
	checkKeyUTF8 := f.Flags&tdp.MarshalFlagKeyCheckUTF8 != 0
	checkValUTF8 := f.Flags&tdp.MarshalFlagCheckUTF8 != 0

	if e.deterministic {
		type kv struct{ k, v []byte }
		entries := make([]kv, 0, t.Len())
		for kr, vr := range t.All() {
			entries = append(entries, kv{k: kr.Bytes(src), v: vr.Bytes(src)})
		}
		slices.SortFunc(entries, func(a, b kv) int {
			return cmp.Compare(string(a.k), string(b.k))
		})
		for i := len(entries) - 1; i >= 0; i-- {
			if err := e.putMapStrStrEntry(entries[i].k, entries[i].v, f.WireTag, checkKeyUTF8, checkValUTF8); err != nil {
				return err
			}
		}
		return nil
	}

	for kr, vr := range t.All() {
		if err := e.putMapStrStrEntry(kr.Bytes(src), vr.Bytes(src), f.WireTag, checkKeyUTF8, checkValUTF8); err != nil {
			return err
		}
	}
	return nil
}

func (e *backwardEncoder) putMapStrStrEntry(k, v []byte, mapTag uint64, checkKeyUTF8, checkValUTF8 bool) error {
	nk, nv := len(k), len(v)
	e.ensure(nk + nv + 36)
	buf := e.buf
	endPos := e.pos
	pos := endPos

	// Field 2 (value): tag = (2<<3)|2 = 0x12
	if nv > 0 {
		pos -= nv
		if checkValUTF8 {
			if !copyAndValidateUTF8(buf[pos:pos+nv], v) {
				return errInvalidUTF8
			}
		} else {
			copy(buf[pos:], v)
		}
		pos = putVarintBuf(buf, pos, uint64(nv))
		pos--
		buf[pos] = 0x12
	}
	// Field 1 (key): tag = (1<<3)|2 = 0x0a
	if nk > 0 {
		pos -= nk
		if checkKeyUTF8 {
			if !copyAndValidateUTF8(buf[pos:pos+nk], k) {
				return errInvalidUTF8
			}
		} else {
			copy(buf[pos:], k)
		}
		pos = putVarintBuf(buf, pos, uint64(nk))
		pos--
		buf[pos] = 0x0a
	}
	pos = putVarintBuf(buf, pos, uint64(endPos-pos))
	e.pos = putVarintBuf(buf, pos, mapTag)
	return nil
}

func kindStorageWidth(k protoreflect.Kind) uint8 {
	switch k {
	case protoreflect.BoolKind:
		return 1
	case protoreflect.Int32Kind, protoreflect.Uint32Kind, protoreflect.Sint32Kind,
		protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind,
		protoreflect.EnumKind:
		return 4
	default:
		return 8
	}
}

func marshalGenericSwissMap[K swiss.Key, V any](e *backwardEncoder, t *swiss.Table[K, V], f *tdp.MarshalField) error {
	if t.Len() == 0 {
		return nil
	}
	src := t.Scratch
	if e.deterministic {
		type kv struct {
			k uint64
			v uint64
		}
		entries := make([]kv, 0, t.Len())
		for k, v := range t.All() {
			entries = append(entries, kv{k: uint64(k), v: loadU64Any(v)})
		}
		slices.SortFunc(entries, func(a, b kv) int {
			return compareMapKeys(f.KeyKind, src, a.k, b.k)
		})
		for i := len(entries) - 1; i >= 0; i-- {
			if err := e.putGenericMapEntry(src, entries[i].k, entries[i].v, f); err != nil {
				return err
			}
		}
		return nil
	}

	for k, v := range t.All() {
		if err := e.putGenericMapEntry(src, uint64(k), loadU64Any(v), f); err != nil {
			return err
		}
	}
	return nil
}

func loadU64Any[V any](v V) uint64 {
	switch unsafe.Sizeof(v) {
	case 1:
		return uint64(*(*uint8)(unsafe.Pointer(&v)))
	case 4:
		return uint64(*(*uint32)(unsafe.Pointer(&v)))
	default:
		return *(*uint64)(unsafe.Pointer(&v))
	}
}

func compareMapKeys(kind protoreflect.Kind, src *byte, a, b uint64) int {
	switch kind {
	case protoreflect.BoolKind:
		var ba, bb int
		if a != 0 {
			ba = 1
		}
		if b != 0 {
			bb = 1
		}
		return cmp.Compare(ba, bb)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind, protoreflect.EnumKind:
		return cmp.Compare(int32(a), int32(b))
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return cmp.Compare(int64(a), int64(b))
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return cmp.Compare(uint32(a), uint32(b))
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return cmp.Compare(a, b)
	case protoreflect.StringKind:
		sa := zc.Range(a).String(src)
		sb := zc.Range(b).String(src)
		return cmp.Compare(sa, sb)
	default:
		return cmp.Compare(a, b)
	}
}

func (e *backwardEncoder) putGenericMapEntry(src *byte, k, v uint64, f *tdp.MarshalField) error {
	end := len(e.buf) - e.pos

	// Field 2 (value).
	if err := e.putMapElem(src, 2, f.ValKind, v, f.Flags&tdp.MarshalFlagCheckUTF8 != 0); err != nil {
		return err
	}
	// Field 1 (key).
	if err := e.putMapElem(src, 1, f.KeyKind, k, f.Flags&tdp.MarshalFlagKeyCheckUTF8 != 0); err != nil {
		return err
	}

	e.putVarint(uint64((len(e.buf) - e.pos) - end))
	e.putVarint(f.WireTag)
	return nil
}

func (e *backwardEncoder) putMapElem(src *byte, num byte, kind protoreflect.Kind, raw uint64, checkUTF8 bool) error {
	switch kind {
	case protoreflect.BoolKind:
		if raw != 0 {
			e.putByte(1)
			e.putByte(num<<3 | byte(protowire.VarintType))
		}
	case protoreflect.Int32Kind, protoreflect.EnumKind:
		v := int32(raw)
		if v != 0 {
			e.putVarint(uint64(int64(v)))
			e.putByte(num<<3 | byte(protowire.VarintType))
		}
	case protoreflect.Uint32Kind:
		v := uint32(raw)
		if v != 0 {
			e.putVarint(uint64(v))
			e.putByte(num<<3 | byte(protowire.VarintType))
		}
	case protoreflect.Sint32Kind:
		v := int32(raw)
		if v != 0 {
			e.putVarint(uint64(uint32(zigzag.Encode(v))))
			e.putByte(num<<3 | byte(protowire.VarintType))
		}
	case protoreflect.Int64Kind, protoreflect.Uint64Kind:
		if raw != 0 {
			e.putVarint(raw)
			e.putByte(num<<3 | byte(protowire.VarintType))
		}
	case protoreflect.Sint64Kind:
		v := int64(raw)
		if v != 0 {
			e.putVarint(uint64(zigzag.Encode(v)))
			e.putByte(num<<3 | byte(protowire.VarintType))
		}
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		v := uint32(raw)
		if v != 0 {
			e.putFixed32(v)
			e.putByte(num<<3 | byte(protowire.Fixed32Type))
		}
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		if raw != 0 {
			e.putFixed64(raw)
			e.putByte(num<<3 | byte(protowire.Fixed64Type))
		}
	case protoreflect.StringKind:
		b := zc.Range(raw).Bytes(src)
		if len(b) > 0 {
			if checkUTF8 {
				if err := e.putUTF8Raw(b); err != nil {
					return err
				}
			} else {
				e.putBytesRaw(b)
			}
			e.putVarint(uint64(len(b)))
			e.putByte(num<<3 | byte(protowire.BytesType))
		}
	case protoreflect.BytesKind:
		b := zc.Range(raw).Bytes(src)
		if len(b) > 0 {
			e.putBytesRaw(b)
			e.putVarint(uint64(len(b)))
			e.putByte(num<<3 | byte(protowire.BytesType))
		}
	case protoreflect.MessageKind:
		sub := xunsafe.Addr[dynamic.Message](raw).AssertValid()
		end := len(e.buf) - e.pos
		if sub != nil {
			if err := e.marshalMessage(sub); err != nil {
				return err
			}
		}
		e.putVarint(uint64((len(e.buf) - e.pos) - end))
		e.putByte(num<<3 | byte(protowire.BytesType))
	}
	return nil
}
