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
	"iter"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unsafe"

	"google.golang.org/protobuf/reflect/protoreflect"

	"buf.build/go/hyperpb/internal/arena/slice"
	"buf.build/go/hyperpb/internal/swiss"
	"buf.build/go/hyperpb/internal/tdp"
	"buf.build/go/hyperpb/internal/tdp/dynamic"
	"buf.build/go/hyperpb/internal/tdp/repeated"
	"buf.build/go/hyperpb/internal/xunsafe"
	"buf.build/go/hyperpb/internal/zc"
)

// Scalar constrains Go numeric and enum types usable with [ScalarField],
// [ScalarListField], and typed map handles. Using ~int32 lets generated enum
// types (e.g. pb.EventType) and [protoreflect.EnumNumber] bind directly without
// casts.
type Scalar interface {
	~int32 | ~int64 | ~uint32 | ~uint64 | ~float32 | ~float64
}

// MapIntKey constrains Go integer types usable as Protobuf map keys.
type MapIntKey interface {
	~int32 | ~int64 | ~uint32 | ~uint64
}

type accessFlags uint8

const (
	accessHasPresence accessFlags = 1 << iota
	accessOneof
	accessSint
	accessFixed
	accessFloat
)

type fieldHeader struct {
	lib        *tdp.Library
	typeOffset uint32
	offset     tdp.Offset
	flags      accessFlags
	kind       protoreflect.Kind
}

func (h fieldHeader) checkRead(m *Message) *dynamic.Message {
	if h.lib == nil || m == nil || m.impl.Shared == nil || m.impl.TypeOffset != h.typeOffset || m.impl.Shared.Library() != h.lib {
		panic("hyperpb: typed field handle used with nil, uninitialized, or mismatched *Message type")
	}
	return &m.impl
}

func (h fieldHeader) checkWrite(m *Message) *dynamic.Message {
	if h.lib == nil || !m.IsValid() || m.impl.TypeOffset != h.typeOffset || m.impl.Shared.Library() != h.lib {
		panic("hyperpb: typed field handle cannot mutate nil, invalid, uninitialized handle, or mismatched *Message type")
	}
	return &m.impl
}

func makeFieldHeader(ty *MessageType, fd protoreflect.FieldDescriptor) (fieldHeader, *tdp.Field, error) {
	if ty == nil {
		return fieldHeader{}, nil, fmt.Errorf("hyperpb: nil MessageType")
	}
	if fd == nil {
		return fieldHeader{}, nil, fmt.Errorf("hyperpb: nil FieldDescriptor on %s", ty.Descriptor().FullName())
	}
	f := ty.impl.ByDescriptor(fd)
	if f == nil || !f.IsValid() {
		return fieldHeader{}, nil, fmt.Errorf("hyperpb: field %s does not belong to %s", fd.FullName(), ty.Descriptor().FullName())
	}
	var flags accessFlags
	if !fd.IsList() && !fd.IsMap() {
		if f.Offset.Number != 0 {
			flags |= accessOneof
		} else if fd.HasPresence() && fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind {
			flags |= accessHasPresence
		}
	}
	switch fd.Kind() {
	case protoreflect.Sint32Kind, protoreflect.Sint64Kind:
		flags |= accessSint
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind:
		flags |= accessFixed
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		flags |= accessFixed | accessFloat
	}
	lib := ty.impl.Library
	h := fieldHeader{
		lib:        lib,
		typeOffset: uint32(xunsafe.ByteSub(&ty.impl, lib.Base)),
		offset:     f.Offset,
		flags:      flags,
		kind:       fd.Kind(),
	}
	return h, f, nil
}

func resolveFieldByName(ty *MessageType, name protoreflect.Name) (protoreflect.FieldDescriptor, error) {
	if ty == nil {
		return nil, fmt.Errorf("hyperpb: nil MessageType")
	}
	fd := ty.Descriptor().Fields().ByName(name)
	if fd == nil {
		return nil, fmt.Errorf("hyperpb: field %q not found on %s", name, ty.Descriptor().FullName())
	}
	return fd, nil
}

func resolveFieldByNumber(ty *MessageType, num protoreflect.FieldNumber) (protoreflect.FieldDescriptor, error) {
	if ty == nil {
		return nil, fmt.Errorf("hyperpb: nil MessageType")
	}
	fd := ty.Descriptor().Fields().ByNumber(num)
	if fd == nil {
		return nil, fmt.Errorf("hyperpb: field #%d not found on %s", num, ty.Descriptor().FullName())
	}
	return fd, nil
}

func checkScalarGoType[T Scalar](kind protoreflect.Kind) error {
	var z T
	rk := reflect.TypeOf(z).Kind()
	switch kind {
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind, protoreflect.EnumKind:
		if rk == reflect.Int32 {
			return nil
		}
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		if rk == reflect.Uint32 {
			return nil
		}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		if rk == reflect.Int64 {
			return nil
		}
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		if rk == reflect.Uint64 {
			return nil
		}
	case protoreflect.FloatKind:
		if rk == reflect.Float32 {
			return nil
		}
	case protoreflect.DoubleKind:
		if rk == reflect.Float64 {
			return nil
		}
	}
	return fmt.Errorf("hyperpb: Go type %T incompatible with protobuf kind %v", z, kind)
}

func checkMapIntKeyType[K MapIntKey](kind protoreflect.Kind) error {
	var z K
	rk := reflect.TypeOf(z).Kind()
	switch kind {
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		if rk == reflect.Int32 {
			return nil
		}
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		if rk == reflect.Uint32 {
			return nil
		}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		if rk == reflect.Int64 {
			return nil
		}
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		if rk == reflect.Uint64 {
			return nil
		}
	}
	return fmt.Errorf("hyperpb: map key Go type %T incompatible with protobuf kind %v", z, kind)
}

// =========================================================================
// 1. Singular / Optional / Oneof Typed Handles
// =========================================================================

// ScalarField provides zero-reflection, zero-allocation typed access to a
// singular, optional, or oneof numeric/enum field.
type ScalarField[T Scalar] struct {
	h          fieldHeader
	defaultVal T
}

// BindScalar binds a numeric or enum field by proto field name.
func BindScalar[T Scalar](ty *MessageType, name protoreflect.Name) (ScalarField[T], error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return ScalarField[T]{}, err
	}
	return BindScalarDescriptor[T](ty, fd)
}

// BindScalarDescriptor binds a numeric or enum field by descriptor.
func BindScalarDescriptor[T Scalar](ty *MessageType, fd protoreflect.FieldDescriptor) (ScalarField[T], error) {
	var out ScalarField[T]
	if err := out.bind(ty, fd); err != nil {
		return ScalarField[T]{}, err
	}
	return out, nil
}

func (f *ScalarField[T]) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if fd.IsList() || fd.IsMap() {
		return fmt.Errorf("hyperpb: field %s is composite, not scalar", fd.FullName())
	}
	if err := checkScalarGoType[T](fd.Kind()); err != nil {
		return fmt.Errorf("%s: %w", fd.FullName(), err)
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	var def T
	if d := fd.Default(); d.IsValid() {
		switch fd.Kind() {
		case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
			v := int32(d.Int())
			def = *(*T)(unsafe.Pointer(&v))
		case protoreflect.EnumKind:
			v := d.Enum()
			def = *(*T)(unsafe.Pointer(&v))
		case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
			v := uint32(d.Uint())
			def = *(*T)(unsafe.Pointer(&v))
		case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
			v := d.Int()
			def = *(*T)(unsafe.Pointer(&v))
		case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
			v := d.Uint()
			def = *(*T)(unsafe.Pointer(&v))
		case protoreflect.FloatKind:
			v := float32(d.Float())
			def = *(*T)(unsafe.Pointer(&v))
		case protoreflect.DoubleKind:
			v := d.Float()
			def = *(*T)(unsafe.Pointer(&v))
		}
	}
	f.h = h
	f.defaultVal = def
	return nil
}

// Has reports whether the field is populated on m.
func (f ScalarField[T]) Has(m *Message) bool {
	dm := f.h.checkRead(m)
	if f.h.flags&accessOneof != 0 {
		return xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) == f.h.offset.Number
	}
	if f.h.flags&accessHasPresence != 0 {
		return dm.GetBit(f.h.offset.Bit)
	}
	var z T
	if unsafe.Sizeof(z) == 4 {
		p := dynamic.GetField[uint32](dm, f.h.offset)
		return p != nil && *p != 0
	}
	p := dynamic.GetField[uint64](dm, f.h.offset)
	return p != nil && *p != 0
}

// Get returns the field value on m, or its protobuf default if unset.
func (f ScalarField[T]) Get(m *Message) T {
	dm := f.h.checkRead(m)
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) != f.h.offset.Number {
			return f.defaultVal
		}
	} else if f.h.flags&accessHasPresence != 0 {
		if !dm.GetBit(f.h.offset.Bit) {
			return f.defaultVal
		}
	}
	p := dynamic.GetField[T](dm, f.h.offset)
	if p == nil {
		return f.defaultVal
	}
	return *p
}

// Set stores v directly into m with zero reflection and zero allocations.
func (f ScalarField[T]) Set(m *Message, v T) {
	dm := f.h.checkWrite(m)
	*getMutableField[T](dm, f.h.offset) = v
	if f.h.flags&accessOneof != 0 {
		xunsafe.ByteStore(dm, f.h.offset.Bit, f.h.offset.Number)
	} else if f.h.flags&accessHasPresence != 0 {
		dm.SetBit(f.h.offset.Bit, true)
	}
}

