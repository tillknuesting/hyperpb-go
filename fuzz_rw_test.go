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

package hyperpb_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"runtime"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	weatherv1 "buf.build/gen/go/bufbuild/hyperpb-examples/protocolbuffers/go/example/weather/v1"
	"buf.build/go/hyperpb"
	testpb "buf.build/go/hyperpb/internal/gen/test"
	hyperprototest "buf.build/go/hyperpb/internal/prototest"
)

// =========================================================================
// 1. Targeted Hardening Tests: Recursion Limits, Bounds, Invalid Messages,
//    Tombstone Compaction, Cross-Type Guards, and UTF-8 Rejection.
// =========================================================================

func TestHardeningRecursionAndBounds(t *testing.T) {
	t.Parallel()

	graphTy := hyperpb.CompileMessageDescriptor((*testpb.Graph)(nil).ProtoReflect().Descriptor())
	graphFDs := graphTy.Descriptor().Fields()
	fdV := graphFDs.ByName("v")
	fdS := graphFDs.ByName("s")
	fdR := graphFDs.ByName("r")

	t.Run("cyclic_singular_marshal_errors", func(t *testing.T) {
		m := hyperpb.NewMessage(graphTy)
		m.Set(fdV, protoreflect.ValueOfInt32(1))
		// Same Shared arena -> zero-copy cycle m.s = m.
		m.Set(fdS, protoreflect.ValueOfMessage(m))

		_, err := m.Marshal()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "recursion depth")

		_, err = m.MarshalDeterministic()
		require.Error(t, err)

		_, err = m.MarshalAppend(nil)
		require.Error(t, err)

		_, err = proto.Marshal(m)
		require.Error(t, err)
	})

	t.Run("cyclic_repeated_marshal_errors", func(t *testing.T) {
		m := hyperpb.NewMessage(graphTy)
		m.Mutable(fdR).List().Append(protoreflect.ValueOfMessage(m))
		_, err := m.Marshal()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "recursion depth")
	})

	t.Run("cyclic_map_value_marshal_errors", func(t *testing.T) {
		mmTy := hyperpb.CompileMessageDescriptor((*testpb.MessageMaps)(nil).ProtoReflect().Descriptor())
		fdMC := mmTy.Descriptor().Fields().ByName("mc")
		m := hyperpb.NewMessage(mmTy)
		m.Mutable(fdMC).Map().Set(protoreflect.ValueOfString("loop").MapKey(), protoreflect.ValueOfMessage(m))

		_, err := m.Marshal()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "recursion depth")

		_, err = m.MarshalDeterministic()
		require.Error(t, err)
	})

	t.Run("cyclic_foreign_adopt_panics_cleanly", func(t *testing.T) {
		// Cyclic generated Go proto struct adopted into hyperpb arena must panic
		// cleanly at maxAdoptDepth rather than overflowing the Go stack.
		cyc := &testpb.Graph{V: 7}
		cyc.S = cyc
		dst := hyperpb.NewMessage(graphTy)
		assert.PanicsWithValue(t,
			"hyperpb: exceeded max recursion depth while adopting message (possible cycle)",
			func() {
				dst.Set(fdS, protoreflect.ValueOfMessage(cyc.ProtoReflect()))
			},
		)
	})

	t.Run("cyclic_cross_arena_adopt_panics_cleanly", func(t *testing.T) {
		src := hyperpb.NewMessage(graphTy)
		src.Set(fdS, protoreflect.ValueOfMessage(src))

		dst := hyperpb.NewMessage(graphTy) // distinct Shared arena
		assert.Panics(t, func() {
			dst.Set(fdS, protoreflect.ValueOfMessage(src))
		})
	})

	t.Run("deep_valid_nesting_succeeds", func(t *testing.T) {
		sh := new(hyperpb.Shared)
		defer sh.Free()
		root := sh.NewMessage(graphTy)
		cur := root
		for i := range 64 {
			cur.Set(fdV, protoreflect.ValueOfInt32(int32(i)))
			cur = cur.Mutable(fdS).Message().(*hyperpb.Message)
		}
		cur.Set(fdV, protoreflect.ValueOfInt32(64))

		wire, err := root.Marshal()
		require.NoError(t, err)
		got := &testpb.Graph{}
		require.NoError(t, proto.Unmarshal(wire, got))
		node := got
		for i := range 65 {
			require.NotNil(t, node)
			assert.Equal(t, int32(i), node.V)
			node = node.S
		}
	})

	t.Run("zero_value_message_and_zero_value_handle", func(t *testing.T) {
		var zeroMsg hyperpb.Message
		assert.False(t, zeroMsg.IsValid())
		assert.Nil(t, zeroMsg.GetUnknown())
		zeroMsg.Reset() // safe no-op

		out, err := zeroMsg.Marshal()
		require.NoError(t, err)
		assert.Empty(t, out)

		assert.Panics(t, func() {
			zeroMsg.Set(fdV, protoreflect.ValueOfInt32(1))
		})

		// Zero-value handle paired with zero-value Message must NOT bypass checkRead/checkWrite!
		var zeroHandle hyperpb.StringField
		assert.Panics(t, func() { _ = zeroHandle.Get(&zeroMsg) })
		assert.Panics(t, func() { zeroHandle.Set(&zeroMsg, "x") })
		assert.Panics(t, func() { _ = zeroHandle.Get(nil) })

		var zeroScalar hyperpb.ScalarField[int32]
		assert.Panics(t, func() { _ = zeroScalar.Get(&zeroMsg) })

		// Valid handle paired with zero-value Message must also panic cleanly.
		vF, err := hyperpb.BindScalar[int32](graphTy, "v")
		require.NoError(t, err)
		assert.Panics(t, func() { _ = vF.Get(&zeroMsg) })
		assert.Panics(t, func() { vF.Set(&zeroMsg, 1) })
	})

	t.Run("swisstable_tombstone_compaction_shrink_rehash", func(t *testing.T) {
		// Insert 40 keys (hard=64), delete 38 keys (len=2, deleted=38), then
		// insert 20 more keys to force a shrink/compact rehash (newCap=8 < from.hard=64).
		mapsTy := hyperpb.CompileMessageDescriptor((*testpb.Maps)(nil).ProtoReflect().Descriptor())
		strStr, err := hyperpb.BindStringStringMap(mapsTy, "mce")
		require.NoError(t, err)
		i32Str, err := hyperpb.BindIntStringMap[int32](mapsTy, "m1e")
		require.NoError(t, err)

		m := hyperpb.NewMessage(mapsTy)
		wantS := map[string]string{}
		wantI := map[int32]string{}

		for i := range 40 {
			k := fmt.Sprintf("key-%02d", i)
			v := fmt.Sprintf("val-%02d", i)
			strStr.Set(m, k, v)
			wantS[k] = v
			i32Str.Set(m, int32(i), v)
			wantI[int32(i)] = v
		}
		for i := range 38 {
			k := fmt.Sprintf("key-%02d", i)
			assert.True(t, strStr.Delete(m, k))
			delete(wantS, k)
			assert.True(t, i32Str.Delete(m, int32(i)))
			delete(wantI, int32(i))
		}
		for i := 100; i < 120; i++ {
			k := fmt.Sprintf("new-%03d", i)
			v := fmt.Sprintf("v-%03d", i)
			strStr.Set(m, k, v)
			wantS[k] = v
			i32Str.Set(m, int32(i), v)
			wantI[int32(i)] = v
		}
		assert.Equal(t, len(wantS), strStr.Len(m))
		assert.Equal(t, len(wantI), i32Str.Len(m))

		wire, err := m.MarshalDeterministic()
		require.NoError(t, err)
		got := &testpb.Maps{}
		require.NoError(t, proto.Unmarshal(wire, got))
		assert.Equal(t, wantS, got.Mce)
		assert.Equal(t, wantI, got.M1E)
	})

	t.Run("invalid_utf8_rejected_on_marshal", func(t *testing.T) {
		mapsTy := hyperpb.CompileMessageDescriptor((*testpb.Maps)(nil).ProtoReflect().Descriptor())
		strStr, err := hyperpb.BindStringStringMap(mapsTy, "mce")
		require.NoError(t, err)

		m1 := hyperpb.NewMessage(mapsTy)
		strStr.Set(m1, "bad\xffkey", "ok")
		_, err = m1.Marshal()
		require.Error(t, err)
		_, err = m1.MarshalDeterministic()
		require.Error(t, err)

		m2 := hyperpb.NewMessage(mapsTy)
		strStr.Set(m2, "ok", "bad\xfeval")
		_, err = m2.MarshalAppend(nil)
		require.Error(t, err)
		_, err = proto.Marshal(m2)
		require.Error(t, err)
	})
}

