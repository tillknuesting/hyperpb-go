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
	"fmt"
	"math"
	"unsafe"

	"google.golang.org/protobuf/reflect/protoreflect"

	"buf.build/go/hyperpb/internal/arena"
	"buf.build/go/hyperpb/internal/arena/slice"
	"buf.build/go/hyperpb/internal/swiss"
	"buf.build/go/hyperpb/internal/tdp"
	"buf.build/go/hyperpb/internal/tdp/dynamic"
	"buf.build/go/hyperpb/internal/tdp/repeated"
	"buf.build/go/hyperpb/internal/xprotoreflect"
	"buf.build/go/hyperpb/internal/xunsafe"
	"buf.build/go/hyperpb/internal/zc"
	"buf.build/go/hyperpb/internal/zigzag"
)

func getMutableField[T any](m *dynamic.Message, offset tdp.Offset) *T {
	if offset.Data < 0 {
		cold := m.MutableCold()
		return xunsafe.ByteAdd[T](cold, ^offset.Data)
	}
	return xunsafe.ByteAdd[T](m, offset.Data)
}

func (m *Message) checkValidAndField(fd protoreflect.FieldDescriptor) *tdp.Field {
	if !m.IsValid() {
		panic("hyperpb: cannot mutate invalid/nil Message")
	}
	if fd == nil {
		panic("hyperpb: nil FieldDescriptor")
	}
	f := m.impl.Type().ByDescriptor(fd)
	if f == nil || !f.IsValid() {
		panic(fmt.Sprintf("hyperpb: field %s does not belong to message %s", fd.FullName(), m.Descriptor().FullName()))
	}
	return f
}

// Reset clears every field and unknown field in m in-place so m can be reused.
func (m *Message) Reset() {
	if !m.IsValid() {
		return
	}
	ty := m.impl.Type()
	hdrSize := int(unsafe.Sizeof(dynamic.Message{}))
	if int(ty.Size) > hdrSize {
		body := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(&m.impl), hdrSize)), int(ty.Size)-hdrSize)
		clear(body)
	}
	if cold := m.impl.Cold(); cold != nil {
		coldBytes := unsafe.Slice((*byte)(unsafe.Pointer(cold)), int(ty.ColdSize))
		clear(coldBytes)
	}
}

// Clear clears the field fd on m.
//
// Clear implements [protoreflect.Message].
func (m *Message) Clear(fd protoreflect.FieldDescriptor) {
	if fd == nil {
		m.Reset()
		return
	}
	f := m.checkValidAndField(fd)
	dm := &m.impl

	switch {
	case fd.IsMap():
		if p := dynamic.GetField[*byte](dm, f.Offset); p != nil {
			xunsafe.StoreNoWB(p, (*byte)(nil))
		}
		return

	case fd.IsList():
		switch fd.Kind() {
		case protoreflect.StringKind:
			if p := dynamic.GetField[repeated.Strings](dm, f.Offset); p != nil {
				*p = repeated.Strings{}
			}
		case protoreflect.BytesKind:
			if p := dynamic.GetField[repeated.Bytes](dm, f.Offset); p != nil {
				*p = repeated.Bytes{}
			}
		case protoreflect.MessageKind, protoreflect.GroupKind:
			if p := dynamic.GetField[repeated.Messages[dynamic.Message]](dm, f.Offset); p != nil {
				*p = repeated.Messages[dynamic.Message]{}
			}
		case protoreflect.BoolKind:
			if p := dynamic.GetField[repeated.Bools](dm, f.Offset); p != nil {
				*p = repeated.Bools{}
			}
		default:
			if p := dynamic.GetField[repeated.Scalars[byte, uint64]](dm, f.Offset); p != nil {
				*p = repeated.Scalars[byte, uint64]{}
			}
		}
		return
	}

	// Oneof field (multi-variant).
	if f.Offset.Number != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.Offset.Bit) == f.Offset.Number {
			xunsafe.ByteStore(dm, f.Offset.Bit, uint32(0))
			clearScalarStorage(dm, fd.Kind(), f.Offset, true)
		}
		return
	}

	// Message / Group (presence is pointer non-nil).
	if fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
		if p := dynamic.GetField[*dynamic.Message](dm, f.Offset); p != nil {
			xunsafe.StoreNoWB(p, (*dynamic.Message)(nil))
		}
		return
	}

	// Optional / explicit-presence scalar.
	if fd.HasPresence() {
		dm.SetBit(f.Offset.Bit, false)
		if fd.Kind() == protoreflect.BoolKind {
			dm.SetBit(f.Offset.Bit+1, false)
			return
		}
		clearScalarStorage(dm, fd.Kind(), f.Offset, false)
		return
	}

	// Implicit-presence scalar.
	if fd.Kind() == protoreflect.BoolKind {
		dm.SetBit(f.Offset.Bit, false)
		return
	}
	clearScalarStorage(dm, fd.Kind(), f.Offset, false)
}

func clearScalarStorage(dm *dynamic.Message, kind protoreflect.Kind, off tdp.Offset, isOneof bool) {
	switch kind {
	case protoreflect.BoolKind:
		if isOneof {
			if p := dynamic.GetField[byte](dm, off); p != nil {
				*p = 0
			}
		}
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Uint32Kind, protoreflect.Fixed32Kind, protoreflect.FloatKind,
		protoreflect.EnumKind:
		if p := dynamic.GetField[uint32](dm, off); p != nil {
			*p = 0
		}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind, protoreflect.DoubleKind,
		protoreflect.StringKind, protoreflect.BytesKind:
		if p := dynamic.GetField[uint64](dm, off); p != nil {
			*p = 0
		}
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if p := dynamic.GetField[*dynamic.Message](dm, off); p != nil {
			xunsafe.StoreNoWB(p, (*dynamic.Message)(nil))
		}
	}
}