// Clear clears the field on m.
func (f ScalarField[T]) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	var zero T
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) == f.h.offset.Number {
			xunsafe.ByteStore(dm, f.h.offset.Bit, uint32(0))
			if p := dynamic.GetField[T](dm, f.h.offset); p != nil {
				*p = zero
			}
		}
		return
	}
	if f.h.flags&accessHasPresence != 0 {
		dm.SetBit(f.h.offset.Bit, false)
	}
	if p := dynamic.GetField[T](dm, f.h.offset); p != nil {
		*p = zero
	}
}

// BoolField provides zero-reflection, zero-allocation access to a bool field.
type BoolField struct {
	h          fieldHeader
	defaultVal bool
}

// BindBool binds a singular, optional, or oneof bool field by name.
func BindBool(ty *MessageType, name protoreflect.Name) (BoolField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return BoolField{}, err
	}
	var out BoolField
	if err := out.bind(ty, fd); err != nil {
		return BoolField{}, err
	}
	return out, nil
}

func (f *BoolField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if fd.IsList() || fd.IsMap() || fd.Kind() != protoreflect.BoolKind {
		return fmt.Errorf("hyperpb: field %s is not a singular bool", fd.FullName())
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	if d := fd.Default(); d.IsValid() {
		f.defaultVal = d.Bool()
	}
	return nil
}

func (f BoolField) Has(m *Message) bool {
	dm := f.h.checkRead(m)
	if f.h.flags&accessOneof != 0 {
		return xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) == f.h.offset.Number
	}
	return dm.GetBit(f.h.offset.Bit)
}

func (f BoolField) Get(m *Message) bool {
	dm := f.h.checkRead(m)
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) != f.h.offset.Number {
			return f.defaultVal
		}
		p := dynamic.GetField[byte](dm, f.h.offset)
		return p != nil && *p != 0
	}
	if f.h.flags&accessHasPresence != 0 {
		if !dm.GetBit(f.h.offset.Bit) {
			return f.defaultVal
		}
		return dm.GetBit(f.h.offset.Bit + 1)
	}
	return dm.GetBit(f.h.offset.Bit)
}

func (f BoolField) Set(m *Message, v bool) {
	dm := f.h.checkWrite(m)
	if f.h.flags&accessOneof != 0 {
		*getMutableField[byte](dm, f.h.offset) = boolByte(v)
		xunsafe.ByteStore(dm, f.h.offset.Bit, f.h.offset.Number)
		return
	}
	if f.h.flags&accessHasPresence != 0 {
		dm.SetBit(f.h.offset.Bit, true)
		dm.SetBit(f.h.offset.Bit+1, v)
		return
	}
	dm.SetBit(f.h.offset.Bit, v)
}

func (f BoolField) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) == f.h.offset.Number {
			xunsafe.ByteStore(dm, f.h.offset.Bit, uint32(0))
			if p := dynamic.GetField[byte](dm, f.h.offset); p != nil {
				*p = 0
			}
		}
		return
	}
	dm.SetBit(f.h.offset.Bit, false)
	if f.h.flags&accessHasPresence != 0 {
		dm.SetBit(f.h.offset.Bit+1, false)
	}
}

// StringField provides zero-reflection, zero-allocation access to a string field.
type StringField struct {
	h          fieldHeader
	defaultVal string
}

// BindString binds a singular, optional, or oneof string field by name.
func BindString(ty *MessageType, name protoreflect.Name) (StringField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return StringField{}, err
	}
	var out StringField
	if err := out.bind(ty, fd); err != nil {
		return StringField{}, err
	}
	return out, nil
}

func (f *StringField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if fd.IsList() || fd.IsMap() || fd.Kind() != protoreflect.StringKind {
		return fmt.Errorf("hyperpb: field %s is not a singular string", fd.FullName())
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	if d := fd.Default(); d.IsValid() {
		f.defaultVal = d.String()
	}
	return nil
}

func (f StringField) Has(m *Message) bool {
	dm := f.h.checkRead(m)
	if f.h.flags&accessOneof != 0 {
		return xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) == f.h.offset.Number
	}
	if f.h.flags&accessHasPresence != 0 {
		return dm.GetBit(f.h.offset.Bit)
	}
	p := dynamic.GetField[zc.Range](dm, f.h.offset)
	return p != nil && p.Len() > 0
}

func (f StringField) Get(m *Message) string {
	dm := f.h.checkRead(m)
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) != f.h.offset.Number {
			return f.defaultVal
		}
	} else if f.h.flags&accessHasPresence != 0 {
		if !dm.GetBit(f.h.offset.Bit) {
			return f.defaultVal
		}
	}
	p := dynamic.GetField[zc.Range](dm, f.h.offset)
	if p == nil {
		return f.defaultVal
	}
	return p.String(dm.Shared.Src)
}

func (f StringField) Set(m *Message, s string) {
	dm := f.h.checkWrite(m)
	*getMutableField[zc.Range](dm, f.h.offset) = zc.AllocString(dm.Shared.Arena(), s)
	if f.h.flags&accessOneof != 0 {
		xunsafe.ByteStore(dm, f.h.offset.Bit, f.h.offset.Number)
	} else if f.h.flags&accessHasPresence != 0 {
		dm.SetBit(f.h.offset.Bit, true)
	}
}

func (f StringField) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) == f.h.offset.Number {
			xunsafe.ByteStore(dm, f.h.offset.Bit, uint32(0))
			if p := dynamic.GetField[zc.Range](dm, f.h.offset); p != nil {
				*p = 0
			}
		}
		return
	}
	if f.h.flags&accessHasPresence != 0 {
		dm.SetBit(f.h.offset.Bit, false)
	}
	if p := dynamic.GetField[zc.Range](dm, f.h.offset); p != nil {
		*p = 0
	}
}

// BytesField provides zero-reflection, zero-allocation access to a bytes field.
type BytesField struct {
	h          fieldHeader
	defaultVal []byte
}

// BindBytes binds a singular, optional, or oneof bytes field by name.
func BindBytes(ty *MessageType, name protoreflect.Name) (BytesField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return BytesField{}, err
	}
	var out BytesField
	if err := out.bind(ty, fd); err != nil {
		return BytesField{}, err
	}
	return out, nil
}

func (f *BytesField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if fd.IsList() || fd.IsMap() || fd.Kind() != protoreflect.BytesKind {
		return fmt.Errorf("hyperpb: field %s is not a singular bytes", fd.FullName())
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	if d := fd.Default(); d.IsValid() {
		f.defaultVal = d.Bytes()
	}
	return nil
}

func (f BytesField) Has(m *Message) bool {
	dm := f.h.checkRead(m)
	if f.h.flags&accessOneof != 0 {
		return xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) == f.h.offset.Number
	}
	if f.h.flags&accessHasPresence != 0 {
		return dm.GetBit(f.h.offset.Bit)
	}
	p := dynamic.GetField[zc.Range](dm, f.h.offset)
	return p != nil && p.Len() > 0
}

func (f BytesField) Get(m *Message) []byte {
	dm := f.h.checkRead(m)
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) != f.h.offset.Number {
			return f.defaultVal
		}
	} else if f.h.flags&accessHasPresence != 0 {
		if !dm.GetBit(f.h.offset.Bit) {
			return f.defaultVal
		}
	}
	p := dynamic.GetField[zc.Range](dm, f.h.offset)
	if p == nil {
		return f.defaultVal
	}
	return p.Bytes(dm.Shared.Src)
}

func (f BytesField) Set(m *Message, b []byte) {
	dm := f.h.checkWrite(m)
	*getMutableField[zc.Range](dm, f.h.offset) = zc.AllocBytes(dm.Shared.Arena(), b)
	if f.h.flags&accessOneof != 0 {
		xunsafe.ByteStore(dm, f.h.offset.Bit, f.h.offset.Number)
	} else if f.h.flags&accessHasPresence != 0 {
		dm.SetBit(f.h.offset.Bit, true)
	}
}

func (f BytesField) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) == f.h.offset.Number {
			xunsafe.ByteStore(dm, f.h.offset.Bit, uint32(0))
			if p := dynamic.GetField[zc.Range](dm, f.h.offset); p != nil {
				*p = 0
			}
		}
		return
	}
	if f.h.flags&accessHasPresence != 0 {
		dm.SetBit(f.h.offset.Bit, false)
	}
	if p := dynamic.GetField[zc.Range](dm, f.h.offset); p != nil {
		*p = 0
	}
}

// MessageField provides zero-reflection, zero-allocation access to a singular
// or oneof submessage/group field.
type MessageField struct {
	h     fieldHeader
	subTy *tdp.Type
}

// BindMessage binds a singular or oneof submessage/group field by name.
func BindMessage(ty *MessageType, name protoreflect.Name) (MessageField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return MessageField{}, err
	}
	var out MessageField
	if err := out.bind(ty, fd); err != nil {
		return MessageField{}, err
	}
	return out, nil
}

func (f *MessageField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if fd.IsList() || fd.IsMap() || (fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind) {
		return fmt.Errorf("hyperpb: field %s is not a singular message/group", fd.FullName())
	}
	h, tf, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	f.subTy = tf.Message
	return nil
}

// Type returns the compiled *MessageType of the submessage field.
func (f MessageField) Type() *MessageType { return wrapType(f.subTy) }

func (f MessageField) Has(m *Message) bool {
	return f.Get(m) != nil
}