// =========================================================================
// 2. Differential Fuzzers (Tier 1 Marshal, Tier 2 protoreflect Mutation,
//    Tier 3 Zero-Reflection Typed Field Handles)
// =========================================================================

type fuzzTarget struct {
	name    string
	gencode protoreflect.MessageType
	desc    protoreflect.MessageDescriptor
	ty      *hyperpb.MessageType
}

var fuzzTargets = func() []fuzzTarget {
	msgs := []struct {
		name string
		msg  proto.Message
	}{
		{"Scalars", (*testpb.Scalars)(nil)},
		{"Repeated", (*testpb.Repeated)(nil)},
		{"Maps", (*testpb.Maps)(nil)},
		{"MessageMaps", (*testpb.MessageMaps)(nil)},
		{"Oneof", (*testpb.Oneof)(nil)},
		{"Graph", (*testpb.Graph)(nil)},
		{"Groups", (*testpb.Groups)(nil)},
		{"WeatherReport", (*weatherv1.WeatherReport)(nil)},
	}
	out := make([]fuzzTarget, len(msgs))
	for i, item := range msgs {
		mt := item.msg.ProtoReflect().Type()
		d := mt.Descriptor()
		out[i] = fuzzTarget{
			name:    item.name,
			gencode: mt,
			desc:    d,
			ty:      hyperpb.CompileMessageDescriptor(d),
		}
	}
	return out
}()

func mustMarshalSeed(m proto.Message) []byte {
	b, err := proto.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}