// Set stores the value v into field fd on m.
//
// Set implements [protoreflect.Message].
func (m *Message) Set(fd protoreflect.FieldDescriptor, v protoreflect.Value) {
	f := m.checkValidAndField(fd)
	if !v.IsValid() {
		panic(fmt.Sprintf("hyperpb: cannot Set invalid value on field %s", fd.FullName()))
	}
	dm := &m.impl
	sh := dm.Shared

	switch {
	case fd.IsMap():
		src := v.Map()
		if !src.IsValid() {
			panic(fmt.Sprintf("hyperpb: cannot Set invalid map on field %s", fd.FullName()))
		}
		pp := getMutableField[*byte](dm, f.Offset)
		if mm, ok := src.(*mutableMap); ok && mm.shared == sh && mm.valTy == f.Message && mm.fd.MapKey().Kind() == fd.MapKey().Kind() && mm.fd.MapValue().Kind() == fd.MapValue().Kind() {
			if mm.slot == pp {
				return
			}
			xunsafe.StoreNoWB(pp, *mm.slot)
			return
		}
		// Copy entries into a fresh arena map.
		xunsafe.StoreNoWB(pp, (*byte)(nil))
		dst := &mutableMap{shared: sh, slot: pp, fd: fd, valTy: f.Message}
		src.Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
			dst.Set(k, mv)
			return true
		})
		return

	case fd.IsList():
		src := v.List()
		if !src.IsValid() {
			panic(fmt.Sprintf("hyperpb: cannot Set invalid list on field %s", fd.FullName()))
		}
		slot := getMutableField[byte](dm, f.Offset)
		if ml, ok := src.(*mutableList); ok && ml.shared == sh && ml.elemTy == f.Message && ml.fd.Kind() == fd.Kind() {
			if ml.slot == unsafe.Pointer(slot) {
				return
			}
			copyListHeader(unsafe.Pointer(slot), ml.slot, fd.Kind())
			return
		}
		m.Clear(fd)
		dst := &mutableList{shared: sh, slot: unsafe.Pointer(slot), fd: fd, elemTy: f.Message}
		for i := range src.Len() {
			dst.Append(src.Get(i))
		}
		return
	}

	// Message / Group field (singular, optional, or oneof).
	if fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
		sub := v.Message()
		if !sub.IsValid() {
			panic(fmt.Sprintf("hyperpb: cannot Set invalid message on field %s", fd.FullName()))
		}
		if sub.Descriptor() != fd.Message() {
			panic(fmt.Sprintf("hyperpb: type mismatch on field %s: got %s, want %s", fd.FullName(), sub.Descriptor().FullName(), fd.Message().FullName()))
		}
		adopted := adoptMessage(sh, f.Message, sub)
		p := getMutableField[*dynamic.Message](dm, f.Offset)
		xunsafe.StoreNoWB(p, adopted)
		if f.Offset.Number != 0 {
			xunsafe.ByteStore(dm, f.Offset.Bit, f.Offset.Number)
		}
		return
	}

	// Scalar field (singular, optional, or oneof).
	isOneof := f.Offset.Number != 0
	hasPres := fd.HasPresence() && !isOneof

	switch fd.Kind() {
	case protoreflect.BoolKind:
		b := mustBool(v)
		if isOneof {
			*getMutableField[byte](dm, f.Offset) = boolByte(b)
			xunsafe.ByteStore(dm, f.Offset.Bit, f.Offset.Number)
		} else if hasPres {
			dm.SetBit(f.Offset.Bit, true)
			dm.SetBit(f.Offset.Bit+1, b)
		} else {
			dm.SetBit(f.Offset.Bit, b)
		}
		return

	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		*getMutableField[int32](dm, f.Offset) = mustInt32(v)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		*getMutableField[uint32](dm, f.Offset) = mustUint32(v)
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		*getMutableField[int64](dm, f.Offset) = mustInt64(v)
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		*getMutableField[uint64](dm, f.Offset) = mustUint64(v)
	case protoreflect.FloatKind:
		*getMutableField[uint32](dm, f.Offset) = math.Float32bits(mustFloat32(v))
	case protoreflect.DoubleKind:
		*getMutableField[uint64](dm, f.Offset) = math.Float64bits(mustFloat64(v))
	case protoreflect.EnumKind:
		*getMutableField[protoreflect.EnumNumber](dm, f.Offset) = mustEnum(v)
	case protoreflect.StringKind:
		*getMutableField[zc.Range](dm, f.Offset) = zc.AllocString(sh.Arena(), mustString(v))
	case protoreflect.BytesKind:
		*getMutableField[zc.Range](dm, f.Offset) = zc.AllocBytes(sh.Arena(), mustBytes(v))
	default:
		panic(fmt.Sprintf("hyperpb: unsupported field kind %v", fd.Kind()))
	}

	if isOneof {
		xunsafe.ByteStore(dm, f.Offset.Bit, f.Offset.Number)
	} else if hasPres {
		dm.SetBit(f.Offset.Bit, true)
	}
}

// Mutable returns a mutable reference to a composite field (Message, List, or Map).
//
// Mutable implements [protoreflect.Message].
func (m *Message) Mutable(fd protoreflect.FieldDescriptor) protoreflect.Value {
	f := m.checkValidAndField(fd)
	dm := &m.impl
	sh := dm.Shared

	switch {
	case fd.IsMap():
		pp := getMutableField[*byte](dm, f.Offset)
		return protoreflect.ValueOfMap(&mutableMap{
			shared: sh,
			slot:   pp,
			fd:     fd,
			valTy:  f.Message,
		})

	case fd.IsList():
		slot := getMutableField[byte](dm, f.Offset)
		return protoreflect.ValueOfList(&mutableList{
			shared: sh,
			slot:   unsafe.Pointer(slot),
			fd:     fd,
			elemTy: f.Message,
		})

	case fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind:
		p := getMutableField[*dynamic.Message](dm, f.Offset)
		if f.Offset.Number != 0 {
			if xunsafe.ByteLoad[uint32](dm, f.Offset.Bit) != f.Offset.Number || *p == nil {
				sub := sh.New(f.Message)
				xunsafe.StoreNoWB(p, sub)
				xunsafe.ByteStore(dm, f.Offset.Bit, f.Offset.Number)
			}
		} else if *p == nil {
			sub := sh.New(f.Message)
			xunsafe.StoreNoWB(p, sub)
		}
		return protoreflect.ValueOfMessage((*p).ProtoReflect())

	default:
		panic(fmt.Sprintf("hyperpb: cannot call Mutable on non-composite field %s", fd.FullName()))
	}
}

// NewField returns a newly allocated, empty, mutable value for field fd.
//
// NewField implements [protoreflect.Message].
func (m *Message) NewField(fd protoreflect.FieldDescriptor) protoreflect.Value {
	f := m.checkValidAndField(fd)
	sh := m.impl.Shared
	a := sh.Arena()

	switch {
	case fd.IsMap():
		slot := xunsafe.Cast[*byte](a.Alloc(int(unsafe.Sizeof((*byte)(nil)))))
		return protoreflect.ValueOfMap(&mutableMap{
			shared: sh,
			slot:   slot,
			fd:     fd,
			valTy:  f.Message,
		})
	case fd.IsList():
		sz := listHeaderSize(fd.Kind())
		slot := unsafe.Pointer(a.Alloc(sz))
		return protoreflect.ValueOfList(&mutableList{
			shared: sh,
			slot:   slot,
			fd:     fd,
			elemTy: f.Message,
		})
	case fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind:
		return protoreflect.ValueOfMessage(sh.New(f.Message).ProtoReflect())
	default:
		return fd.Default()
	}
}

// SetUnknown replaces the unknown fields of m with a copy of raw in m's arena.
//
// SetUnknown implements [protoreflect.Message].
func (m *Message) SetUnknown(raw protoreflect.RawFields) {
	if !m.IsValid() {
		panic("hyperpb: cannot call SetUnknown on invalid Message")
	}
	if len(raw) == 0 {
		if cold := m.impl.Cold(); cold != nil {
			cold.Unknown = slice.Slice[zc.Range]{}
		}
		return
	}
	cold := m.impl.MutableCold()
	r := zc.AllocBytes(m.impl.Shared.Arena(), raw)
	cold.Unknown = slice.Of(m.impl.Shared.Arena(), r)
}

const maxAdoptDepth = 10000

// adoptMessage guarantees that the returned *dynamic.Message lives in sh's arena
// (zero-copy if already in sh with matching type; deep-copied into sh otherwise).
func adoptMessage(sh *dynamic.Shared, ty *tdp.Type, src protoreflect.Message) *dynamic.Message {
	return adoptMessageDepth(sh, ty, src, 0)
}