// Get returns the submessage pointer, or nil if unset.
func (f MessageField) Get(m *Message) *Message {
	dm := f.h.checkRead(m)
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) != f.h.offset.Number {
			return nil
		}
	}
	p := dynamic.GetField[*dynamic.Message](dm, f.h.offset)
	if p == nil || *p == nil {
		return nil
	}
	return wrapMessage(*p)
}

// Mutable returns the existing submessage or allocates a new one in m's arena.
func (f MessageField) Mutable(m *Message) *Message {
	dm := f.h.checkWrite(m)
	p := getMutableField[*dynamic.Message](dm, f.h.offset)
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) != f.h.offset.Number || *p == nil {
			sub := dm.Shared.New(f.subTy)
			xunsafe.StoreNoWB(p, sub)
			xunsafe.ByteStore(dm, f.h.offset.Bit, f.h.offset.Number)
		}
		return wrapMessage(*p)
	}
	if *p == nil {
		sub := dm.Shared.New(f.subTy)
		xunsafe.StoreNoWB(p, sub)
	}
	return wrapMessage(*p)
}

// Set assigns sub to the field (zero-copy if sub lives in m's Shared arena;
// deep-copied into m's arena otherwise). Passing nil clears the field.
func (f MessageField) Set(m *Message, sub *Message) {
	if sub == nil {
		f.Clear(m)
		return
	}
	dm := f.h.checkWrite(m)
	if !sub.IsValid() || sub.Descriptor() != f.subTy.Descriptor {
		panic(fmt.Sprintf("hyperpb: submessage type mismatch: want %s", f.subTy.Descriptor.FullName()))
	}
	adopted := adoptMessage(dm.Shared, f.subTy, sub)
	p := getMutableField[*dynamic.Message](dm, f.h.offset)
	xunsafe.StoreNoWB(p, adopted)
	if f.h.flags&accessOneof != 0 {
		xunsafe.ByteStore(dm, f.h.offset.Bit, f.h.offset.Number)
	}
}

func (f MessageField) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if f.h.flags&accessOneof != 0 {
		if xunsafe.ByteLoad[uint32](dm, f.h.offset.Bit) == f.h.offset.Number {
			xunsafe.ByteStore(dm, f.h.offset.Bit, uint32(0))
			if p := dynamic.GetField[*dynamic.Message](dm, f.h.offset); p != nil {
				xunsafe.StoreNoWB(p, (*dynamic.Message)(nil))
			}
		}
		return
	}
	if p := dynamic.GetField[*dynamic.Message](dm, f.h.offset); p != nil {
		xunsafe.StoreNoWB(p, (*dynamic.Message)(nil))
	}
}

// =========================================================================
// 2. Repeated List Typed Handles
// =========================================================================

// ScalarListField provides zero-reflection, zero-allocation access to a
// repeated numeric or enum field (including packed zero-copy and zigzag fields).
type ScalarListField[T Scalar] struct {
	h fieldHeader
}

// BindScalarList binds a repeated numeric or enum field by name.
func BindScalarList[T Scalar](ty *MessageType, name protoreflect.Name) (ScalarListField[T], error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return ScalarListField[T]{}, err
	}
	var out ScalarListField[T]
	if err := out.bind(ty, fd); err != nil {
		return ScalarListField[T]{}, err
	}
	return out, nil
}

func (f *ScalarListField[T]) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsList() {
		return fmt.Errorf("hyperpb: field %s is not a repeated field", fd.FullName())
	}
	if err := checkScalarGoType[T](fd.Kind()); err != nil {
		return fmt.Errorf("%s: %w", fd.FullName(), err)
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	return nil
}

func (f ScalarListField[T]) Len(m *Message) int {
	dm := f.h.checkRead(m)
	p := dynamic.GetField[repeated.Scalars[byte, uint64]](dm, f.h.offset)
	if p == nil {
		return 0
	}
	return p.Len()
}

func (f ScalarListField[T]) Get(m *Message, i int) T {
	dm := f.h.checkRead(m)
	var z T
	if f.h.flags&accessSint != 0 {
		if unsafe.Sizeof(z) == 4 {
			p := dynamic.GetField[repeated.Zigzags[byte, int32]](dm, f.h.offset)
			if p == nil {
				_ = []byte{}[i]
			}
			v := p.Get(i)
			return *(*T)(unsafe.Pointer(&v))
		}
		p := dynamic.GetField[repeated.Zigzags[byte, int64]](dm, f.h.offset)
		if p == nil {
			_ = []byte{}[i]
		}
		v := p.Get(i)
		return *(*T)(unsafe.Pointer(&v))
	}
	if f.h.flags&accessFixed != 0 {
		p := dynamic.GetField[repeated.Scalars[uint32, uint32]](dm, f.h.offset)
		if p == nil {
			_ = []byte{}[i]
		}
		return slice.CastUntyped[T](p.Raw).Raw()[i]
	}
	p := dynamic.GetField[repeated.Scalars[byte, uint64]](dm, f.h.offset)
	if p == nil {
		_ = []byte{}[i]
	}
	if p.IsZC() {
		b := slice.CastUntyped[byte](p.Raw).Raw()[i]
		return T(b)
	}
	return slice.CastUntyped[T](p.Raw).Raw()[i]
}

// Slice returns a direct view of the backing slice when elements are stored
// natively (fixed32/fixed64/float/double, or materialized arena varints),
// returning (nil, false) only when the list is in byte-compressed zero-copy
// varint or zigzag representation.
func (f ScalarListField[T]) Slice(m *Message) ([]T, bool) {
	dm := f.h.checkRead(m)
	if f.h.flags&accessSint != 0 {
		return nil, false
	}
	p := dynamic.GetField[repeated.Scalars[byte, uint64]](dm, f.h.offset)
	if p == nil || p.Len() == 0 {
		return nil, true
	}
	if f.h.flags&accessFixed == 0 && p.IsZC() {
		return nil, false
	}
	return slice.CastUntyped[T](p.Raw).Raw(), true
}

func (f ScalarListField[T]) Set(m *Message, i int, v T) {
	dm := f.h.checkWrite(m)
	a := dm.Shared.Arena()
	if f.h.flags&accessSint != 0 {
		if unsafe.Sizeof(v) == 4 {
			setZigzagList32(a, getMutableField[repeated.Zigzags[byte, uint32]](dm, f.h.offset), i, *(*int32)(unsafe.Pointer(&v)))
		} else {
			setZigzagList64(a, getMutableField[repeated.Zigzags[byte, uint64]](dm, f.h.offset), i, *(*int64)(unsafe.Pointer(&v)))
		}
		return
	}
	p := getMutableField[repeated.Scalars[byte, uint64]](dm, f.h.offset)
	if f.h.flags&accessFixed != 0 {
		if p.Raw.OffArena() {
			borrow := slice.CastUntyped[T](p.Raw).Raw()
			s := slice.Make[T](a, len(borrow))
			copy(s.Raw(), borrow)
			p.Raw = s.Addr().Untyped()
		}
		slice.CastUntyped[T](p.Raw).Raw()[i] = v
		return
	}
	if p.IsZC() {
		borrow := slice.CastUntyped[byte](p.Raw).Raw()
		s := slice.Make[T](a, len(borrow))
		dst := s.Raw()
		for j, b := range borrow {
			dst[j] = T(b)
		}
		p.Raw = s.Addr().Untyped()
	}
	slice.CastUntyped[T](p.Raw).Raw()[i] = v
}

func (f ScalarListField[T]) Append(m *Message, v T) {
	dm := f.h.checkWrite(m)
	a := dm.Shared.Arena()
	if f.h.flags&accessSint != 0 {
		if unsafe.Sizeof(v) == 4 {
			appendZigzagList32(a, getMutableField[repeated.Zigzags[byte, uint32]](dm, f.h.offset), *(*int32)(unsafe.Pointer(&v)))
		} else {
			appendZigzagList64(a, getMutableField[repeated.Zigzags[byte, uint64]](dm, f.h.offset), *(*int64)(unsafe.Pointer(&v)))
		}
		return
	}
	p := getMutableField[repeated.Scalars[byte, uint64]](dm, f.h.offset)
	if f.h.flags&accessFixed != 0 {
		if p.Raw.OffArena() {
			borrow := slice.CastUntyped[T](p.Raw).Raw()
			s := slice.Make[T](a, len(borrow))
			copy(s.Raw(), borrow)
			p.Raw = s.Addr().Untyped()
		}
		s := slice.CastUntyped[T](p.Raw).AppendOne(a, v)
		p.Raw = s.Addr().Untyped()
		return
	}
	if p.IsZC() {
		borrow := slice.CastUntyped[byte](p.Raw).Raw()
		s := slice.Make[T](a, len(borrow))
		dst := s.Raw()
		for j, b := range borrow {
			dst[j] = T(b)
		}
		p.Raw = s.Addr().Untyped()
	}
	s := slice.CastUntyped[T](p.Raw).AppendOne(a, v)
	p.Raw = s.Addr().Untyped()
}

func (f ScalarListField[T]) Truncate(m *Message, n int) {
	dm := f.h.checkWrite(m)
	cur := f.Len(m)
	if n < 0 || n > cur {
		panic(fmt.Sprintf("hyperpb: list Truncate(%d) out of range [0:%d]", n, cur))
	}
	if p := dynamic.GetField[repeated.Scalars[byte, uint64]](dm, f.h.offset); p != nil {
		p.Raw.Len = uint32(n)
	}
}