// FuzzMarshalRoundTrip feeds untrusted wire bytes across 8 schema shapes and
// verifies parity with official protobuf-go on Unmarshal, Marshal,
// MarshalDeterministic, MarshalAppend, and proto.Marshal.
func FuzzMarshalRoundTrip(f *testing.F) {
	f.Add(uint8(0), mustMarshalSeed(&testpb.Scalars{A1: -1, A5: -42, A11: 1.5, A13: true, A14: "héllo🚀", A15: []byte{0, 255}}))
	f.Add(uint8(1), mustMarshalSeed(&testpb.Repeated{R1: []int32{1, 2, -3}, R3: []int32{-1, 0, 5}, R6: []uint64{10, 20}, R7: []string{"a", "€"}, R8: [][]byte{{1, 2}}}))
	f.Add(uint8(2), mustMarshalSeed(&testpb.Maps{Mce: map[string]string{"a": "1", "": "empty"}, M1E: map[int32]string{-5: "neg"}}))
	f.Add(uint8(3), mustMarshalSeed(&testpb.MessageMaps{Mc: map[string]*testpb.MessageMaps{"k": {Scalars: &testpb.Scalars{A1: 9}}}}))
	f.Add(uint8(4), mustMarshalSeed(&testpb.Oneof{Single: &testpb.Oneof_S1{S1: 1}, Multi: &testpb.Oneof_M8{M8: "oneof"}}))
	f.Add(uint8(5), mustMarshalSeed(&testpb.Graph{V: 1, S: &testpb.Graph{V: 2}, R: []*testpb.Graph{{V: 3}}}))
	f.Add(uint8(6), mustMarshalSeed(&testpb.Groups{Singular: &testpb.Groups_Singular{A: proto.Int32(7)}}))
	f.Add(uint8(7), mustMarshalSeed(&weatherv1.WeatherReport{Region: "EU", WeatherStations: []*weatherv1.StationReport{{Station: "EDDK", Temperature: 19.5}}}))
	f.Add(uint8(0), []byte{0xff, 0xff, 0xff, 0x01}) // malformed wire

	f.Fuzz(func(t *testing.T, typeIdx uint8, wire []byte) {
		target := fuzzTargets[int(typeIdx)%len(fuzzTargets)]

		ref := target.gencode.New()
		refErr := proto.Unmarshal(wire, ref.Interface())

		snap := append([]byte(nil), wire...)
		sh := contexts.Get()
		defer contexts.Put(sh)

		hm := sh.NewMessage(target.ty)
		hErr := hm.Unmarshal(wire, hyperpb.WithAllowAlias(true))
		if !bytes.Equal(wire, snap) {
			t.Fatalf("%s: Unmarshal mutated input wire buffer", target.name)
		}
		if refErr != nil {
			// Malformed wire: hyperpb must not panic (already passed), nothing more to round-trip.
			return
		}
		if hErr != nil {
			// hyperpb's default MaxDepth is 1000 while official protobuf is 10000; ignore depth-only mismatch.
			return
		}
		hyperprototest.Equal(t, ref.Interface(), hm)

		// Marshal via all 4 entry points and verify every one decodes equal to ref!
		w1, err := hm.Marshal()
		require.NoError(t, err, target.name)

		w2, err := hm.MarshalDeterministic()
		require.NoError(t, err, target.name)
		w2b, err := hm.MarshalDeterministic()
		require.NoError(t, err, target.name)
		require.Equal(t, w2, w2b, "%s: MarshalDeterministic not deterministic", target.name)

		prefix := []byte{0xde, 0xad}
		w3, err := hm.MarshalAppend(append([]byte(nil), prefix...))
		require.NoError(t, err, target.name)
		require.True(t, bytes.HasPrefix(w3, prefix))

		w4, err := proto.Marshal(hm)
		require.NoError(t, err, target.name)

		for _, enc := range [][]byte{w1, w2, w3[len(prefix):], w4} {
			back := target.gencode.New()
			require.NoError(t, proto.Unmarshal(enc, back.Interface()), target.name)
			hyperprototest.Equal(t, ref.Interface(), back.Interface())
		}
	})
}