func adoptMessageDepth(sh *dynamic.Shared, ty *tdp.Type, src protoreflect.Message, depth int) *dynamic.Message {
	if hm, ok := src.(*Message); ok && hm.impl.Shared == sh && hm.impl.Type() == ty {
		return &hm.impl
	}
	if depth >= maxAdoptDepth {
		panic("hyperpb: exceeded max recursion depth while adopting message (possible cycle)")
	}
	dst := sh.New(ty)
	dstMsg := wrapMessage(dst)
	copyProtoMessageDepth(dstMsg, src, depth+1)
	return dst
}

func copyProtoMessageDepth(dst *Message, src protoreflect.Message, depth int) {
	sh := dst.impl.Shared
	src.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		// Map field descriptor by index/number on dst's descriptor to support
		// copying from any protoreflect.Message implementation.
		dstFD := dst.Descriptor().Fields().ByNumber(fd.Number())
		if dstFD == nil {
			dstFD = fd
		}
		f := dst.checkValidAndField(dstFD)
		switch {
		case dstFD.IsMap() && dstFD.MapValue().Kind() == protoreflect.MessageKind:
			srcMap := v.Map()
			pp := getMutableField[*byte](&dst.impl, f.Offset)
			xunsafe.StoreNoWB(pp, (*byte)(nil))
			dm := &mutableMap{shared: sh, slot: pp, fd: dstFD, valTy: f.Message}
			srcMap.Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				sub := mv.Message()
				adopted := adoptMessageDepth(sh, f.Message, sub, depth)
				dm.Set(k, protoreflect.ValueOfMessage(wrapMessage(adopted)))
				return true
			})
		case dstFD.IsList() && (dstFD.Kind() == protoreflect.MessageKind || dstFD.Kind() == protoreflect.GroupKind):
			srcList := v.List()
			dst.Clear(dstFD)
			slot := getMutableField[byte](&dst.impl, f.Offset)
			dl := &mutableList{shared: sh, slot: unsafe.Pointer(slot), fd: dstFD, elemTy: f.Message}
			for i := range srcList.Len() {
				adopted := adoptMessageDepth(sh, f.Message, srcList.Get(i).Message(), depth)
				dl.Append(protoreflect.ValueOfMessage(wrapMessage(adopted)))
			}
		case !dstFD.IsList() && !dstFD.IsMap() && (dstFD.Kind() == protoreflect.MessageKind || dstFD.Kind() == protoreflect.GroupKind):
			adopted := adoptMessageDepth(sh, f.Message, v.Message(), depth)
			p := getMutableField[*dynamic.Message](&dst.impl, f.Offset)
			xunsafe.StoreNoWB(p, adopted)
			if f.Offset.Number != 0 {
				xunsafe.ByteStore(&dst.impl, f.Offset.Bit, f.Offset.Number)
			}
		default:
			dst.Set(dstFD, v)
		}
		return true
	})
	if unk := src.GetUnknown(); len(unk) > 0 {
		dst.SetUnknown(unk)
	}
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

func mustBool(v protoreflect.Value) bool                    { return v.Bool() }
func mustInt32(v protoreflect.Value) int32                  { return xprotoreflect.GetInt[int32](v) }
func mustInt64(v protoreflect.Value) int64                  { return xprotoreflect.GetInt[int64](v) }
func mustUint32(v protoreflect.Value) uint32                { return xprotoreflect.GetInt[uint32](v) }
func mustUint64(v protoreflect.Value) uint64                { return xprotoreflect.GetInt[uint64](v) }
func mustFloat32(v protoreflect.Value) float32              { return xprotoreflect.GetFloat32(v) }
func mustFloat64(v protoreflect.Value) float64              { return xprotoreflect.GetFloat64(v) }
func mustEnum(v protoreflect.Value) protoreflect.EnumNumber { return xprotoreflect.GetInt[protoreflect.EnumNumber](v) }
func mustString(v protoreflect.Value) string                { return xprotoreflect.GetString(v) }
func mustBytes(v protoreflect.Value) []byte                 { return v.Bytes() }

func defaultElemValue(fd protoreflect.FieldDescriptor) protoreflect.Value {
	if fd.Kind() == protoreflect.EnumKind {
		return protoreflect.ValueOfEnum(fd.Enum().Values().Get(0).Number())
	}
	return zeroScalarValue(fd.Kind())
}

// emptyList is an invalid, read-only empty protoreflect.List that still knows
// its element descriptor/type so NewElement() conforms to protoreflect.
type emptyList struct {
	fd     protoreflect.FieldDescriptor
	elemTy *tdp.Type
}

var _ protoreflect.List = emptyList{}

func (emptyList) IsValid() bool                         { return false }
func (emptyList) Len() int                              { return 0 }
func (emptyList) Get(n int) protoreflect.Value          { _ = []byte{}[n]; return protoreflect.Value{} }
func (emptyList) Set(int, protoreflect.Value)           { panic("hyperpb: cannot Set on read-only empty list") }
func (emptyList) Append(protoreflect.Value)             { panic("hyperpb: cannot Append to read-only empty list") }
func (emptyList) AppendMutable() protoreflect.Value     { panic("hyperpb: cannot AppendMutable on read-only empty list") }
func (emptyList) Truncate(int)                          { panic("hyperpb: cannot Truncate read-only empty list") }
func (e emptyList) NewElement() protoreflect.Value {
	if e.fd.Kind() == protoreflect.MessageKind || e.fd.Kind() == protoreflect.GroupKind {
		return protoreflect.ValueOfMessage(NewMessage(wrapType(e.elemTy)))
	}
	return defaultElemValue(e.fd)
}

// emptyMap is an invalid, read-only empty protoreflect.Map that still knows
// its value descriptor/type so NewValue() conforms to protoreflect.
type emptyMap struct {
	fd    protoreflect.FieldDescriptor
	valTy *tdp.Type
}

var _ protoreflect.Map = emptyMap{}

func (emptyMap) IsValid() bool                                          { return false }
func (emptyMap) Len() int                                               { return 0 }
func (emptyMap) Has(protoreflect.MapKey) bool                           { return false }
func (emptyMap) Get(protoreflect.MapKey) protoreflect.Value             { return protoreflect.Value{} }
func (emptyMap) Range(func(protoreflect.MapKey, protoreflect.Value) bool) {}
func (emptyMap) Clear(protoreflect.MapKey)                              {}
func (emptyMap) Set(protoreflect.MapKey, protoreflect.Value)            { panic("hyperpb: cannot Set on read-only empty map") }
func (emptyMap) Mutable(protoreflect.MapKey) protoreflect.Value         { panic("hyperpb: cannot Mutable on read-only empty map") }
func (e emptyMap) NewValue() protoreflect.Value {
	vf := e.fd.MapValue()
	if vf.Kind() == protoreflect.MessageKind {
		return protoreflect.ValueOfMessage(NewMessage(wrapType(e.valTy)))
	}
	return defaultElemValue(vf)
}