func (f ScalarListField[T]) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if p := dynamic.GetField[repeated.Scalars[byte, uint64]](dm, f.h.offset); p != nil {
		*p = repeated.Scalars[byte, uint64]{}
	}
}

func (f ScalarListField[T]) Values(m *Message) iter.Seq[T] {
	return func(yield func(T) bool) {
		n := f.Len(m)
		for i := range n {
			if !yield(f.Get(m, i)) {
				return
			}
		}
	}
}

// BoolListField provides zero-reflection, zero-allocation access to a repeated bool field.
type BoolListField struct{ h fieldHeader }

func BindBoolList(ty *MessageType, name protoreflect.Name) (BoolListField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return BoolListField{}, err
	}
	var out BoolListField
	if err := out.bind(ty, fd); err != nil {
		return BoolListField{}, err
	}
	return out, nil
}

func (f *BoolListField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsList() || fd.Kind() != protoreflect.BoolKind {
		return fmt.Errorf("hyperpb: field %s is not repeated bool", fd.FullName())
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	return nil
}

func (f BoolListField) Len(m *Message) int {
	dm := f.h.checkRead(m)
	p := dynamic.GetField[repeated.Bools](dm, f.h.offset)
	if p == nil {
		return 0
	}
	return p.Len()
}

func (f BoolListField) Get(m *Message, i int) bool {
	dm := f.h.checkRead(m)
	p := dynamic.GetField[repeated.Bools](dm, f.h.offset)
	if p == nil {
		_ = []byte{}[i]
	}
	return p.Get(i)
}

func (f BoolListField) Set(m *Message, i int, v bool) {
	dm := f.h.checkWrite(m)
	p := getMutableField[repeated.Bools](dm, f.h.offset)
	ensureArenaBools(dm.Shared.Arena(), p)
	slice.CastUntyped[byte](p.Raw).Raw()[i] = boolByte(v)
}

func (f BoolListField) Append(m *Message, v bool) {
	dm := f.h.checkWrite(m)
	a := dm.Shared.Arena()
	p := getMutableField[repeated.Bools](dm, f.h.offset)
	ensureArenaBools(a, p)
	s := slice.CastUntyped[byte](p.Raw).AppendOne(a, boolByte(v))
	p.Raw = s.Addr().Untyped()
}

func (f BoolListField) Truncate(m *Message, n int) {
	dm := f.h.checkWrite(m)
	cur := f.Len(m)
	if n < 0 || n > cur {
		panic(fmt.Sprintf("hyperpb: list Truncate(%d) out of range [0:%d]", n, cur))
	}
	if p := dynamic.GetField[repeated.Bools](dm, f.h.offset); p != nil {
		p.Raw.Len = uint32(n)
	}
}

func (f BoolListField) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if p := dynamic.GetField[repeated.Bools](dm, f.h.offset); p != nil {
		*p = repeated.Bools{}
	}
}

// StringListField provides zero-reflection, zero-allocation access to a repeated string field.
type StringListField struct{ h fieldHeader }

func BindStringList(ty *MessageType, name protoreflect.Name) (StringListField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return StringListField{}, err
	}
	var out StringListField
	if err := out.bind(ty, fd); err != nil {
		return StringListField{}, err
	}
	return out, nil
}

func (f *StringListField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsList() || fd.Kind() != protoreflect.StringKind {
		return fmt.Errorf("hyperpb: field %s is not repeated string", fd.FullName())
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	return nil
}

func (f StringListField) Len(m *Message) int {
	dm := f.h.checkRead(m)
	p := dynamic.GetField[repeated.Strings](dm, f.h.offset)
	if p == nil {
		return 0
	}
	return p.Len()
}

func (f StringListField) Get(m *Message, i int) string {
	dm := f.h.checkRead(m)
	p := dynamic.GetField[repeated.Strings](dm, f.h.offset)
	if p == nil {
		_ = []byte{}[i]
	}
	return p.Get(i)
}

func (f StringListField) Set(m *Message, i int, s string) {
	dm := f.h.checkWrite(m)
	p := getMutableField[repeated.Strings](dm, f.h.offset)
	p.Raw.Raw()[i] = zc.AllocString(dm.Shared.Arena(), s)
}

func (f StringListField) Append(m *Message, s string) {
	dm := f.h.checkWrite(m)
	a := dm.Shared.Arena()
	p := getMutableField[repeated.Strings](dm, f.h.offset)
	p.Raw = p.Raw.AppendOne(a, zc.AllocString(a, s))
}

func (f StringListField) Truncate(m *Message, n int) {
	dm := f.h.checkWrite(m)
	cur := f.Len(m)
	if n < 0 || n > cur {
		panic(fmt.Sprintf("hyperpb: list Truncate(%d) out of range [0:%d]", n, cur))
	}
	if p := dynamic.GetField[repeated.Strings](dm, f.h.offset); p != nil {
		p.Raw = p.Raw.SetLen(n)
	}
}

func (f StringListField) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if p := dynamic.GetField[repeated.Strings](dm, f.h.offset); p != nil {
		*p = repeated.Strings{}
	}
}

func (f StringListField) Values(m *Message) iter.Seq[string] {
	return func(yield func(string) bool) {
		dm := f.h.checkRead(m)
		p := dynamic.GetField[repeated.Strings](dm, f.h.offset)
		if p == nil {
			return
		}
		for _, r := range p.Raw.Raw() {
			if !yield(r.String(p.Src)) {
				return
			}
		}
	}
}

// BytesListField provides zero-reflection, zero-allocation access to a repeated bytes field.
type BytesListField struct{ h fieldHeader }

func BindBytesList(ty *MessageType, name protoreflect.Name) (BytesListField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return BytesListField{}, err
	}
	var out BytesListField
	if err := out.bind(ty, fd); err != nil {
		return BytesListField{}, err
	}
	return out, nil
}

func (f *BytesListField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsList() || fd.Kind() != protoreflect.BytesKind {
		return fmt.Errorf("hyperpb: field %s is not repeated bytes", fd.FullName())
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	return nil
}

func (f BytesListField) Len(m *Message) int {
	dm := f.h.checkRead(m)
	p := dynamic.GetField[repeated.Bytes](dm, f.h.offset)
	if p == nil {
		return 0
	}
	return p.Len()
}

func (f BytesListField) Get(m *Message, i int) []byte {
	dm := f.h.checkRead(m)
	p := dynamic.GetField[repeated.Bytes](dm, f.h.offset)
	if p == nil {
		_ = []byte{}[i]
	}
	return p.Get(i)
}

func (f BytesListField) Set(m *Message, i int, b []byte) {
	dm := f.h.checkWrite(m)
	p := getMutableField[repeated.Bytes](dm, f.h.offset)
	p.Raw.Raw()[i] = zc.AllocBytes(dm.Shared.Arena(), b)
}

func (f BytesListField) Append(m *Message, b []byte) {
	dm := f.h.checkWrite(m)
	a := dm.Shared.Arena()
	p := getMutableField[repeated.Bytes](dm, f.h.offset)
	p.Raw = p.Raw.AppendOne(a, zc.AllocBytes(a, b))
}

func (f BytesListField) Truncate(m *Message, n int) {
	dm := f.h.checkWrite(m)
	cur := f.Len(m)
	if n < 0 || n > cur {
		panic(fmt.Sprintf("hyperpb: list Truncate(%d) out of range [0:%d]", n, cur))
	}
	if p := dynamic.GetField[repeated.Bytes](dm, f.h.offset); p != nil {
		p.Raw = p.Raw.SetLen(n)
	}
}

func (f BytesListField) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if p := dynamic.GetField[repeated.Bytes](dm, f.h.offset); p != nil {
		*p = repeated.Bytes{}
	}
}

// MessageListField provides zero-reflection, zero-allocation access to a
// repeated message or group field.
type MessageListField struct {
	h      fieldHeader
	elemTy *tdp.Type
}

func BindMessageList(ty *MessageType, name protoreflect.Name) (MessageListField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return MessageListField{}, err
	}
	var out MessageListField
	if err := out.bind(ty, fd); err != nil {
		return MessageListField{}, err
	}
	return out, nil
}

func (f *MessageListField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsList() || (fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind) {
		return fmt.Errorf("hyperpb: field %s is not repeated message/group", fd.FullName())
	}
	h, tf, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	f.elemTy = tf.Message
	return nil
}

// Type returns the compiled *MessageType of the list elements.
func (f MessageListField) Type() *MessageType { return wrapType(f.elemTy) }

func (f MessageListField) Len(m *Message) int {
	dm := f.h.checkRead(m)
	p := dynamic.GetField[repeated.Messages[dynamic.Message]](dm, f.h.offset)
	if p == nil {
		return 0
	}
	return p.Len()
}

func (f MessageListField) Get(m *Message, i int) *Message {
	dm := f.h.checkRead(m)
	p := dynamic.GetField[repeated.Messages[dynamic.Message]](dm, f.h.offset)
	if p == nil {
		_ = []byte{}[i]
	}
	return wrapMessage(p.Get(i))
}

func (f MessageListField) Set(m *Message, i int, sub *Message) {
	dm := f.h.checkWrite(m)
	if !sub.IsValid() || sub.Descriptor() != f.elemTy.Descriptor {
		panic(fmt.Sprintf("hyperpb: list element message type mismatch: want %s", f.elemTy.Descriptor.FullName()))
	}
	a := dm.Shared.Arena()
	p := getMutableField[repeated.Messages[dynamic.Message]](dm, f.h.offset)
	ensureOutlinedMessages(a, p)
	adopted := adoptMessage(dm.Shared, f.elemTy, sub)
	slice.CastUntyped[xunsafe.Addr[dynamic.Message]](p.Raw).Raw()[i] = xunsafe.AddrOf(adopted)
}

