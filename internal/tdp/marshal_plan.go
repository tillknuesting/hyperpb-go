package tdp

import (
	"cmp"
	"slices"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// MarshalOp identifies how a compiled field is encoded on the wire.
type MarshalOp uint8

const (
	MarshalOpInvalid MarshalOp = iota
	MarshalOpInt32SignExt // int32, enum (sign-extended to 64-bit varint)
	MarshalOpUint32       // uint32 (zero-extended varint)
	MarshalOpVarint64     // int64, uint64
	MarshalOpSint32       // sint32 (zigzag32)
	MarshalOpSint64       // sint64 (zigzag64)
	MarshalOpFixed32      // fixed32, sfixed32, float
	MarshalOpFixed64      // fixed64, sfixed64, double
	MarshalOpBool         // bool (bitset or oneof byte)
	MarshalOpString       // zc.Range
	MarshalOpBytes        // zc.Range
	MarshalOpMessage      // *dynamic.Message (length-delimited)
	MarshalOpGroup        // *dynamic.Message (StartGroup..EndGroup)

	MarshalOpRepInt32SignExt // repeated.Scalars[byte, int32/EnumNumber]
	MarshalOpRepUint32       // repeated.Scalars[byte, uint32]
	MarshalOpRepVarint64     // repeated.Scalars[byte, int64/uint64]
	MarshalOpRepSint32       // repeated.Zigzags[byte, uint32] (stored zigzag-encoded!)
	MarshalOpRepSint64       // repeated.Zigzags[byte, int64] (stored zigzag-encoded!)
	MarshalOpRepFixed32      // repeated.Scalars[T32, T32]
	MarshalOpRepFixed64      // repeated.Scalars[T64, T64]
	MarshalOpRepBool         // repeated.Bools
	MarshalOpRepString       // repeated.Strings
	MarshalOpRepBytes        // repeated.Bytes
	MarshalOpRepMessage      // repeated.Messages[dynamic.Message]
	MarshalOpRepGroup        // repeated.Messages[dynamic.Message]

	MarshalOpMap // *maps.* (swiss.Table)
)

// MarshalFlags holds per-field boolean properties for the encoder VM.
type MarshalFlags uint8

const (
	MarshalFlagHasPresence MarshalFlags = 1 << iota // explicit presence bit at Offset.Bit
	MarshalFlagOneof                                // multi-variant oneof (Offset.Number != 0)
	MarshalFlagPacked                               // packed repeated encoding
	MarshalFlagCheckUTF8                            // enforce UTF-8 validation on string
	MarshalFlagKeyCheckUTF8                         // enforce UTF-8 validation on map string key
)

// MarshalField is a compact, cache-friendly descriptor used by the single-pass
// backward marshaler.
type MarshalField struct {
	WireTag uint64 // pre-encoded varint tag (or StartGroup tag for groups)
	EndTag  uint64 // EndGroup tag (only used for groups)
	Offset  Offset
	SubType *Type // submessage type (for Message, Group, RepMessage, RepGroup, Map-of-Message)
	Op      MarshalOp
	Flags   MarshalFlags
	KeyKind protoreflect.Kind // map key kind (only for MarshalOpMap)
	ValKind protoreflect.Kind // map val kind (only for MarshalOpMap)
}

func fieldEnforceUTF8(fd protoreflect.FieldDescriptor) bool {
	if fd.Kind() != protoreflect.StringKind {
		return false
	}
	if fd2, ok := fd.(interface{ EnforceUTF8() bool }); ok {
		return fd2.EnforceUTF8()
	}
	return fd.Syntax() == protoreflect.Proto3
}

// BuildMarshalPlan populates Aux.MarshalFields in ascending field-number order
// (which the backward marshaler walks in reverse so wire output is ascending).
func (t *Type) BuildMarshalPlan() {
	if opts, ok := t.Descriptor.Options().(interface{ GetMessageSetWireFormat() bool }); ok && opts.GetMessageSetWireFormat() {
		t.IsMessageSet = true
		return
	}

	fields := make([]MarshalField, 0, len(t.FieldDescriptors))
	for i, fd := range t.FieldDescriptors {
		f := t.ByIndex(i)
		if !f.IsValid() {
			continue
		}

		mf := MarshalField{
			Offset:  f.Offset,
			SubType: f.Message,
		}

		switch {
		case fd.IsMap():
			mf.Op = MarshalOpMap
			mf.WireTag = protowire.EncodeTag(fd.Number(), protowire.BytesType)
			kf := fd.MapKey()
			vf := fd.MapValue()
			mf.KeyKind = kf.Kind()
			mf.ValKind = vf.Kind()
			if fieldEnforceUTF8(kf) {
				mf.Flags |= MarshalFlagKeyCheckUTF8
			}
			if fieldEnforceUTF8(vf) {
				mf.Flags |= MarshalFlagCheckUTF8
			}

		case fd.IsList():
			if fd.IsPacked() {
				mf.Flags |= MarshalFlagPacked
			}
			var wt protowire.Type
			switch fd.Kind() {
			case protoreflect.Int32Kind, protoreflect.EnumKind:
				mf.Op, wt = MarshalOpRepInt32SignExt, protowire.VarintType
			case protoreflect.Uint32Kind:
				mf.Op, wt = MarshalOpRepUint32, protowire.VarintType
			case protoreflect.Int64Kind, protoreflect.Uint64Kind:
				mf.Op, wt = MarshalOpRepVarint64, protowire.VarintType
			case protoreflect.Sint32Kind:
				mf.Op, wt = MarshalOpRepSint32, protowire.VarintType
			case protoreflect.Sint64Kind:
				mf.Op, wt = MarshalOpRepSint64, protowire.VarintType
			case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
				mf.Op, wt = MarshalOpRepFixed32, protowire.Fixed32Type
			case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
				mf.Op, wt = MarshalOpRepFixed64, protowire.Fixed64Type
			case protoreflect.BoolKind:
				mf.Op, wt = MarshalOpRepBool, protowire.VarintType
			case protoreflect.StringKind:
				mf.Op, wt = MarshalOpRepString, protowire.BytesType
				if fieldEnforceUTF8(fd) {
					mf.Flags |= MarshalFlagCheckUTF8
				}
			case protoreflect.BytesKind:
				mf.Op, wt = MarshalOpRepBytes, protowire.BytesType
			case protoreflect.MessageKind:
				mf.Op, wt = MarshalOpRepMessage, protowire.BytesType
			case protoreflect.GroupKind:
				mf.Op, wt = MarshalOpRepGroup, protowire.StartGroupType
				mf.EndTag = protowire.EncodeTag(fd.Number(), protowire.EndGroupType)
			}
			if mf.Flags&MarshalFlagPacked != 0 {
				mf.WireTag = protowire.EncodeTag(fd.Number(), protowire.BytesType)
			} else {
				mf.WireTag = protowire.EncodeTag(fd.Number(), wt)
			}

		default:
			if f.Offset.Number != 0 {
				mf.Flags |= MarshalFlagOneof
			} else if fd.HasPresence() && fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind {
				mf.Flags |= MarshalFlagHasPresence
			}
			var wt protowire.Type
			switch fd.Kind() {
			case protoreflect.Int32Kind, protoreflect.EnumKind:
				mf.Op, wt = MarshalOpInt32SignExt, protowire.VarintType
			case protoreflect.Uint32Kind:
				mf.Op, wt = MarshalOpUint32, protowire.VarintType
			case protoreflect.Int64Kind, protoreflect.Uint64Kind:
				mf.Op, wt = MarshalOpVarint64, protowire.VarintType
			case protoreflect.Sint32Kind:
				mf.Op, wt = MarshalOpSint32, protowire.VarintType
			case protoreflect.Sint64Kind:
				mf.Op, wt = MarshalOpSint64, protowire.VarintType
			case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
				mf.Op, wt = MarshalOpFixed32, protowire.Fixed32Type
			case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
				mf.Op, wt = MarshalOpFixed64, protowire.Fixed64Type
			case protoreflect.BoolKind:
				mf.Op, wt = MarshalOpBool, protowire.VarintType
			case protoreflect.StringKind:
				mf.Op, wt = MarshalOpString, protowire.BytesType
				if fieldEnforceUTF8(fd) {
					mf.Flags |= MarshalFlagCheckUTF8
				}
			case protoreflect.BytesKind:
				mf.Op, wt = MarshalOpBytes, protowire.BytesType
			case protoreflect.MessageKind:
				mf.Op, wt = MarshalOpMessage, protowire.BytesType
			case protoreflect.GroupKind:
				mf.Op, wt = MarshalOpGroup, protowire.StartGroupType
				mf.EndTag = protowire.EncodeTag(fd.Number(), protowire.EndGroupType)
			}
			mf.WireTag = protowire.EncodeTag(fd.Number(), wt)
		}

		fields = append(fields, mf)
	}

	// Sort in ascending field-number order so reverse backward marshaling emits
	// canonical ascending field numbers on the wire.
	slices.SortFunc(fields, func(a, b MarshalField) int {
		na, _ := protowire.DecodeTag(a.WireTag)
		nb, _ := protowire.DecodeTag(b.WireTag)
		return cmp.Compare(na, nb)
	})
	t.MarshalFields = fields
}