func zeroScalarValue(k protoreflect.Kind) protoreflect.Value {
	switch k {
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(false)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32(0)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(0)
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(0)
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(0)
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32(0)
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(0)
	case protoreflect.EnumKind:
		return protoreflect.ValueOfEnum(0)
	case protoreflect.StringKind:
		return protoreflect.ValueOfString("")
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes(nil)
	default:
		return protoreflect.Value{}
	}
}

func listHeaderSize(k protoreflect.Kind) int {
	switch k {
	case protoreflect.StringKind:
		return int(unsafe.Sizeof(repeated.Strings{}))
	case protoreflect.BytesKind:
		return int(unsafe.Sizeof(repeated.Bytes{}))
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return int(unsafe.Sizeof(repeated.Messages[dynamic.Message]{}))
	case protoreflect.BoolKind:
		return int(unsafe.Sizeof(repeated.Bools{}))
	default:
		return int(unsafe.Sizeof(repeated.Scalars[byte, uint64]{}))
	}
}

func copyListHeader(dst, src unsafe.Pointer, k protoreflect.Kind) {
	sz := listHeaderSize(k)
	copy(unsafe.Slice((*byte)(dst), sz), unsafe.Slice((*byte)(src), sz))
}

// =========================================================================
// Mutable protoreflect.List backed directly by hyperpb's arena repeated.*
// =========================================================================

type mutableList struct {
	shared *dynamic.Shared
	slot   unsafe.Pointer
	fd     protoreflect.FieldDescriptor
	elemTy *tdp.Type
}

var _ protoreflect.List = (*mutableList)(nil)

func (l *mutableList) IsValid() bool { return l != nil && l.slot != nil }

func (l *mutableList) Len() int {
	switch l.fd.Kind() {
	case protoreflect.StringKind:
		return (*repeated.Strings)(l.slot).Len()
	case protoreflect.BytesKind:
		return (*repeated.Bytes)(l.slot).Len()
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return (*repeated.Messages[dynamic.Message])(l.slot).Len()
	case protoreflect.BoolKind:
		return (*repeated.Bools)(l.slot).Len()
	default:
		return (*repeated.Scalars[byte, uint64])(l.slot).Len()
	}
}

func (l *mutableList) Get(i int) protoreflect.Value {
	switch l.fd.Kind() {
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool((*repeated.Bools)(l.slot).Get(i))
	case protoreflect.Int32Kind:
		return protoreflect.ValueOfInt32((*repeated.Scalars[byte, int32])(l.slot).Get(i))
	case protoreflect.Uint32Kind:
		return protoreflect.ValueOfUint32((*repeated.Scalars[byte, uint32])(l.slot).Get(i))
	case protoreflect.Sint32Kind:
		return protoreflect.ValueOfInt32((*repeated.Zigzags[byte, int32])(l.slot).Get(i))
	case protoreflect.Int64Kind:
		return protoreflect.ValueOfInt64((*repeated.Scalars[byte, int64])(l.slot).Get(i))
	case protoreflect.Uint64Kind:
		return protoreflect.ValueOfUint64((*repeated.Scalars[byte, uint64])(l.slot).Get(i))
	case protoreflect.Sint64Kind:
		return protoreflect.ValueOfInt64((*repeated.Zigzags[byte, int64])(l.slot).Get(i))
	case protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32((*repeated.Scalars[uint32, uint32])(l.slot).Get(i))
	case protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32((*repeated.Scalars[int32, int32])(l.slot).Get(i))
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32((*repeated.Scalars[float32, float32])(l.slot).Get(i))
	case protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64((*repeated.Scalars[uint64, uint64])(l.slot).Get(i))
	case protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64((*repeated.Scalars[int64, int64])(l.slot).Get(i))
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64((*repeated.Scalars[float64, float64])(l.slot).Get(i))
	case protoreflect.EnumKind:
		return protoreflect.ValueOfEnum((*repeated.Scalars[byte, protoreflect.EnumNumber])(l.slot).Get(i))
	case protoreflect.StringKind:
		return protoreflect.ValueOfString((*repeated.Strings)(l.slot).Get(i))
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes((*repeated.Bytes)(l.slot).Get(i))
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return protoreflect.ValueOfMessage((*repeated.Messages[dynamic.Message])(l.slot).Get(i).ProtoReflect())
	default:
		panic(fmt.Sprintf("hyperpb: unsupported list kind %v", l.fd.Kind()))
	}
}

func (l *mutableList) Set(i int, v protoreflect.Value) {
	if !v.IsValid() {
		panic("hyperpb: cannot Set invalid element in list")
	}
	a := l.shared.Arena()
	switch l.fd.Kind() {
	case protoreflect.BoolKind:
		p := (*repeated.Bools)(l.slot)
		ensureArenaBools(a, p)
		slice.CastUntyped[byte](p.Raw).Raw()[i] = boolByte(mustBool(v))
	case protoreflect.Int32Kind:
		setScalarList[byte, int32](a, (*repeated.Scalars[byte, int32])(l.slot), i, mustInt32(v))
	case protoreflect.Uint32Kind:
		setScalarList[byte, uint32](a, (*repeated.Scalars[byte, uint32])(l.slot), i, mustUint32(v))
	case protoreflect.Sint32Kind:
		setZigzagList32(a, (*repeated.Zigzags[byte, uint32])(l.slot), i, mustInt32(v))
	case protoreflect.Int64Kind:
		setScalarList[byte, int64](a, (*repeated.Scalars[byte, int64])(l.slot), i, mustInt64(v))
	case protoreflect.Uint64Kind:
		setScalarList[byte, uint64](a, (*repeated.Scalars[byte, uint64])(l.slot), i, mustUint64(v))
	case protoreflect.Sint64Kind:
		setZigzagList64(a, (*repeated.Zigzags[byte, uint64])(l.slot), i, mustInt64(v))
	case protoreflect.Fixed32Kind:
		setScalarList[uint32, uint32](a, (*repeated.Scalars[uint32, uint32])(l.slot), i, mustUint32(v))
	case protoreflect.Sfixed32Kind:
		setScalarList[int32, int32](a, (*repeated.Scalars[int32, int32])(l.slot), i, mustInt32(v))
	case protoreflect.FloatKind:
		setScalarList[float32, float32](a, (*repeated.Scalars[float32, float32])(l.slot), i, mustFloat32(v))
	case protoreflect.Fixed64Kind:
		setScalarList[uint64, uint64](a, (*repeated.Scalars[uint64, uint64])(l.slot), i, mustUint64(v))
	case protoreflect.Sfixed64Kind:
		setScalarList[int64, int64](a, (*repeated.Scalars[int64, int64])(l.slot), i, mustInt64(v))
	case protoreflect.DoubleKind:
		setScalarList[float64, float64](a, (*repeated.Scalars[float64, float64])(l.slot), i, mustFloat64(v))
	case protoreflect.EnumKind:
		setScalarList[byte, protoreflect.EnumNumber](a, (*repeated.Scalars[byte, protoreflect.EnumNumber])(l.slot), i, mustEnum(v))
	case protoreflect.StringKind:
		p := (*repeated.Strings)(l.slot)
		p.Raw.Raw()[i] = zc.AllocString(a, mustString(v))
	case protoreflect.BytesKind:
		p := (*repeated.Bytes)(l.slot)
		p.Raw.Raw()[i] = zc.AllocBytes(a, mustBytes(v))
	case protoreflect.MessageKind, protoreflect.GroupKind:
		sub := v.Message()
		if !sub.IsValid() {
			panic("hyperpb: cannot Set invalid message in repeated field")
		}
		if sub.Descriptor() != l.fd.Message() {
			panic(fmt.Sprintf("hyperpb: list element message type mismatch: got %s, want %s", sub.Descriptor().FullName(), l.fd.Message().FullName()))
		}
		p := (*repeated.Messages[dynamic.Message])(l.slot)
		ensureOutlinedMessages(a, p)
		adopted := adoptMessage(l.shared, l.elemTy, sub)
		s := slice.CastUntyped[xunsafe.Addr[dynamic.Message]](p.Raw)
		s.Raw()[i] = xunsafe.AddrOf(adopted)
	}
}