func (f MessageListField) Append(m *Message, sub *Message) {
	dm := f.h.checkWrite(m)
	if !sub.IsValid() || sub.Descriptor() != f.elemTy.Descriptor {
		panic(fmt.Sprintf("hyperpb: list element message type mismatch: want %s", f.elemTy.Descriptor.FullName()))
	}
	a := dm.Shared.Arena()
	p := getMutableField[repeated.Messages[dynamic.Message]](dm, f.h.offset)
	ensureOutlinedMessages(a, p)
	adopted := adoptMessage(dm.Shared, f.elemTy, sub)
	s := slice.CastUntyped[xunsafe.Addr[dynamic.Message]](p.Raw).AppendOne(a, xunsafe.AddrOf(adopted))
	p.Raw = s.Addr().Untyped()
}

// AppendNew allocates a new element submessage directly in m's arena and appends it.
func (f MessageListField) AppendNew(m *Message) *Message {
	dm := f.h.checkWrite(m)
	a := dm.Shared.Arena()
	p := getMutableField[repeated.Messages[dynamic.Message]](dm, f.h.offset)
	ensureOutlinedMessages(a, p)
	sub := dm.Shared.New(f.elemTy)
	s := slice.CastUntyped[xunsafe.Addr[dynamic.Message]](p.Raw).AppendOne(a, xunsafe.AddrOf(sub))
	p.Raw = s.Addr().Untyped()
	return wrapMessage(sub)
}

func (f MessageListField) Truncate(m *Message, n int) {
	dm := f.h.checkWrite(m)
	cur := f.Len(m)
	if n < 0 || n > cur {
		panic(fmt.Sprintf("hyperpb: list Truncate(%d) out of range [0:%d]", n, cur))
	}
	if p := dynamic.GetField[repeated.Messages[dynamic.Message]](dm, f.h.offset); p != nil {
		if p.Stride != 0 {
			p.Raw.Len = uint32(n) * p.Stride
		} else {
			p.Raw.Len = uint32(n)
		}
	}
}

func (f MessageListField) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if p := dynamic.GetField[repeated.Messages[dynamic.Message]](dm, f.h.offset); p != nil {
		*p = repeated.Messages[dynamic.Message]{}
	}
}

func (f MessageListField) Values(m *Message) iter.Seq[*Message] {
	return func(yield func(*Message) bool) {
		dm := f.h.checkRead(m)
		p := dynamic.GetField[repeated.Messages[dynamic.Message]](dm, f.h.offset)
		if p == nil || p.Len() == 0 {
			return
		}
		for sub := range p.Values() {
			if !yield(wrapMessage(sub)) {
				return
			}
		}
	}
}

// =========================================================================
// 3. Map Typed Handles (Direct Zero-Allocation swiss.Table Access)
// =========================================================================

// StringStringMapField provides zero-reflection, zero-allocation typed access
// to a map<string, string> field backed directly by hyperpb's arena swiss.Table.
type StringStringMapField struct{ h fieldHeader }

func BindStringStringMap(ty *MessageType, name protoreflect.Name) (StringStringMapField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return StringStringMapField{}, err
	}
	var out StringStringMapField
	if err := out.bind(ty, fd); err != nil {
		return StringStringMapField{}, err
	}
	return out, nil
}

func (f *StringStringMapField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsMap() || fd.MapKey().Kind() != protoreflect.StringKind || fd.MapValue().Kind() != protoreflect.StringKind {
		return fmt.Errorf("hyperpb: field %s is not map<string, string>", fd.FullName())
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	return nil
}

func (f StringStringMapField) Len(m *Message) int {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return 0
	}
	return (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp)).Len()
}

func (f StringStringMapField) Get(m *Message, k string) (string, bool) {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return "", false
	}
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp))
	src := t.Scratch
	vp := swiss.LookupFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: src}.Bytes)
	if vp == nil {
		return "", false
	}
	return zc.Range(*vp).String(src), true
}

func (f StringStringMapField) Has(m *Message, k string) bool {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return false
	}
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp))
	return swiss.LookupFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: t.Scratch}.Bytes) != nil
}

func (f StringStringMapField) Set(m *Message, k, v string) {
	dm := f.h.checkWrite(m)
	slot := getMutableField[*byte](dm, f.h.offset)
	a := dm.Shared.Arena()
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*slot))

	src := dm.Shared.Src
	if t != nil && t.Scratch != nil {
		src = t.Scratch
	}
	extract := zc.ExtractFrom{Src: src}.Bytes

	if t != nil {
		if existing := swiss.LookupFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), extract); existing != nil {
			*existing = uint64(zc.AllocString(a, v))
			return
		}
	}

	kr := uint64(zc.AllocString(a, k))
	vr := uint64(zc.AllocString(a, v))
	if t == nil {
		size, _ := swiss.Layout[uint64, uint64](4)
		p := a.Alloc(size)
		t = xunsafe.Cast[swiss.Table[uint64, uint64]](p)
		t.Scratch = dm.Shared.Src
		swiss.InitU64xU64(t, 4, nil, extract)
		xunsafe.StoreNoWB(slot, p)
	}
	vp := swiss.InsertU64xU64(t, kr, extract)
	if vp == nil {
		newCap := max(t.Len()*2, 8)
		size, _ := swiss.Layout[uint64, uint64](newCap)
		p := a.Alloc(size)
		nt := xunsafe.Cast[swiss.Table[uint64, uint64]](p)
		nt.Scratch = t.Scratch
		swiss.InitU64xU64(nt, newCap, t, extract)
		xunsafe.StoreNoWB(slot, p)
		vp = swiss.InsertU64xU64(nt, kr, extract)
	}
	*vp = vr
}

func (f StringStringMapField) Delete(m *Message, k string) bool {
	dm := f.h.checkWrite(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return false
	}
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp))
	return swiss.DeleteFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: t.Scratch}.Bytes)
}

func (f StringStringMapField) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if pp := dynamic.GetField[*byte](dm, f.h.offset); pp != nil {
		xunsafe.StoreNoWB(pp, (*byte)(nil))
	}
}

func (f StringStringMapField) All(m *Message) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		dm := f.h.checkRead(m)
		pp := dynamic.GetField[*byte](dm, f.h.offset)
		if pp == nil || *pp == nil {
			return
		}
		t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp))
		src := t.Scratch
		for kr, vr := range t.All() {
			if !yield(zc.Range(kr).String(src), zc.Range(vr).String(src)) {
				return
			}
		}
	}
}

// StringBytesMapField provides zero-reflection, zero-allocation typed access to map<string, bytes>.
type StringBytesMapField struct{ h fieldHeader }

func BindStringBytesMap(ty *MessageType, name protoreflect.Name) (StringBytesMapField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return StringBytesMapField{}, err
	}
	var out StringBytesMapField
	if err := out.bind(ty, fd); err != nil {
		return StringBytesMapField{}, err
	}
	return out, nil
}

func (f *StringBytesMapField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsMap() || fd.MapKey().Kind() != protoreflect.StringKind || fd.MapValue().Kind() != protoreflect.BytesKind {
		return fmt.Errorf("hyperpb: field %s is not map<string, bytes>", fd.FullName())
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	return nil
}

func (f StringBytesMapField) Len(m *Message) int {
	return (StringStringMapField{h: f.h}).Len(m)
}

func (f StringBytesMapField) Get(m *Message, k string) ([]byte, bool) {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return nil, false
	}
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp))
	src := t.Scratch
	vp := swiss.LookupFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: src}.Bytes)
	if vp == nil {
		return nil, false
	}
	return zc.Range(*vp).Bytes(src), true
}

func (f StringBytesMapField) Set(m *Message, k string, v []byte) {
	dm := f.h.checkWrite(m)
	slot := getMutableField[*byte](dm, f.h.offset)
	a := dm.Shared.Arena()
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*slot))
	src := dm.Shared.Src
	if t != nil && t.Scratch != nil {
		src = t.Scratch
	}
	extract := zc.ExtractFrom{Src: src}.Bytes
	if t != nil {
		if existing := swiss.LookupFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), extract); existing != nil {
			*existing = uint64(zc.AllocBytes(a, v))
			return
		}
	}
	kr := uint64(zc.AllocString(a, k))
	vr := uint64(zc.AllocBytes(a, v))
	if t == nil {
		size, _ := swiss.Layout[uint64, uint64](4)
		p := a.Alloc(size)
		t = xunsafe.Cast[swiss.Table[uint64, uint64]](p)
		t.Scratch = dm.Shared.Src
		swiss.InitU64xU64(t, 4, nil, extract)
		xunsafe.StoreNoWB(slot, p)
	}
	vp := swiss.InsertU64xU64(t, kr, extract)
	if vp == nil {
		newCap := max(t.Len()*2, 8)
		size, _ := swiss.Layout[uint64, uint64](newCap)
		p := a.Alloc(size)
		nt := xunsafe.Cast[swiss.Table[uint64, uint64]](p)
		nt.Scratch = t.Scratch
		swiss.InitU64xU64(nt, newCap, t, extract)
		xunsafe.StoreNoWB(slot, p)
		vp = swiss.InsertU64xU64(nt, kr, extract)
	}
	*vp = vr
}