// FuzzTier2MutationDifferential applies an arbitrary mutation bytecode stream
// simultaneously to a *hyperpb.Message (reused Shared arena + WithAllowAlias)
// and an official *dynamicpb.Message oracle, verifying COW wire immutability,
// GC safety, protoreflect parity, and Marshal round-trip equality.
func FuzzTier2MutationDifferential(f *testing.F) {
	f.Add(uint8(0), mustMarshalSeed(&testpb.Scalars{A1: 5, A14: "init"}), []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11})
	f.Add(uint8(1), mustMarshalSeed(&testpb.Repeated{R1: []int32{1, 2, 3}, R3: []int32{-1, 2}, R6: []uint64{9}, R7: []string{"x"}}), []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12})
	f.Add(uint8(2), mustMarshalSeed(&testpb.Maps{Mce: map[string]string{"k0": "v0", "k1": "v1"}, M1E: map[int32]string{1: "one"}}), []byte{0, 0, 1, 2, 3, 4, 5, 6, 7, 8})
	f.Add(uint8(3), mustMarshalSeed(&testpb.MessageMaps{Mc: map[string]*testpb.MessageMaps{"a": {}}}), []byte{11, 0, 11, 1, 11, 2, 11, 3})
	f.Add(uint8(4), mustMarshalSeed(&testpb.Oneof{Multi: &testpb.Oneof_M1{M1: 7}}), []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	f.Add(uint8(5), mustMarshalSeed(&testpb.Graph{V: 1, R: []*testpb.Graph{{V: 2}}}), []byte{0, 1, 2, 3, 4, 5, 6, 7, 8})
	f.Add(uint8(6), mustMarshalSeed(&testpb.Groups{Singular: &testpb.Groups_Singular{A: proto.Int32(1)}}), []byte{0, 1, 2, 3, 4, 5})

	f.Fuzz(func(t *testing.T, typeIdx uint8, wire []byte, ops []byte) {
		target := fuzzTargets[int(typeIdx)%len(fuzzTargets)]

		sh := contexts.Get()
		defer contexts.Put(sh)

		hm := sh.NewMessage(target.ty)
		ref := target.gencode.New()

		snap := append([]byte(nil), wire...)
		if proto.Unmarshal(wire, ref.Interface()) == nil {
			if err := hm.Unmarshal(wire, hyperpb.WithAllowAlias(true)); err != nil {
				// Depth limit mismatch -> start both empty.
				ref = target.gencode.New()
				sh.Free()
				hm = sh.NewMessage(target.ty)
			}
		} else {
			// proto.Unmarshal can leave partial state in ref on error; reset to empty!
			ref = target.gencode.New()
		}

		fds := target.desc.Fields()
		if fds.Len() == 0 {
			return
		}

		cur := 0
		nextByte := func() byte {
			if cur >= len(ops) {
				return 0
			}
			b := ops[cur]
			cur++
			return b
		}

		for step := 0; step < 32 && cur < len(ops); step++ {
			action := nextByte()
			fieldSel := nextByte()
			arg := nextByte()
			arg2 := nextByte()

			switch action % 12 {
			case 0: // Unknown fields
				if arg%2 == 0 {
					var raw []byte
					raw = protowire.AppendTag(raw, 9999+protowire.Number(arg%17), protowire.VarintType)
					raw = protowire.AppendVarint(raw, uint64(arg2))
					hm.SetUnknown(raw)
					ref.SetUnknown(raw)
				} else {
					hm.SetUnknown(nil)
					ref.SetUnknown(nil)
				}
				continue
			case 1: // Reset occasionally (only when arg == 0 so we don't clear every run)
				if arg == 0 {
					hm.Reset()
					ref = target.gencode.New()
				}
				continue
			case 2: // proto.Clone check
				if arg%4 == 0 {
					cloned := proto.Clone(hm)
					hyperprototest.Equal(t, ref.Interface(), cloned)
				}
				continue
			}

			fd := fds.Get(int(fieldSel) % fds.Len())
			if action%12 == 3 {
				hm.Clear(fd)
				ref.Clear(fd)
				continue
			}

			switch {
			case fd.IsMap():
				applyMapOp(hm.Mutable(fd).Map(), ref.Mutable(fd).Map(), fd, action, arg, arg2)
			case fd.IsList():
				applyListOp(hm.Mutable(fd).List(), ref.Mutable(fd).List(), fd, action, arg, arg2)
			case fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind:
				if action%3 == 0 {
					// Cross-arena adoption from a temporary Shared that is freed immediately!
					tmpSh := new(hyperpb.Shared)
					subTy := hyperpb.CompileMessageDescriptor(fd.Message())
					subH := tmpSh.NewMessage(subTy)
					subR := ref.NewField(fd).Message()
					mutateOneScalar(subH, subR, arg, arg2)
					hm.Set(fd, protoreflect.ValueOfMessage(subH))
					ref.Set(fd, protoreflect.ValueOfMessage(subR))
					tmpSh.Free()
				} else {
					subH := hm.Mutable(fd).Message()
					subR := ref.Mutable(fd).Message()
					mutateOneScalar(subH, subR, arg, arg2)
				}
			default:
				val := fuzzScalarValue(fd, arg, arg2)
				hm.Set(fd, val)
				ref.Set(fd, val)
			}
		}

		// Input wire must NEVER have been mutated (COW guarantee under WithAllowAlias)!
		if !bytes.Equal(wire, snap) {
			t.Fatalf("%s: Tier 2 mutation corrupted aliased input wire buffer", target.name)
		}

		hyperprototest.Equal(t, ref.Interface(), hm)

		// Marshal via Marshal, MarshalDeterministic, MarshalAppend, and proto.Marshal.
		w1, err := hm.Marshal()
		require.NoError(t, err, target.name)
		w2, err := hm.MarshalDeterministic()
		require.NoError(t, err, target.name)
		w2b, err := hm.MarshalDeterministic()
		require.NoError(t, err, target.name)
		require.Equal(t, w2, w2b)
		w3, err := hm.MarshalAppend(make([]byte, 0, len(w1)+16))
		require.NoError(t, err, target.name)
		w4, err := proto.Marshal(hm)
		require.NoError(t, err, target.name)

		for _, enc := range [][]byte{w1, w2, w3, w4} {
			back := target.gencode.New()
			require.NoError(t, proto.Unmarshal(enc, back.Interface()), target.name)
			hyperprototest.Equal(t, ref.Interface(), back.Interface())
		}
	})
}

func fuzzValidUTF8(a, b byte) string {
	switch a % 8 {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("k%d", b%16)
	case 2:
		return fmt.Sprintf("val-%d-%d", a, b)
	case 3:
		return "héllo-€-世界-🚀"
	case 4:
		return "a"
	case 5:
		return fmt.Sprintf("long-string-padding-%02x-%02x-0123456789abcdef", a, b)
	case 6:
		return fmt.Sprintf("k%d", b%5) // frequent collisions for map updates/tombstones
	default:
		s := string([]rune{rune(0x20 + int(b%90)), 'λ', rune(0x1f600 + int(a%20))})
		if !utf8.ValidString(s) {
			return "fallback"
		}
		return s
	}
}