func (l *mutableList) Append(v protoreflect.Value) {
	if !v.IsValid() {
		panic("hyperpb: cannot Append invalid element to list")
	}
	a := l.shared.Arena()
	switch l.fd.Kind() {
	case protoreflect.BoolKind:
		p := (*repeated.Bools)(l.slot)
		ensureArenaBools(a, p)
		s := slice.CastUntyped[byte](p.Raw).AppendOne(a, boolByte(mustBool(v)))
		p.Raw = s.Addr().Untyped()
	case protoreflect.Int32Kind:
		appendScalarList[byte, int32](a, (*repeated.Scalars[byte, int32])(l.slot), mustInt32(v))
	case protoreflect.Uint32Kind:
		appendScalarList[byte, uint32](a, (*repeated.Scalars[byte, uint32])(l.slot), mustUint32(v))
	case protoreflect.Sint32Kind:
		appendZigzagList32(a, (*repeated.Zigzags[byte, uint32])(l.slot), mustInt32(v))
	case protoreflect.Int64Kind:
		appendScalarList[byte, int64](a, (*repeated.Scalars[byte, int64])(l.slot), mustInt64(v))
	case protoreflect.Uint64Kind:
		appendScalarList[byte, uint64](a, (*repeated.Scalars[byte, uint64])(l.slot), mustUint64(v))
	case protoreflect.Sint64Kind:
		appendZigzagList64(a, (*repeated.Zigzags[byte, uint64])(l.slot), mustInt64(v))
	case protoreflect.Fixed32Kind:
		appendScalarList[uint32, uint32](a, (*repeated.Scalars[uint32, uint32])(l.slot), mustUint32(v))
	case protoreflect.Sfixed32Kind:
		appendScalarList[int32, int32](a, (*repeated.Scalars[int32, int32])(l.slot), mustInt32(v))
	case protoreflect.FloatKind:
		appendScalarList[float32, float32](a, (*repeated.Scalars[float32, float32])(l.slot), mustFloat32(v))
	case protoreflect.Fixed64Kind:
		appendScalarList[uint64, uint64](a, (*repeated.Scalars[uint64, uint64])(l.slot), mustUint64(v))
	case protoreflect.Sfixed64Kind:
		appendScalarList[int64, int64](a, (*repeated.Scalars[int64, int64])(l.slot), mustInt64(v))
	case protoreflect.DoubleKind:
		appendScalarList[float64, float64](a, (*repeated.Scalars[float64, float64])(l.slot), mustFloat64(v))
	case protoreflect.EnumKind:
		appendScalarList[byte, protoreflect.EnumNumber](a, (*repeated.Scalars[byte, protoreflect.EnumNumber])(l.slot), mustEnum(v))
	case protoreflect.StringKind:
		p := (*repeated.Strings)(l.slot)
		p.Raw = p.Raw.AppendOne(a, zc.AllocString(a, mustString(v)))
	case protoreflect.BytesKind:
		p := (*repeated.Bytes)(l.slot)
		p.Raw = p.Raw.AppendOne(a, zc.AllocBytes(a, mustBytes(v)))
	case protoreflect.MessageKind, protoreflect.GroupKind:
		sub := v.Message()
		if !sub.IsValid() {
			panic("hyperpb: cannot Append invalid message to repeated field")
		}
		if sub.Descriptor() != l.fd.Message() {
			panic(fmt.Sprintf("hyperpb: list element message type mismatch: got %s, want %s", sub.Descriptor().FullName(), l.fd.Message().FullName()))
		}
		p := (*repeated.Messages[dynamic.Message])(l.slot)
		ensureOutlinedMessages(a, p)
		adopted := adoptMessage(l.shared, l.elemTy, sub)
		s := slice.CastUntyped[xunsafe.Addr[dynamic.Message]](p.Raw).AppendOne(a, xunsafe.AddrOf(adopted))
		p.Raw = s.Addr().Untyped()
	}
}

func (l *mutableList) AppendMutable() protoreflect.Value {
	if l.fd.Kind() != protoreflect.MessageKind && l.fd.Kind() != protoreflect.GroupKind {
		panic(fmt.Sprintf("hyperpb: cannot call AppendMutable on non-message list %s", l.fd.FullName()))
	}
	a := l.shared.Arena()
	p := (*repeated.Messages[dynamic.Message])(l.slot)
	ensureOutlinedMessages(a, p)
	sub := l.shared.New(l.elemTy)
	s := slice.CastUntyped[xunsafe.Addr[dynamic.Message]](p.Raw).AppendOne(a, xunsafe.AddrOf(sub))
	p.Raw = s.Addr().Untyped()
	return protoreflect.ValueOfMessage(sub.ProtoReflect())
}

func (l *mutableList) Truncate(n int) {
	cur := l.Len()
	if n < 0 || n > cur {
		panic(fmt.Sprintf("hyperpb: list Truncate(%d) out of range [0:%d]", n, cur))
	}
	switch l.fd.Kind() {
	case protoreflect.StringKind:
		p := (*repeated.Strings)(l.slot)
		p.Raw = p.Raw.SetLen(n)
	case protoreflect.BytesKind:
		p := (*repeated.Bytes)(l.slot)
		p.Raw = p.Raw.SetLen(n)
	case protoreflect.MessageKind, protoreflect.GroupKind:
		p := (*repeated.Messages[dynamic.Message])(l.slot)
		if p.Stride != 0 {
			p.Raw.Len = uint32(n) * p.Stride
		} else {
			p.Raw.Len = uint32(n)
		}
	case protoreflect.BoolKind:
		p := (*repeated.Bools)(l.slot)
		p.Raw.Len = uint32(n)
	default:
		p := (*repeated.Scalars[byte, uint64])(l.slot)
		p.Raw.Len = uint32(n)
	}
}

func (l *mutableList) NewElement() protoreflect.Value {
	if l.fd.Kind() == protoreflect.MessageKind || l.fd.Kind() == protoreflect.GroupKind {
		return protoreflect.ValueOfMessage(l.shared.New(l.elemTy).ProtoReflect())
	}
	return defaultElemValue(l.fd)
}

// --- Copy-on-write helpers for repeated.* slices -------------------------