func (f StringBytesMapField) Delete(m *Message, k string) bool {
	return (StringStringMapField{h: f.h}).Delete(m, k)
}

func (f StringBytesMapField) Clear(m *Message) {
	(StringStringMapField{h: f.h}).Clear(m)
}

// StringBoolMapField provides zero-reflection, zero-allocation typed access to map<string, bool>.
type StringBoolMapField struct{ h fieldHeader }

func BindStringBoolMap(ty *MessageType, name protoreflect.Name) (StringBoolMapField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return StringBoolMapField{}, err
	}
	var out StringBoolMapField
	if err := out.bind(ty, fd); err != nil {
		return StringBoolMapField{}, err
	}
	return out, nil
}

func (f *StringBoolMapField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsMap() || fd.MapKey().Kind() != protoreflect.StringKind || fd.MapValue().Kind() != protoreflect.BoolKind {
		return fmt.Errorf("hyperpb: field %s is not map<string, bool>", fd.FullName())
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	return nil
}

func (f StringBoolMapField) Len(m *Message) int {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return 0
	}
	return (*swiss.Table[uint64, uint8])(unsafe.Pointer(*pp)).Len()
}

func (f StringBoolMapField) Get(m *Message, k string) (bool, bool) {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return false, false
	}
	t := (*swiss.Table[uint64, uint8])(unsafe.Pointer(*pp))
	vp := swiss.LookupFuncU64xU8(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: t.Scratch}.Bytes)
	if vp == nil {
		return false, false
	}
	return *vp != 0, true
}

func (f StringBoolMapField) Set(m *Message, k string, v bool) {
	dm := f.h.checkWrite(m)
	slot := getMutableField[*byte](dm, f.h.offset)
	a := dm.Shared.Arena()
	t := (*swiss.Table[uint64, uint8])(unsafe.Pointer(*slot))
	src := dm.Shared.Src
	if t != nil && t.Scratch != nil {
		src = t.Scratch
	}
	extract := zc.ExtractFrom{Src: src}.Bytes
	vb := boolByte(v)
	if t != nil {
		if existing := swiss.LookupFuncU64xU8(t, xunsafe.StringToSlice[[]byte](k), extract); existing != nil {
			*existing = vb
			return
		}
	}
	kr := uint64(zc.AllocString(a, k))
	if t == nil {
		size, _ := swiss.Layout[uint64, uint8](4)
		p := a.Alloc(size)
		t = xunsafe.Cast[swiss.Table[uint64, uint8]](p)
		t.Scratch = dm.Shared.Src
		swiss.InitU64xU8(t, 4, nil, extract)
		xunsafe.StoreNoWB(slot, p)
	}
	vp := swiss.InsertU64xU8(t, kr, extract)
	if vp == nil {
		newCap := max(t.Len()*2, 8)
		size, _ := swiss.Layout[uint64, uint8](newCap)
		p := a.Alloc(size)
		nt := xunsafe.Cast[swiss.Table[uint64, uint8]](p)
		nt.Scratch = t.Scratch
		swiss.InitU64xU8(nt, newCap, t, extract)
		xunsafe.StoreNoWB(slot, p)
		vp = swiss.InsertU64xU8(nt, kr, extract)
	}
	*vp = vb
}

func (f StringBoolMapField) Delete(m *Message, k string) bool {
	dm := f.h.checkWrite(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return false
	}
	t := (*swiss.Table[uint64, uint8])(unsafe.Pointer(*pp))
	return swiss.DeleteFuncU64xU8(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: t.Scratch}.Bytes)
}

func (f StringBoolMapField) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if pp := dynamic.GetField[*byte](dm, f.h.offset); pp != nil {
		xunsafe.StoreNoWB(pp, (*byte)(nil))
	}
}

// StringScalarMapField provides zero-reflection, zero-allocation typed access to map<string, V>.
type StringScalarMapField[V Scalar] struct{ h fieldHeader }

func BindStringScalarMap[V Scalar](ty *MessageType, name protoreflect.Name) (StringScalarMapField[V], error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return StringScalarMapField[V]{}, err
	}
	var out StringScalarMapField[V]
	if err := out.bind(ty, fd); err != nil {
		return StringScalarMapField[V]{}, err
	}
	return out, nil
}

func (f *StringScalarMapField[V]) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsMap() || fd.MapKey().Kind() != protoreflect.StringKind {
		return fmt.Errorf("hyperpb: field %s is not map<string, scalar>", fd.FullName())
	}
	if err := checkScalarGoType[V](fd.MapValue().Kind()); err != nil {
		return fmt.Errorf("%s value: %w", fd.FullName(), err)
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	return nil
}

func (f StringScalarMapField[V]) Len(m *Message) int {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return 0
	}
	return (*swiss.Table[uint64, uint32])(unsafe.Pointer(*pp)).Len()
}

func (f StringScalarMapField[V]) Get(m *Message, k string) (V, bool) {
	var zero V
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return zero, false
	}
	if unsafe.Sizeof(zero) == 4 {
		t := (*swiss.Table[uint64, uint32])(unsafe.Pointer(*pp))
		vp := swiss.LookupFuncU64xU32(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: t.Scratch}.Bytes)
		if vp == nil {
			return zero, false
		}
		return *(*V)(unsafe.Pointer(vp)), true
	}
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp))
	vp := swiss.LookupFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: t.Scratch}.Bytes)
	if vp == nil {
		return zero, false
	}
	return *(*V)(unsafe.Pointer(vp)), true
}

func (f StringScalarMapField[V]) Set(m *Message, k string, v V) {
	dm := f.h.checkWrite(m)
	slot := getMutableField[*byte](dm, f.h.offset)
	a := dm.Shared.Arena()
	if unsafe.Sizeof(v) == 4 {
		t := (*swiss.Table[uint64, uint32])(unsafe.Pointer(*slot))
		src := dm.Shared.Src
		if t != nil && t.Scratch != nil {
			src = t.Scratch
		}
		extract := zc.ExtractFrom{Src: src}.Bytes
		rawV := *(*uint32)(unsafe.Pointer(&v))
		if t != nil {
			if existing := swiss.LookupFuncU64xU32(t, xunsafe.StringToSlice[[]byte](k), extract); existing != nil {
				*existing = rawV
				return
			}
		}
		kr := uint64(zc.AllocString(a, k))
		if t == nil {
			size, _ := swiss.Layout[uint64, uint32](4)
			p := a.Alloc(size)
			t = xunsafe.Cast[swiss.Table[uint64, uint32]](p)
			t.Scratch = dm.Shared.Src
			swiss.InitU64xU32(t, 4, nil, extract)
			xunsafe.StoreNoWB(slot, p)
		}
		vp := swiss.InsertU64xU32(t, kr, extract)
		if vp == nil {
			newCap := max(t.Len()*2, 8)
			size, _ := swiss.Layout[uint64, uint32](newCap)
			p := a.Alloc(size)
			nt := xunsafe.Cast[swiss.Table[uint64, uint32]](p)
			nt.Scratch = t.Scratch
			swiss.InitU64xU32(nt, newCap, t, extract)
			xunsafe.StoreNoWB(slot, p)
			vp = swiss.InsertU64xU32(nt, kr, extract)
		}
		*vp = rawV
		return
	}
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*slot))
	src := dm.Shared.Src
	if t != nil && t.Scratch != nil {
		src = t.Scratch
	}
	extract := zc.ExtractFrom{Src: src}.Bytes
	rawV := *(*uint64)(unsafe.Pointer(&v))
	if t != nil {
		if existing := swiss.LookupFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), extract); existing != nil {
			*existing = rawV
			return
		}
	}
	kr := uint64(zc.AllocString(a, k))
	if t == nil {
		size, _ := swiss.Layout[uint64, uint64](4)
		p := a.Alloc(size)
		t = xunsafe.Cast[swiss.Table[uint64, uint64]](p)
		t.Scratch = dm.Shared.Src
		swiss.InitU64xU64(t, 4, nil, extract)
		xunsafe.StoreNoWB(slot, p)
	}
	vp := swiss.InsertU64xU64(t, kr, extract)
	if vp == nil {
		newCap := max(t.Len()*2, 8)
		size, _ := swiss.Layout[uint64, uint64](newCap)
		p := a.Alloc(size)
		nt := xunsafe.Cast[swiss.Table[uint64, uint64]](p)
		nt.Scratch = t.Scratch
		swiss.InitU64xU64(nt, newCap, t, extract)
		xunsafe.StoreNoWB(slot, p)
		vp = swiss.InsertU64xU64(nt, kr, extract)
	}
	*vp = rawV
}

func (f StringScalarMapField[V]) Delete(m *Message, k string) bool {
	dm := f.h.checkWrite(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return false
	}
	var zero V
	if unsafe.Sizeof(zero) == 4 {
		t := (*swiss.Table[uint64, uint32])(unsafe.Pointer(*pp))
		return swiss.DeleteFuncU64xU32(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: t.Scratch}.Bytes)
	}
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp))
	return swiss.DeleteFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: t.Scratch}.Bytes)
}

func (f StringScalarMapField[V]) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if pp := dynamic.GetField[*byte](dm, f.h.offset); pp != nil {
		xunsafe.StoreNoWB(pp, (*byte)(nil))
	}
}

// StringMessageMapField provides zero-reflection, zero-allocation typed access to map<string, Message>.
type StringMessageMapField struct {
	h     fieldHeader
	valTy *tdp.Type
}