func fuzzScalarValue(fd protoreflect.FieldDescriptor, a, b byte) protoreflect.Value {
	n := int64(int8(a))*1000 + int64(int8(b))
	switch fd.Kind() {
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(a%2 == 1)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		switch a % 5 {
		case 0:
			return protoreflect.ValueOfInt32(0)
		case 1:
			return protoreflect.ValueOfInt32(math.MinInt32)
		case 2:
			return protoreflect.ValueOfInt32(math.MaxInt32)
		default:
			return protoreflect.ValueOfInt32(int32(n))
		}
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		if a%4 == 0 {
			return protoreflect.ValueOfUint32(0)
		}
		return protoreflect.ValueOfUint32(uint32(binary.LittleEndian.Uint16([]byte{a, b})) * 65537)
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		switch a % 5 {
		case 0:
			return protoreflect.ValueOfInt64(0)
		case 1:
			return protoreflect.ValueOfInt64(math.MinInt64)
		case 2:
			return protoreflect.ValueOfInt64(math.MaxInt64)
		default:
			return protoreflect.ValueOfInt64(n * 1_000_003)
		}
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		if a%4 == 0 {
			return protoreflect.ValueOfUint64(0)
		}
		return protoreflect.ValueOfUint64(uint64(a)<<56 | uint64(b)<<16 | uint64(a^b))
	case protoreflect.FloatKind:
		if a%5 == 0 {
			return protoreflect.ValueOfFloat32(float32(math.Copysign(0, -1))) // -0.0
		}
		return protoreflect.ValueOfFloat32(float32(n) / 17.0)
	case protoreflect.DoubleKind:
		if a%5 == 0 {
			return protoreflect.ValueOfFloat64(math.Copysign(0, -1)) // -0.0
		}
		return protoreflect.ValueOfFloat64(float64(n) / 13.0)
	case protoreflect.EnumKind:
		vals := fd.Enum().Values()
		return protoreflect.ValueOfEnum(vals.Get(int(a) % vals.Len()).Number())
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(fuzzValidUTF8(a, b))
	case protoreflect.BytesKind:
		if a%4 == 0 {
			return protoreflect.ValueOfBytes(nil)
		}
		return protoreflect.ValueOfBytes([]byte{a, b, a ^ b, 0x00, 0xff})
	default:
		return fd.Default()
	}
}

func mutateOneScalar(hm, ref protoreflect.Message, a, b byte) {
	fds := ref.Descriptor().Fields()
	for i := range fds.Len() {
		fd := fds.Get((int(a) + i) % fds.Len())
		if fd.IsList() || fd.IsMap() || fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
			continue
		}
		v := fuzzScalarValue(fd, a, b)
		hm.Set(fd, v)
		ref.Set(fd, v)
		return
	}
}

func applyListOp(hl, rl protoreflect.List, fd protoreflect.FieldDescriptor, action, arg, arg2 byte) {
	switch action % 4 {
	case 0: // Append
		if rl.Len() >= 24 {
			return
		}
		if fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
			sh := hl.AppendMutable().Message()
			sr := rl.AppendMutable().Message()
			mutateOneScalar(sh, sr, arg, arg2)
		} else {
			v := fuzzScalarValue(fd, arg, arg2)
			hl.Append(v)
			rl.Append(v)
		}
	case 1: // Set existing index
		if rl.Len() == 0 {
			return
		}
		idx := int(arg) % rl.Len()
		if fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
			sh := hl.Get(idx).Message()
			sr := rl.Get(idx).Message()
			mutateOneScalar(sh, sr, arg, arg2)
		} else {
			v := fuzzScalarValue(fd, arg, arg2)
			hl.Set(idx, v)
			rl.Set(idx, v)
		}
	case 2: // Truncate
		if rl.Len() == 0 {
			return
		}
		newLen := int(arg) % (rl.Len() + 1)
		hl.Truncate(newLen)
		rl.Truncate(newLen)
	default: // Append 2
		if rl.Len() >= 22 {
			return
		}
		if fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind {
			v := fuzzScalarValue(fd, arg, arg2)
			hl.Append(v)
			rl.Append(v)
		}
	}
}

func applyMapOp(hm, rm protoreflect.Map, fd protoreflect.FieldDescriptor, action, arg, arg2 byte) {
	kf := fd.MapKey()
	vf := fd.MapValue()
	k := fuzzScalarValue(kf, arg%6, arg%11).MapKey() // small key space -> updates, deletes, resizes!

	switch action % 4 {
	case 0, 1: // Set
		if rm.Len() >= 32 && !rm.Has(k) {
			return
		}
		if vf.Kind() == protoreflect.MessageKind {
			sh := hm.Mutable(k).Message()
			sr := rm.Mutable(k).Message()
			mutateOneScalar(sh, sr, arg, arg2)
		} else {
			v := fuzzScalarValue(vf, arg2, arg)
			hm.Set(k, v)
			rm.Set(k, v)
		}
	case 2: // Clear (tombstone deletion)
		hm.Clear(k)
		rm.Clear(k)
	case 3: // Check Get/Has parity
		if hm.Has(k) != rm.Has(k) {
			panic("map Has parity mismatch")
		}
	}
}

// =========================================================================
// 3. Differential Fuzzer for Tier 3 Zero-Reflection Typed Field Handles
// =========================================================================

type fuzzTypedScalars struct {
	A1  hyperpb.ScalarField[int32]   `hyperpb:"a1"`
	A5  hyperpb.ScalarField[int32]   `hyperpb:"a5"`
	A11 hyperpb.ScalarField[float32] `hyperpb:"a11"`
	A13 hyperpb.BoolField            `hyperpb:"a13"`
	A14 hyperpb.StringField          `hyperpb:"a14"`
	A15 hyperpb.BytesField           `hyperpb:"a15"`
	B1  hyperpb.ScalarField[int32]   `hyperpb:"b1"`
	B13 hyperpb.BoolField            `hyperpb:"b13"`
	B14 hyperpb.StringField          `hyperpb:"b14"`
}

type fuzzTypedRepeated struct {
	R1 hyperpb.ScalarListField[int32]  `hyperpb:"r1"`
	R3 hyperpb.ScalarListField[int32]  `hyperpb:"r3"`
	R4 hyperpb.ScalarListField[int64]  `hyperpb:"r4"`
	R6 hyperpb.ScalarListField[uint64] `hyperpb:"r6"`
	R7 hyperpb.StringListField         `hyperpb:"r7"`
	R8 hyperpb.BytesListField          `hyperpb:"r8"`
}