func ensureArenaBools(a *arena.Arena, p *repeated.Bools) {
	if !p.Raw.OffArena() {
		return
	}
	borrow := slice.CastUntyped[byte](p.Raw).Raw()
	s := slice.Make[byte](a, len(borrow))
	copy(s.Raw(), borrow)
	p.Raw = s.Addr().Untyped()
}

func ensureArenaScalars[ZC, E tdp.Number](a *arena.Arena, p *repeated.Scalars[ZC, E]) {
	if !p.IsZC() {
		return
	}
	borrow := slice.CastUntyped[ZC](p.Raw).Raw()
	s := slice.Make[E](a, len(borrow))
	dst := s.Raw()
	for i, v := range borrow {
		dst[i] = E(v)
	}
	p.Raw = s.Addr().Untyped()
}

func setScalarList[ZC, E tdp.Number](a *arena.Arena, p *repeated.Scalars[ZC, E], i int, v E) {
	ensureArenaScalars(a, p)
	slice.CastUntyped[E](p.Raw).Raw()[i] = v
}

func appendScalarList[ZC, E tdp.Number](a *arena.Arena, p *repeated.Scalars[ZC, E], v E) {
	ensureArenaScalars(a, p)
	s := slice.CastUntyped[E](p.Raw).AppendOne(a, v)
	p.Raw = s.Addr().Untyped()
}

func setZigzagList32(a *arena.Arena, p *repeated.Zigzags[byte, uint32], i int, v int32) {
	if p.IsZC() {
		borrow := slice.CastUntyped[byte](p.Raw).Raw()
		s := slice.Make[uint32](a, len(borrow))
		dst := s.Raw()
		for j, b := range borrow {
			dst[j] = uint32(b)
		}
		p.Raw = s.Addr().Untyped()
	}
	slice.CastUntyped[uint32](p.Raw).Raw()[i] = zigzag.Encode32(v)
}

func appendZigzagList32(a *arena.Arena, p *repeated.Zigzags[byte, uint32], v int32) {
	if p.IsZC() {
		borrow := slice.CastUntyped[byte](p.Raw).Raw()
		s := slice.Make[uint32](a, len(borrow))
		dst := s.Raw()
		for j, b := range borrow {
			dst[j] = uint32(b)
		}
		p.Raw = s.Addr().Untyped()
	}
	s := slice.CastUntyped[uint32](p.Raw).AppendOne(a, zigzag.Encode32(v))
	p.Raw = s.Addr().Untyped()
}

func setZigzagList64(a *arena.Arena, p *repeated.Zigzags[byte, uint64], i int, v int64) {
	if p.IsZC() {
		borrow := slice.CastUntyped[byte](p.Raw).Raw()
		s := slice.Make[uint64](a, len(borrow))
		dst := s.Raw()
		for j, b := range borrow {
			dst[j] = uint64(b)
		}
		p.Raw = s.Addr().Untyped()
	}
	slice.CastUntyped[uint64](p.Raw).Raw()[i] = zigzag.Encode64(v)
}

func appendZigzagList64(a *arena.Arena, p *repeated.Zigzags[byte, uint64], v int64) {
	if p.IsZC() {
		borrow := slice.CastUntyped[byte](p.Raw).Raw()
		s := slice.Make[uint64](a, len(borrow))
		dst := s.Raw()
		for j, b := range borrow {
			dst[j] = uint64(b)
		}
		p.Raw = s.Addr().Untyped()
	}
	s := slice.CastUntyped[uint64](p.Raw).AppendOne(a, zigzag.Encode64(v))
	p.Raw = s.Addr().Untyped()
}

func ensureOutlinedMessages(a *arena.Arena, p *repeated.Messages[dynamic.Message]) {
	if p.Stride == 0 {
		return
	}
	n := p.Len()
	s := slice.Make[xunsafe.Addr[dynamic.Message]](a, n)
	base := p.Raw.Ptr.AssertValid()
	stride := int(p.Stride)
	dst := s.Raw()
	for i := range n {
		elem := xunsafe.ByteAdd[dynamic.Message](base, i*stride)
		dst[i] = xunsafe.AddrOf(elem)
	}
	p.Raw = s.Addr().Untyped()
	p.Stride = 0
}

// =========================================================================
// Mutable protoreflect.Map backed directly by hyperpb's arena swiss.Table
// =========================================================================

type mutableMap struct {
	shared *dynamic.Shared
	slot   **byte
	fd     protoreflect.FieldDescriptor
	valTy  *tdp.Type
}

var _ protoreflect.Map = (*mutableMap)(nil)

func (m *mutableMap) IsValid() bool { return m != nil && m.slot != nil }

func (m *mutableMap) keyKind() protoreflect.Kind { return m.fd.MapKey().Kind() }
func (m *mutableMap) valKind() protoreflect.Kind { return m.fd.MapValue().Kind() }

func (m *mutableMap) Len() int {
	ptr := *m.slot
	if ptr == nil {
		return 0
	}
	// swiss.Table.len is the first uint32 in every Table[K, V].
	return int((*swiss.Table[uint8, uint8])(unsafe.Pointer(ptr)).Len())
}

func (m *mutableMap) Has(k protoreflect.MapKey) bool {
	return m.Get(k).IsValid()
}

func (m *mutableMap) Get(k protoreflect.MapKey) protoreflect.Value {
	if !k.IsValid() || *m.slot == nil {
		return protoreflect.Value{}
	}
	kw, vw := kindStorageWidth(m.keyKind()), kindStorageWidth(m.valKind())
	raw, ok := m.lookupRaw(kw, vw, k)
	if !ok {
		return protoreflect.Value{}
	}
	src := (*swiss.Table[uint8, uint8])(unsafe.Pointer(*m.slot)).Scratch
	return decodeMapVal(m.valKind(), src, raw)
}

func (m *mutableMap) Range(f func(protoreflect.MapKey, protoreflect.Value) bool) {
	if *m.slot == nil {
		return
	}
	kw, vw := kindStorageWidth(m.keyKind()), kindStorageWidth(m.valKind())
	m.rangeRaw(kw, vw, f)
}

func (m *mutableMap) Clear(k protoreflect.MapKey) {
	if !k.IsValid() || *m.slot == nil {
		return
	}
	kw, vw := kindStorageWidth(m.keyKind()), kindStorageWidth(m.valKind())
	m.deleteRaw(kw, vw, k)
}

func (m *mutableMap) Set(k protoreflect.MapKey, v protoreflect.Value) {
	if !k.IsValid() {
		panic(fmt.Sprintf("hyperpb: cannot Set invalid map key on %s", m.fd.FullName()))
	}
	if !v.IsValid() {
		panic(fmt.Sprintf("hyperpb: cannot Set invalid map value on %s", m.fd.FullName()))
	}
	rawVal := encodeMapVal(m.shared, m.valTy, m.valKind(), v)
	kw, vw := kindStorageWidth(m.keyKind()), kindStorageWidth(m.valKind())
	m.setRaw(kw, vw, k, rawVal)
}