func BindStringMessageMap(ty *MessageType, name protoreflect.Name) (StringMessageMapField, error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return StringMessageMapField{}, err
	}
	var out StringMessageMapField
	if err := out.bind(ty, fd); err != nil {
		return StringMessageMapField{}, err
	}
	return out, nil
}

func (f *StringMessageMapField) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsMap() || fd.MapKey().Kind() != protoreflect.StringKind || fd.MapValue().Kind() != protoreflect.MessageKind {
		return fmt.Errorf("hyperpb: field %s is not map<string, message>", fd.FullName())
	}
	h, tf, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	f.valTy = tf.Message
	return nil
}

func (f StringMessageMapField) ValueType() *MessageType { return wrapType(f.valTy) }
func (f StringMessageMapField) Len(m *Message) int      { return (StringStringMapField{h: f.h}).Len(m) }

func (f StringMessageMapField) Get(m *Message, k string) (*Message, bool) {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return nil, false
	}
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp))
	vp := swiss.LookupFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), zc.ExtractFrom{Src: t.Scratch}.Bytes)
	if vp == nil {
		return nil, false
	}
	sub := xunsafe.Addr[dynamic.Message](*vp).AssertValid()
	return wrapMessage(sub), true
}

func (f StringMessageMapField) Mutable(m *Message, k string) *Message {
	dm := f.h.checkWrite(m)
	slot := getMutableField[*byte](dm, f.h.offset)
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*slot))
	src := dm.Shared.Src
	if t != nil && t.Scratch != nil {
		src = t.Scratch
	}
	extract := zc.ExtractFrom{Src: src}.Bytes
	if t != nil {
		if existing := swiss.LookupFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), extract); existing != nil {
			if sub := xunsafe.Addr[dynamic.Message](*existing).AssertValid(); sub != nil {
				return wrapMessage(sub)
			}
			sub := dm.Shared.New(f.valTy)
			*existing = uint64(xunsafe.AddrOf(sub))
			return wrapMessage(sub)
		}
	}
	sub := dm.Shared.New(f.valTy)
	f.setRaw(dm, slot, t, src, k, uint64(xunsafe.AddrOf(sub)))
	return wrapMessage(sub)
}

func (f StringMessageMapField) Set(m *Message, k string, sub *Message) {
	dm := f.h.checkWrite(m)
	if !sub.IsValid() || sub.Descriptor() != f.valTy.Descriptor {
		panic(fmt.Sprintf("hyperpb: map value message type mismatch: want %s", f.valTy.Descriptor.FullName()))
	}
	adopted := adoptMessage(dm.Shared, f.valTy, sub)
	slot := getMutableField[*byte](dm, f.h.offset)
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*slot))
	src := dm.Shared.Src
	if t != nil && t.Scratch != nil {
		src = t.Scratch
	}
	f.setRaw(dm, slot, t, src, k, uint64(xunsafe.AddrOf(adopted)))
}

func (f StringMessageMapField) setRaw(dm *dynamic.Message, slot **byte, t *swiss.Table[uint64, uint64], src *byte, k string, vr uint64) {
	a := dm.Shared.Arena()
	extract := zc.ExtractFrom{Src: src}.Bytes
	if t != nil {
		if existing := swiss.LookupFuncU64xU64(t, xunsafe.StringToSlice[[]byte](k), extract); existing != nil {
			*existing = vr
			return
		}
	}
	kr := uint64(zc.AllocString(a, k))
	if t == nil {
		size, _ := swiss.Layout[uint64, uint64](4)
		p := a.Alloc(size)
		t = xunsafe.Cast[swiss.Table[uint64, uint64]](p)
		t.Scratch = dm.Shared.Src
		swiss.InitU64xU64(t, 4, nil, extract)
		xunsafe.StoreNoWB(slot, p)
	}
	vp := swiss.InsertU64xU64(t, kr, extract)
	if vp == nil {
		newCap := max(t.Len()*2, 8)
		size, _ := swiss.Layout[uint64, uint64](newCap)
		p := a.Alloc(size)
		nt := xunsafe.Cast[swiss.Table[uint64, uint64]](p)
		nt.Scratch = t.Scratch
		swiss.InitU64xU64(nt, newCap, t, extract)
		xunsafe.StoreNoWB(slot, p)
		vp = swiss.InsertU64xU64(nt, kr, extract)
	}
	*vp = vr
}

func (f StringMessageMapField) Delete(m *Message, k string) bool {
	return (StringStringMapField{h: f.h}).Delete(m, k)
}

func (f StringMessageMapField) Clear(m *Message) {
	(StringStringMapField{h: f.h}).Clear(m)
}

// IntStringMapField provides zero-reflection, zero-allocation typed access to map<intK, string>.
type IntStringMapField[K MapIntKey] struct{ h fieldHeader }

func BindIntStringMap[K MapIntKey](ty *MessageType, name protoreflect.Name) (IntStringMapField[K], error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return IntStringMapField[K]{}, err
	}
	var out IntStringMapField[K]
	if err := out.bind(ty, fd); err != nil {
		return IntStringMapField[K]{}, err
	}
	return out, nil
}

func (f *IntStringMapField[K]) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsMap() || fd.MapValue().Kind() != protoreflect.StringKind {
		return fmt.Errorf("hyperpb: field %s is not map<int, string>", fd.FullName())
	}
	if err := checkMapIntKeyType[K](fd.MapKey().Kind()); err != nil {
		return fmt.Errorf("%s key: %w", fd.FullName(), err)
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	return nil
}

func (f IntStringMapField[K]) Len(m *Message) int {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return 0
	}
	return (*swiss.Table[uint32, uint64])(unsafe.Pointer(*pp)).Len()
}

func (f IntStringMapField[K]) Get(m *Message, k K) (string, bool) {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return "", false
	}
	if unsafe.Sizeof(k) == 4 {
		t := (*swiss.Table[uint32, uint64])(unsafe.Pointer(*pp))
		vp := t.Lookup(*(*uint32)(unsafe.Pointer(&k)))
		if vp == nil {
			return "", false
		}
		return zc.Range(*vp).String(t.Scratch), true
	}
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp))
	vp := t.Lookup(*(*uint64)(unsafe.Pointer(&k)))
	if vp == nil {
		return "", false
	}
	return zc.Range(*vp).String(t.Scratch), true
}

func (f IntStringMapField[K]) Set(m *Message, k K, v string) {
	dm := f.h.checkWrite(m)
	slot := getMutableField[*byte](dm, f.h.offset)
	a := dm.Shared.Arena()
	vr := uint64(zc.AllocString(a, v))
	if unsafe.Sizeof(k) == 4 {
		rk := *(*uint32)(unsafe.Pointer(&k))
		t := (*swiss.Table[uint32, uint64])(unsafe.Pointer(*slot))
		if t == nil {
			size, _ := swiss.Layout[uint32, uint64](4)
			p := a.Alloc(size)
			t = xunsafe.Cast[swiss.Table[uint32, uint64]](p)
			t.Scratch = dm.Shared.Src
			t.Init(4, nil, nil)
			xunsafe.StoreNoWB(slot, p)
		}
		vp := t.Insert(rk, nil)
		if vp == nil {
			newCap := max(t.Len()*2, 8)
			size, _ := swiss.Layout[uint32, uint64](newCap)
			p := a.Alloc(size)
			nt := xunsafe.Cast[swiss.Table[uint32, uint64]](p)
			nt.Scratch = t.Scratch
			nt.Init(newCap, t, nil)
			xunsafe.StoreNoWB(slot, p)
			vp = nt.Insert(rk, nil)
		}
		*vp = vr
		return
	}
	rk := *(*uint64)(unsafe.Pointer(&k))
	t := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*slot))
	if t == nil {
		size, _ := swiss.Layout[uint64, uint64](4)
		p := a.Alloc(size)
		t = xunsafe.Cast[swiss.Table[uint64, uint64]](p)
		t.Scratch = dm.Shared.Src
		t.Init(4, nil, nil)
		xunsafe.StoreNoWB(slot, p)
	}
	vp := t.Insert(rk, nil)
	if vp == nil {
		newCap := max(t.Len()*2, 8)
		size, _ := swiss.Layout[uint64, uint64](newCap)
		p := a.Alloc(size)
		nt := xunsafe.Cast[swiss.Table[uint64, uint64]](p)
		nt.Scratch = t.Scratch
		nt.Init(newCap, t, nil)
		xunsafe.StoreNoWB(slot, p)
		vp = nt.Insert(rk, nil)
	}
	*vp = vr
}

func (f IntStringMapField[K]) Delete(m *Message, k K) bool {
	dm := f.h.checkWrite(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return false
	}
	if unsafe.Sizeof(k) == 4 {
		return (*swiss.Table[uint32, uint64])(unsafe.Pointer(*pp)).Delete(*(*uint32)(unsafe.Pointer(&k)))
	}
	return (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp)).Delete(*(*uint64)(unsafe.Pointer(&k)))
}

func (f IntStringMapField[K]) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if pp := dynamic.GetField[*byte](dm, f.h.offset); pp != nil {
		xunsafe.StoreNoWB(pp, (*byte)(nil))
	}
}

// IntScalarMapField provides zero-reflection, zero-allocation typed access to map<intK, V>.
type IntScalarMapField[K MapIntKey, V Scalar] struct{ h fieldHeader }