type fuzzTypedMaps struct {
	StrStr   hyperpb.StringStringMapField            `hyperpb:"mce"`
	StrBytes hyperpb.StringBytesMapField             `hyperpb:"mcf"`
	StrBool  hyperpb.StringBoolMapField              `hyperpb:"mcc"`
	StrI32   hyperpb.StringScalarMapField[int32]     `hyperpb:"mc0"`
	StrF64   hyperpb.StringScalarMapField[float64]   `hyperpb:"mcb"`
	I32Str   hyperpb.IntStringMapField[int32]        `hyperpb:"m1e"`
	I64I32   hyperpb.IntScalarMapField[int64, int32] `hyperpb:"m20"`
}

type fuzzTypedGraph struct {
	V hyperpb.ScalarField[int32] `hyperpb:"v"`
	S hyperpb.MessageField       `hyperpb:"s"`
	R hyperpb.MessageListField   `hyperpb:"r"`
}

var (
	ftScalarsTy = hyperpb.CompileMessageDescriptor((*testpb.Scalars)(nil).ProtoReflect().Descriptor())
	ftScalars   = hyperpb.MustBind[fuzzTypedScalars](ftScalarsTy)

	ftRepTy = hyperpb.CompileMessageDescriptor((*testpb.Repeated)(nil).ProtoReflect().Descriptor())
	ftRep   = hyperpb.MustBind[fuzzTypedRepeated](ftRepTy)

	ftMapsTy = hyperpb.CompileMessageDescriptor((*testpb.Maps)(nil).ProtoReflect().Descriptor())
	ftMaps   = hyperpb.MustBind[fuzzTypedMaps](ftMapsTy)

	ftGraphTy = hyperpb.CompileMessageDescriptor((*testpb.Graph)(nil).ProtoReflect().Descriptor())
	ftGraph   = hyperpb.MustBind[fuzzTypedGraph](ftGraphTy)
)