func (m *mutableMap) Mutable(k protoreflect.MapKey) protoreflect.Value {
	if m.valKind() != protoreflect.MessageKind {
		panic(fmt.Sprintf("hyperpb: cannot call Map.Mutable on non-message map %s", m.fd.FullName()))
	}
	if !k.IsValid() {
		panic(fmt.Sprintf("hyperpb: invalid map key on %s", m.fd.FullName()))
	}
	kw, vw := kindStorageWidth(m.keyKind()), kindStorageWidth(m.valKind())
	if *m.slot != nil {
		if raw, ok := m.lookupRaw(kw, vw, k); ok {
			sub := xunsafe.Addr[dynamic.Message](raw).AssertValid()
			if sub != nil {
				return protoreflect.ValueOfMessage(sub.ProtoReflect())
			}
		}
	}
	sub := m.shared.New(m.valTy)
	m.setRaw(kw, vw, k, uint64(xunsafe.AddrOf(sub)))
	return protoreflect.ValueOfMessage(sub.ProtoReflect())
}

func (m *mutableMap) NewValue() protoreflect.Value {
	if m.valKind() == protoreflect.MessageKind {
		return protoreflect.ValueOfMessage(m.shared.New(m.valTy).ProtoReflect())
	}
	return defaultElemValue(m.fd.MapValue())
}

// --- Typed swiss.Table dispatch across the 9 physical (K, V) widths ------

func (m *mutableMap) lookupRaw(kw, vw uint8, k protoreflect.MapKey) (uint64, bool) {
	ptr := unsafe.Pointer(*m.slot)
	switch kw<<4 | vw {
	case 0x11:
		return swissLookup[uint8, uint8]((*swiss.Table[uint8, uint8])(ptr), m.keyKind(), k)
	case 0x14:
		return swissLookup[uint8, uint32]((*swiss.Table[uint8, uint32])(ptr), m.keyKind(), k)
	case 0x18:
		return swissLookup[uint8, uint64]((*swiss.Table[uint8, uint64])(ptr), m.keyKind(), k)
	case 0x41:
		return swissLookup[uint32, uint8]((*swiss.Table[uint32, uint8])(ptr), m.keyKind(), k)
	case 0x44:
		return swissLookup[uint32, uint32]((*swiss.Table[uint32, uint32])(ptr), m.keyKind(), k)
	case 0x48:
		return swissLookup[uint32, uint64]((*swiss.Table[uint32, uint64])(ptr), m.keyKind(), k)
	case 0x81:
		return swissLookup[uint64, uint8]((*swiss.Table[uint64, uint8])(ptr), m.keyKind(), k)
	case 0x84:
		return swissLookup[uint64, uint32]((*swiss.Table[uint64, uint32])(ptr), m.keyKind(), k)
	case 0x88:
		return swissLookup[uint64, uint64]((*swiss.Table[uint64, uint64])(ptr), m.keyKind(), k)
	}
	return 0, false
}

func swissLookup[K swiss.Key, V swiss.Key](t *swiss.Table[K, V], kk protoreflect.Kind, k protoreflect.MapKey) (uint64, bool) {
	var vp *V
	if kk == protoreflect.StringKind {
		ks, ok := xprotoreflect.TryGetString(k.Value())
		if !ok {
			return 0, false
		}
		src := t.Scratch
		vp = t.LookupFunc(xunsafe.StringToSlice[[]byte](ks), func(r K) []byte {
			return zc.Range(r).Bytes(src)
		})
	} else {
		rawKey, ok := tryEncodeMapKeyInt(kk, k)
		if !ok {
			return 0, false
		}
		vp = t.Lookup(K(rawKey))
	}
	if vp == nil {
		return 0, false
	}
	return uint64(*vp), true
}

func (m *mutableMap) deleteRaw(kw, vw uint8, k protoreflect.MapKey) {
	ptr := unsafe.Pointer(*m.slot)
	switch kw<<4 | vw {
	case 0x11:
		swissDelete[uint8, uint8]((*swiss.Table[uint8, uint8])(ptr), m.keyKind(), k)
	case 0x14:
		swissDelete[uint8, uint32]((*swiss.Table[uint8, uint32])(ptr), m.keyKind(), k)
	case 0x18:
		swissDelete[uint8, uint64]((*swiss.Table[uint8, uint64])(ptr), m.keyKind(), k)
	case 0x41:
		swissDelete[uint32, uint8]((*swiss.Table[uint32, uint8])(ptr), m.keyKind(), k)
	case 0x44:
		swissDelete[uint32, uint32]((*swiss.Table[uint32, uint32])(ptr), m.keyKind(), k)
	case 0x48:
		swissDelete[uint32, uint64]((*swiss.Table[uint32, uint64])(ptr), m.keyKind(), k)
	case 0x81:
		swissDelete[uint64, uint8]((*swiss.Table[uint64, uint8])(ptr), m.keyKind(), k)
	case 0x84:
		swissDelete[uint64, uint32]((*swiss.Table[uint64, uint32])(ptr), m.keyKind(), k)
	case 0x88:
		swissDelete[uint64, uint64]((*swiss.Table[uint64, uint64])(ptr), m.keyKind(), k)
	}
}

func swissDelete[K swiss.Key, V swiss.Key](t *swiss.Table[K, V], kk protoreflect.Kind, k protoreflect.MapKey) {
	if kk == protoreflect.StringKind {
		ks, ok := xprotoreflect.TryGetString(k.Value())
		if !ok {
			return
		}
		src := t.Scratch
		t.DeleteFunc(xunsafe.StringToSlice[[]byte](ks), func(r K) []byte {
			return zc.Range(r).Bytes(src)
		})
		return
	}
	rawKey, ok := tryEncodeMapKeyInt(kk, k)
	if !ok {
		return
	}
	t.Delete(K(rawKey))
}

func (m *mutableMap) setRaw(kw, vw uint8, k protoreflect.MapKey, rawVal uint64) {
	switch kw<<4 | vw {
	case 0x11:
		swissSet[uint8, uint8](m, k, uint8(rawVal))
	case 0x14:
		swissSet[uint8, uint32](m, k, uint32(rawVal))
	case 0x18:
		swissSet[uint8, uint64](m, k, rawVal)
	case 0x41:
		swissSet[uint32, uint8](m, k, uint8(rawVal))
	case 0x44:
		swissSet[uint32, uint32](m, k, uint32(rawVal))
	case 0x48:
		swissSet[uint32, uint64](m, k, rawVal)
	case 0x81:
		swissSet[uint64, uint8](m, k, uint8(rawVal))
	case 0x84:
		swissSet[uint64, uint32](m, k, uint32(rawVal))
	case 0x88:
		swissSet[uint64, uint64](m, k, rawVal)
	}
}