func BindIntScalarMap[K MapIntKey, V Scalar](ty *MessageType, name protoreflect.Name) (IntScalarMapField[K, V], error) {
	fd, err := resolveFieldByName(ty, name)
	if err != nil {
		return IntScalarMapField[K, V]{}, err
	}
	var out IntScalarMapField[K, V]
	if err := out.bind(ty, fd); err != nil {
		return IntScalarMapField[K, V]{}, err
	}
	return out, nil
}

func (f *IntScalarMapField[K, V]) bind(ty *MessageType, fd protoreflect.FieldDescriptor) error {
	if !fd.IsMap() {
		return fmt.Errorf("hyperpb: field %s is not a map", fd.FullName())
	}
	if err := checkMapIntKeyType[K](fd.MapKey().Kind()); err != nil {
		return fmt.Errorf("%s key: %w", fd.FullName(), err)
	}
	if err := checkScalarGoType[V](fd.MapValue().Kind()); err != nil {
		return fmt.Errorf("%s value: %w", fd.FullName(), err)
	}
	h, _, err := makeFieldHeader(ty, fd)
	if err != nil {
		return err
	}
	f.h = h
	return nil
}

func (f IntScalarMapField[K, V]) Len(m *Message) int {
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return 0
	}
	return (*swiss.Table[uint32, uint32])(unsafe.Pointer(*pp)).Len()
}

func (f IntScalarMapField[K, V]) Get(m *Message, k K) (V, bool) {
	var zero V
	dm := f.h.checkRead(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return zero, false
	}
	switch {
	case unsafe.Sizeof(k) == 4 && unsafe.Sizeof(zero) == 4:
		vp := (*swiss.Table[uint32, uint32])(unsafe.Pointer(*pp)).Lookup(*(*uint32)(unsafe.Pointer(&k)))
		if vp == nil {
			return zero, false
		}
		return *(*V)(unsafe.Pointer(vp)), true
	case unsafe.Sizeof(k) == 4 && unsafe.Sizeof(zero) == 8:
		vp := (*swiss.Table[uint32, uint64])(unsafe.Pointer(*pp)).Lookup(*(*uint32)(unsafe.Pointer(&k)))
		if vp == nil {
			return zero, false
		}
		return *(*V)(unsafe.Pointer(vp)), true
	case unsafe.Sizeof(k) == 8 && unsafe.Sizeof(zero) == 4:
		vp := (*swiss.Table[uint64, uint32])(unsafe.Pointer(*pp)).Lookup(*(*uint64)(unsafe.Pointer(&k)))
		if vp == nil {
			return zero, false
		}
		return *(*V)(unsafe.Pointer(vp)), true
	default:
		vp := (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp)).Lookup(*(*uint64)(unsafe.Pointer(&k)))
		if vp == nil {
			return zero, false
		}
		return *(*V)(unsafe.Pointer(vp)), true
	}
}

func (f IntScalarMapField[K, V]) Set(m *Message, k K, v V) {
	dm := f.h.checkWrite(m)
	slot := getMutableField[*byte](dm, f.h.offset)
	switch {
	case unsafe.Sizeof(k) == 4 && unsafe.Sizeof(v) == 4:
		intMapSet[uint32, uint32](dm, slot, *(*uint32)(unsafe.Pointer(&k)), *(*uint32)(unsafe.Pointer(&v)))
	case unsafe.Sizeof(k) == 4 && unsafe.Sizeof(v) == 8:
		intMapSet[uint32, uint64](dm, slot, *(*uint32)(unsafe.Pointer(&k)), *(*uint64)(unsafe.Pointer(&v)))
	case unsafe.Sizeof(k) == 8 && unsafe.Sizeof(v) == 4:
		intMapSet[uint64, uint32](dm, slot, *(*uint64)(unsafe.Pointer(&k)), *(*uint32)(unsafe.Pointer(&v)))
	default:
		intMapSet[uint64, uint64](dm, slot, *(*uint64)(unsafe.Pointer(&k)), *(*uint64)(unsafe.Pointer(&v)))
	}
}

func (f IntScalarMapField[K, V]) Delete(m *Message, k K) bool {
	dm := f.h.checkWrite(m)
	pp := dynamic.GetField[*byte](dm, f.h.offset)
	if pp == nil || *pp == nil {
		return false
	}
	var zero V
	switch {
	case unsafe.Sizeof(k) == 4 && unsafe.Sizeof(zero) == 4:
		return (*swiss.Table[uint32, uint32])(unsafe.Pointer(*pp)).Delete(*(*uint32)(unsafe.Pointer(&k)))
	case unsafe.Sizeof(k) == 4 && unsafe.Sizeof(zero) == 8:
		return (*swiss.Table[uint32, uint64])(unsafe.Pointer(*pp)).Delete(*(*uint32)(unsafe.Pointer(&k)))
	case unsafe.Sizeof(k) == 8 && unsafe.Sizeof(zero) == 4:
		return (*swiss.Table[uint64, uint32])(unsafe.Pointer(*pp)).Delete(*(*uint64)(unsafe.Pointer(&k)))
	default:
		return (*swiss.Table[uint64, uint64])(unsafe.Pointer(*pp)).Delete(*(*uint64)(unsafe.Pointer(&k)))
	}
}

func (f IntScalarMapField[K, V]) Clear(m *Message) {
	dm := f.h.checkWrite(m)
	if pp := dynamic.GetField[*byte](dm, f.h.offset); pp != nil {
		xunsafe.StoreNoWB(pp, (*byte)(nil))
	}
}

func intMapSet[K swiss.Key, V swiss.Key](dm *dynamic.Message, slot **byte, k K, v V) {
	a := dm.Shared.Arena()
	t := (*swiss.Table[K, V])(unsafe.Pointer(*slot))
	if t == nil {
		size, _ := swiss.Layout[K, V](4)
		p := a.Alloc(size)
		t = xunsafe.Cast[swiss.Table[K, V]](p)
		t.Scratch = dm.Shared.Src
		t.Init(4, nil, nil)
		xunsafe.StoreNoWB(slot, p)
	}
	vp := t.Insert(k, nil)
	if vp == nil {
		newCap := max(t.Len()*2, 8)
		size, _ := swiss.Layout[K, V](newCap)
		p := a.Alloc(size)
		nt := xunsafe.Cast[swiss.Table[K, V]](p)
		nt.Scratch = t.Scratch
		nt.Init(newCap, t, nil)
		xunsafe.StoreNoWB(slot, p)
		vp = nt.Insert(k, nil)
	}
	*vp = v
}

// =========================================================================
// 4. Declarative Zero-Codegen Struct-Tag Binder (Bind / MustBind)
// =========================================================================

type fieldBinder interface {
	bind(ty *MessageType, fd protoreflect.FieldDescriptor) error
}

// Bind populates every exported typed field handle in struct S against ty once
// at startup (validating every field name/number and protobuf kind).
//
// Struct fields can carry a `hyperpb:"field_name"` or `hyperpb:"<number>"` tag;
// untagged exported fields default to snake_case of the Go field name. Use
// `hyperpb:"-"` to skip a field.
//
// Example:
//
//	type EventAccess struct {
//	    ID    hyperpb.ScalarField[uint64]  `hyperpb:"id"`
//	    Page  hyperpb.StringField          `hyperpb:"page"`
//	    Attrs hyperpb.StringStringMapField `hyperpb:"attrs"`
//	}
//	ev := hyperpb.MustBind[EventAccess](eventType)
func Bind[S any](ty *MessageType) (S, error) {
	var out S
	if ty == nil {
		return out, fmt.Errorf("hyperpb.Bind: nil MessageType")
	}
	rv := reflect.ValueOf(&out).Elem()
	rt := rv.Type()
	if rt.Kind() != reflect.Struct {
		return out, fmt.Errorf("hyperpb.Bind: type parameter %s must be a struct", rt)
	}
	for i := range rt.NumField() {
		sf := rt.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag := sf.Tag.Get("hyperpb")
		if tag == "-" {
			continue
		}
		fv := rv.Field(i)
		binder, ok := fv.Addr().Interface().(fieldBinder)
		if !ok {
			return out, fmt.Errorf("hyperpb.Bind: field %s (%s) is not a hyperpb typed field handle", sf.Name, sf.Type)
		}
		var (
			fd  protoreflect.FieldDescriptor
			err error
		)
		if tag == "" {
			fd, err = resolveFieldByName(ty, protoreflect.Name(toSnakeCase(sf.Name)))
		} else if num, parseErr := strconv.Atoi(tag); parseErr == nil && num > 0 {
			fd, err = resolveFieldByNumber(ty, protoreflect.FieldNumber(num))
		} else {
			fd, err = resolveFieldByName(ty, protoreflect.Name(tag))
		}
		if err != nil {
			return out, fmt.Errorf("hyperpb.Bind(%s.%s): %w", rt.Name(), sf.Name, err)
		}
		if err := binder.bind(ty, fd); err != nil {
			return out, fmt.Errorf("hyperpb.Bind(%s.%s): %w", rt.Name(), sf.Name, err)
		}
	}
	return out, nil
}

// MustBind is like [Bind] but panics on any schema or type mismatch.
func MustBind[S any](ty *MessageType) S {
	s, err := Bind[S](ty)
	if err != nil {
		panic(err)
	}
	return s
}

func toSnakeCase(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if i > 0 {
				prev := s[i-1]
				nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || (prev >= 'A' && prev <= 'Z' && nextLower) {
					b.WriteByte('_')
				}
			}
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Keep math imported for future float helpers if unused; verify -0.0 handling.
var _ = math.Float32bits