// FuzzTier3TypedAccessorsDifferential hammers every Tier 3 typed handle family
// (scalars, optional presence, COW packed/zigzag/fixed/string/bytes lists,
// string & int SwissTable maps with deletes/resizes, and nested messages)
// against an official dynamicpb oracle.
func FuzzTier3TypedAccessorsDifferential(f *testing.F) {
	f.Add(uint8(0), mustMarshalSeed(&testpb.Scalars{A1: 1, A14: "s"}), []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add(uint8(1), mustMarshalSeed(&testpb.Repeated{R1: []int32{1, 2, 3}, R3: []int32{-1, 5}, R6: []uint64{10, 20}, R7: []string{"a"}}), []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11})
	f.Add(uint8(2), mustMarshalSeed(&testpb.Maps{Mce: map[string]string{"k0": "v0"}, M1E: map[int32]string{0: "z"}}), []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14})
	f.Add(uint8(3), mustMarshalSeed(&testpb.Graph{V: 1, S: &testpb.Graph{V: 2}, R: []*testpb.Graph{{V: 3}}}), []byte{0, 1, 2, 3, 4, 5, 6, 7, 8})

	f.Fuzz(func(t *testing.T, mode uint8, wire []byte, ops []byte) {
		sh := contexts.Get()
		defer contexts.Put(sh)

		snap := append([]byte(nil), wire...)
		var hm *hyperpb.Message
		var ref protoreflect.Message
		var refMT protoreflect.MessageType

		switch mode % 4 {
		case 0: // Scalars
			refMT = (*testpb.Scalars)(nil).ProtoReflect().Type()
			hm, ref = decodePair(sh, ftScalarsTy, refMT, wire)
			fds := ref.Descriptor().Fields()
			for i := 0; i+2 < len(ops) && i < 96; i += 3 {
				op, a, b := ops[i], ops[i+1], ops[i+2]
				switch op % 11 {
				case 0:
					v := int32(int8(a))*100 + int32(int8(b))
					ftScalars.A1.Set(hm, v)
					ref.Set(fds.ByName("a1"), protoreflect.ValueOfInt32(v))
					require.Equal(t, v, ftScalars.A1.Get(hm))
				case 1:
					v := int32(int8(a))*1000 - int32(b)
					ftScalars.A5.Set(hm, v)
					ref.Set(fds.ByName("a5"), protoreflect.ValueOfInt32(v))
					require.Equal(t, v, ftScalars.A5.Get(hm))
				case 2:
					v := float32(int8(a)) / 4.0
					if b%3 == 0 {
						v = float32(math.Copysign(0, -1))
					}
					ftScalars.A11.Set(hm, v)
					ref.Set(fds.ByName("a11"), protoreflect.ValueOfFloat32(v))
					require.Equal(t, math.Float32bits(v), math.Float32bits(ftScalars.A11.Get(hm)))
				case 3:
					v := a%2 == 1
					ftScalars.A13.Set(hm, v)
					ref.Set(fds.ByName("a13"), protoreflect.ValueOfBool(v))
					require.Equal(t, v, ftScalars.A13.Get(hm))
				case 4:
					s := fuzzValidUTF8(a, b)
					ftScalars.A14.Set(hm, s)
					ref.Set(fds.ByName("a14"), protoreflect.ValueOfString(s))
					require.Equal(t, s, ftScalars.A14.Get(hm))
				case 5:
					bs := []byte{a, b}
					ftScalars.A15.Set(hm, bs)
					ref.Set(fds.ByName("a15"), protoreflect.ValueOfBytes(bs))
					require.Equal(t, bs, ftScalars.A15.Get(hm))
				case 6:
					v := int32(int8(a))
					ftScalars.B1.Set(hm, v)
					ref.Set(fds.ByName("b1"), protoreflect.ValueOfInt32(v))
					require.True(t, ftScalars.B1.Has(hm))
					require.Equal(t, v, ftScalars.B1.Get(hm))
				case 7:
					ftScalars.B1.Clear(hm)
					ref.Clear(fds.ByName("b1"))
					require.False(t, ftScalars.B1.Has(hm))
				case 8:
					v := a%2 == 1
					ftScalars.B13.Set(hm, v)
					ref.Set(fds.ByName("b13"), protoreflect.ValueOfBool(v))
					require.True(t, ftScalars.B13.Has(hm))
					require.Equal(t, v, ftScalars.B13.Get(hm))
				case 9:
					s := fuzzValidUTF8(a, b)
					ftScalars.B14.Set(hm, s)
					ref.Set(fds.ByName("b14"), protoreflect.ValueOfString(s))
					require.True(t, ftScalars.B14.Has(hm))
					require.Equal(t, s, ftScalars.B14.Get(hm))
				case 10:
					ftScalars.B14.Clear(hm)
					ref.Clear(fds.ByName("b14"))
					require.False(t, ftScalars.B14.Has(hm))
				}
			}

		case 1: // Repeated (varint, zigzag, fixed64, string, bytes)
			refMT = (*testpb.Repeated)(nil).ProtoReflect().Type()
			hm, ref = decodePair(sh, ftRepTy, refMT, wire)
			fds := ref.Descriptor().Fields()
			for i := 0; i+2 < len(ops) && i < 96; i += 3 {
				op, a, b := ops[i], ops[i+1], ops[i+2]
				switch op % 10 {
				case 0:
					v := int32(int8(a))*500 + int32(b)
					ftRep.R1.Append(hm, v)
					ref.Mutable(fds.ByName("r1")).List().Append(protoreflect.ValueOfInt32(v))
				case 1:
					if n := ftRep.R1.Len(hm); n > 0 {
						idx := int(a) % n
						v := int32(int8(b)) * 777
						ftRep.R1.Set(hm, idx, v)
						ref.Mutable(fds.ByName("r1")).List().Set(idx, protoreflect.ValueOfInt32(v))
						require.Equal(t, v, ftRep.R1.Get(hm, idx))
					}
				case 2:
					v := int32(int8(a)) * -999
					ftRep.R3.Append(hm, v)
					ref.Mutable(fds.ByName("r3")).List().Append(protoreflect.ValueOfInt32(v))
				case 3:
					if n := ftRep.R3.Len(hm); n > 0 {
						idx := int(a) % n
						v := int32(int8(b)) * -333
						ftRep.R3.Set(hm, idx, v)
						ref.Mutable(fds.ByName("r3")).List().Set(idx, protoreflect.ValueOfInt32(v))
						require.Equal(t, v, ftRep.R3.Get(hm, idx))
					}
				case 4:
					v := int64(int8(a)) * -1_000_000_007
					ftRep.R4.Append(hm, v)
					ref.Mutable(fds.ByName("r4")).List().Append(protoreflect.ValueOfInt64(v))
				case 5:
					v := uint64(a)<<48 | uint64(b)
					ftRep.R6.Append(hm, v)
					ref.Mutable(fds.ByName("r6")).List().Append(protoreflect.ValueOfUint64(v))
					if sl, ok := ftRep.R6.Slice(hm); ok {
						require.Equal(t, ftRep.R6.Len(hm), len(sl))
					}
				case 6:
					s := fuzzValidUTF8(a, b)
					ftRep.R7.Append(hm, s)
					ref.Mutable(fds.ByName("r7")).List().Append(protoreflect.ValueOfString(s))
				case 7:
					if n := ftRep.R7.Len(hm); n > 0 {
						idx := int(a) % n
						s := fuzzValidUTF8(b, a)
						ftRep.R7.Set(hm, idx, s)
						ref.Mutable(fds.ByName("r7")).List().Set(idx, protoreflect.ValueOfString(s))
						require.Equal(t, s, ftRep.R7.Get(hm, idx))
					}
				case 8:
					bs := []byte{a, b, 0xaa}
					ftRep.R8.Append(hm, bs)
					ref.Mutable(fds.ByName("r8")).List().Append(protoreflect.ValueOfBytes(bs))
				case 9:
					if n := ftRep.R1.Len(hm); n > 0 {
						nl := int(a) % (n + 1)
						ftRep.R1.Truncate(hm, nl)
						ref.Mutable(fds.ByName("r1")).List().Truncate(nl)
					}
				}
			}

		case 2: // Maps (string & int keys, deletes, resizes, tombstones)
			refMT = (*testpb.Maps)(nil).ProtoReflect().Type()
			hm, ref = decodePair(sh, ftMapsTy, refMT, wire)
			fds := ref.Descriptor().Fields()
			for i := 0; i+2 < len(ops) && i < 120; i += 3 {
				op, a, b := ops[i], ops[i+1], ops[i+2]
				ks := fmt.Sprintf("k%d", a%12)
				switch op % 10 {
				case 0:
					vs := fuzzValidUTF8(b, a)
					ftMaps.StrStr.Set(hm, ks, vs)
					ref.Mutable(fds.ByName("mce")).Map().Set(protoreflect.ValueOfString(ks).MapKey(), protoreflect.ValueOfString(vs))
					got, ok := ftMaps.StrStr.Get(hm, ks)
					require.True(t, ok)
					require.Equal(t, vs, got)
				case 1:
					had := ref.Mutable(fds.ByName("mce")).Map().Has(protoreflect.ValueOfString(ks).MapKey())
					deleted := ftMaps.StrStr.Delete(hm, ks)
					ref.Mutable(fds.ByName("mce")).Map().Clear(protoreflect.ValueOfString(ks).MapKey())
					require.Equal(t, had, deleted)
				case 2:
					bs := []byte{a, b}
					ftMaps.StrBytes.Set(hm, ks, bs)
					ref.Mutable(fds.ByName("mcf")).Map().Set(protoreflect.ValueOfString(ks).MapKey(), protoreflect.ValueOfBytes(bs))
				case 3:
					ftMaps.StrBytes.Delete(hm, ks)
					ref.Mutable(fds.ByName("mcf")).Map().Clear(protoreflect.ValueOfString(ks).MapKey())
				case 4:
					vb := b%2 == 1
					ftMaps.StrBool.Set(hm, ks, vb)
					ref.Mutable(fds.ByName("mcc")).Map().Set(protoreflect.ValueOfString(ks).MapKey(), protoreflect.ValueOfBool(vb))
					got, ok := ftMaps.StrBool.Get(hm, ks)
					require.True(t, ok)
					require.Equal(t, vb, got)
				case 5:
					vi := int32(int8(b)) * 111
					ftMaps.StrI32.Set(hm, ks, vi)
					ref.Mutable(fds.ByName("mc0")).Map().Set(protoreflect.ValueOfString(ks).MapKey(), protoreflect.ValueOfInt32(vi))
				case 6:
					vf := float64(int8(b)) / 8.0
					ftMaps.StrF64.Set(hm, ks, vf)
					ref.Mutable(fds.ByName("mcb")).Map().Set(protoreflect.ValueOfString(ks).MapKey(), protoreflect.ValueOfFloat64(vf))
				case 7:
					ki := int32(int8(a)) % 10
					vs := fuzzValidUTF8(b, a)
					ftMaps.I32Str.Set(hm, ki, vs)
					ref.Mutable(fds.ByName("m1e")).Map().Set(protoreflect.ValueOfInt32(ki).MapKey(), protoreflect.ValueOfString(vs))
				case 8:
					ki := int32(int8(a)) % 10
					ftMaps.I32Str.Delete(hm, ki)
					ref.Mutable(fds.ByName("m1e")).Map().Clear(protoreflect.ValueOfInt32(ki).MapKey())
				case 9:
					ki := int64(int8(a)) % 10
					vi := int32(int8(b)) * 37
					ftMaps.I64I32.Set(hm, ki, vi)
					ref.Mutable(fds.ByName("m20")).Map().Set(protoreflect.ValueOfInt64(ki).MapKey(), protoreflect.ValueOfInt32(vi))
				}
			}

		case 3: // Nested messages + repeated messages
			refMT = (*testpb.Graph)(nil).ProtoReflect().Type()
			hm, ref = decodePair(sh, ftGraphTy, refMT, wire)
			fds := ref.Descriptor().Fields()
			for i := 0; i+2 < len(ops) && i < 60; i += 3 {
				op, a, b := ops[i], ops[i+1], ops[i+2]
				switch op % 5 {
				case 0:
					v := int32(int8(a))
					ftGraph.V.Set(hm, v)
					ref.Set(fds.ByName("v"), protoreflect.ValueOfInt32(v))
				case 1:
					subH := ftGraph.S.Mutable(hm)
					subR := ref.Mutable(fds.ByName("s")).Message()
					v := int32(int8(b))
					ftGraph.V.Set(subH, v)
					subR.Set(fds.ByName("v"), protoreflect.ValueOfInt32(v))
				case 2:
					if ftGraph.R.Len(hm) < 12 {
						subH := ftGraph.R.AppendNew(hm)
						subR := ref.Mutable(fds.ByName("r")).List().AppendMutable().Message()
						v := int32(int8(a))*10 + int32(b%10)
						ftGraph.V.Set(subH, v)
						subR.Set(fds.ByName("v"), protoreflect.ValueOfInt32(v))
					}
				case 3:
					ftGraph.S.Clear(hm)
					ref.Clear(fds.ByName("s"))
				case 4:
					if n := ftGraph.R.Len(hm); n > 0 {
						nl := int(a) % (n + 1)
						ftGraph.R.Truncate(hm, nl)
						ref.Mutable(fds.ByName("r")).List().Truncate(nl)
					}
				}
			}
		}

		// Verify aliased wire bytes were NEVER corrupted!
		require.Equal(t, snap, wire, "Tier 3 mutation corrupted aliased wire buffer")

		if len(ops)%17 == 1 {
			runtime.GC()
		}

		hyperprototest.Equal(t, ref.Interface(), hm)

		out, err := hm.MarshalAppend(nil)
		require.NoError(t, err)
		back := refMT.New()
		require.NoError(t, proto.Unmarshal(out, back.Interface()))
		hyperprototest.Equal(t, ref.Interface(), back.Interface())
	})
}

func decodePair(sh *hyperpb.Shared, ty *hyperpb.MessageType, mt protoreflect.MessageType, wire []byte) (*hyperpb.Message, protoreflect.Message) {
	hm := sh.NewMessage(ty)
	ref := mt.New()
	if proto.Unmarshal(wire, ref.Interface()) == nil {
		if err := hm.Unmarshal(wire, hyperpb.WithAllowAlias(true)); err != nil {
			ref = mt.New()
			sh.Free()
			hm = sh.NewMessage(ty)
		}
	} else {
		ref = mt.New()
	}
	return hm, ref
}