func swissSet[K swiss.Key, V swiss.Key](m *mutableMap, k protoreflect.MapKey, val V) {
	a := m.shared.Arena()
	kk := m.keyKind()
	t := (*swiss.Table[K, V])(unsafe.Pointer(*m.slot))

	var extract func(K) []byte
	var ks string
	if kk == protoreflect.StringKind {
		ks = mustString(k.Value())
		src := m.shared.Src
		if t != nil && t.Scratch != nil {
			src = t.Scratch
		}
		extract = func(r K) []byte { return zc.Range(r).Bytes(src) }

		// Fast in-place update when string key already exists (avoids re-allocating key).
		if t != nil {
			if existing := t.LookupFunc(xunsafe.StringToSlice[[]byte](ks), extract); existing != nil {
				*existing = val
				return
			}
		}
	}

	var key K
	if kk == protoreflect.StringKind {
		key = K(zc.AllocString(a, ks))
	} else {
		key = K(encodeMapKeyInt(kk, k))
	}

	if t == nil {
		size, _ := swiss.Layout[K, V](4)
		p := a.Alloc(size)
		t = xunsafe.Cast[swiss.Table[K, V]](p)
		t.Init(4, nil, extract)
		t.Scratch = m.shared.Src
		xunsafe.StoreNoWB(m.slot, p)
	}

	slot := t.Insert(key, extract)
	if slot == nil {
		newCap := max(t.Len()*2, 8)
		size, _ := swiss.Layout[K, V](newCap)
		p := a.Alloc(size)
		nt := xunsafe.Cast[swiss.Table[K, V]](p)
		nt.Scratch = t.Scratch
		nt.Init(newCap, t, extract)
		xunsafe.StoreNoWB(m.slot, p)
		slot = nt.Insert(key, extract)
	}
	*slot = val
}

func (m *mutableMap) rangeRaw(kw, vw uint8, f func(protoreflect.MapKey, protoreflect.Value) bool) {
	ptr := unsafe.Pointer(*m.slot)
	switch kw<<4 | vw {
	case 0x11:
		swissRange[uint8, uint8]((*swiss.Table[uint8, uint8])(ptr), m.keyKind(), m.valKind(), f)
	case 0x14:
		swissRange[uint8, uint32]((*swiss.Table[uint8, uint32])(ptr), m.keyKind(), m.valKind(), f)
	case 0x18:
		swissRange[uint8, uint64]((*swiss.Table[uint8, uint64])(ptr), m.keyKind(), m.valKind(), f)
	case 0x41:
		swissRange[uint32, uint8]((*swiss.Table[uint32, uint8])(ptr), m.keyKind(), m.valKind(), f)
	case 0x44:
		swissRange[uint32, uint32]((*swiss.Table[uint32, uint32])(ptr), m.keyKind(), m.valKind(), f)
	case 0x48:
		swissRange[uint32, uint64]((*swiss.Table[uint32, uint64])(ptr), m.keyKind(), m.valKind(), f)
	case 0x81:
		swissRange[uint64, uint8]((*swiss.Table[uint64, uint8])(ptr), m.keyKind(), m.valKind(), f)
	case 0x84:
		swissRange[uint64, uint32]((*swiss.Table[uint64, uint32])(ptr), m.keyKind(), m.valKind(), f)
	case 0x88:
		swissRange[uint64, uint64]((*swiss.Table[uint64, uint64])(ptr), m.keyKind(), m.valKind(), f)
	}
}

func swissRange[K swiss.Key, V swiss.Key](
	t *swiss.Table[K, V],
	kk, vk protoreflect.Kind,
	f func(protoreflect.MapKey, protoreflect.Value) bool,
) {
	src := t.Scratch
	for k, v := range t.All() {
		mk := decodeMapKey(kk, src, uint64(k))
		mv := decodeMapVal(vk, src, uint64(v))
		if !f(mk, mv) {
			return
		}
	}
}

func tryEncodeMapKeyInt(kk protoreflect.Kind, k protoreflect.MapKey) (uint64, bool) {
	v := k.Value()
	switch kk {
	case protoreflect.BoolKind:
		b, ok := xprotoreflect.TryGetBool(v)
		return uint64(boolByte(b)), ok
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		n, ok := xprotoreflect.TryGetInt[int32](v)
		return uint64(uint32(n)), ok
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		n, ok := xprotoreflect.TryGetInt[uint32](v)
		return uint64(n), ok
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		n, ok := xprotoreflect.TryGetInt[int64](v)
		return uint64(n), ok
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return xprotoreflect.TryGetInt[uint64](v)
	default:
		return 0, false
	}
}

func encodeMapKeyInt(kk protoreflect.Kind, k protoreflect.MapKey) uint64 {
	v := k.Value()
	switch kk {
	case protoreflect.BoolKind:
		return uint64(boolByte(mustBool(v)))
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return uint64(uint32(mustInt32(v)))
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return uint64(mustUint32(v))
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return uint64(mustInt64(v))
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return mustUint64(v)
	default:
		panic(fmt.Sprintf("hyperpb: invalid map key kind %v", kk))
	}
}

func decodeMapKey(kk protoreflect.Kind, src *byte, raw uint64) protoreflect.MapKey {
	switch kk {
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(raw != 0).MapKey()
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32(int32(raw)).MapKey()
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(uint32(raw)).MapKey()
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(int64(raw)).MapKey()
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(raw).MapKey()
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(zc.Range(raw).String(src)).MapKey()
	default:
		panic(fmt.Sprintf("hyperpb: invalid map key kind %v", kk))
	}
}

func encodeMapVal(sh *dynamic.Shared, valTy *tdp.Type, vk protoreflect.Kind, v protoreflect.Value) uint64 {
	switch vk {
	case protoreflect.BoolKind:
		return uint64(boolByte(mustBool(v)))
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return uint64(uint32(mustInt32(v)))
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return uint64(mustUint32(v))
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return uint64(mustInt64(v))
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return mustUint64(v)
	case protoreflect.FloatKind:
		return uint64(math.Float32bits(mustFloat32(v)))
	case protoreflect.DoubleKind:
		return math.Float64bits(mustFloat64(v))
	case protoreflect.EnumKind:
		return uint64(uint32(mustEnum(v)))
	case protoreflect.StringKind:
		return uint64(zc.AllocString(sh.Arena(), mustString(v)))
	case protoreflect.BytesKind:
		return uint64(zc.AllocBytes(sh.Arena(), mustBytes(v)))
	case protoreflect.MessageKind:
		sub := v.Message()
		if !sub.IsValid() {
			panic("hyperpb: cannot Set invalid message as map value")
		}
		if sub.Descriptor() != valTy.Descriptor {
			panic(fmt.Sprintf("hyperpb: map value message type mismatch: got %s, want %s", sub.Descriptor().FullName(), valTy.Descriptor.FullName()))
		}
		adopted := adoptMessage(sh, valTy, sub)
		return uint64(xunsafe.AddrOf(adopted))
	default:
		panic(fmt.Sprintf("hyperpb: unsupported map value kind %v", vk))
	}
}

func decodeMapVal(vk protoreflect.Kind, src *byte, raw uint64) protoreflect.Value {
	switch vk {
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(raw != 0)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32(int32(raw))
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(uint32(raw))
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(int64(raw))
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(raw)
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32(math.Float32frombits(uint32(raw)))
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(math.Float64frombits(raw))
	case protoreflect.EnumKind:
		return protoreflect.ValueOfEnum(protoreflect.EnumNumber(int32(raw)))
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(zc.Range(raw).String(src))
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes(zc.Range(raw).Bytes(src))
	case protoreflect.MessageKind:
		sub := xunsafe.Addr[dynamic.Message](raw).AssertValid()
		return protoreflect.ValueOfMessage(sub.ProtoReflect())
	default:
		panic(fmt.Sprintf("hyperpb: unsupported map value kind %v", vk))
	}
}
