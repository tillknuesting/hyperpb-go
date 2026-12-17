package hyperpb_test

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/testing/prototest"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/structpb"

	"buf.build/go/hyperpb"
	weatherv1 "buf.build/gen/go/bufbuild/hyperpb-examples/protocolbuffers/go/example/weather/v1"
	testpb "buf.build/go/hyperpb/internal/gen/test"
	"buf.build/go/hyperpb/internal/testdata"
)

func TestMarshalCorpus(t *testing.T) {
	t.Parallel()
	testdata.RunAll(t, func(t *testing.T, test *testdata.TestCase) {
		t.Helper()
		for i, specimen := range test.Specimens {
			t.Run(fmt.Sprintf("specimen_%d", i), func(t *testing.T) {
				want := test.Type.Gencode.New().Interface()
				if err := proto.Unmarshal(specimen, want); err != nil {
					// Intentionally malformed wire specimen in testdata corpus.
					return
				}

				m := hyperpb.NewMessage(test.Type.Fast)
				require.NoError(t, proto.Unmarshal(specimen, m))

				// 1. Standard proto.Marshal (invokes our single-pass marshalShim).
				wire1, err := proto.Marshal(m)
				require.NoError(t, err)

				// 2. Direct m.Marshal().
				wire2, err := m.Marshal()
				require.NoError(t, err)

				// 3. Deterministic marshal.
				det1, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
				require.NoError(t, err)
				det2, err := m.MarshalDeterministic()
				require.NoError(t, err)
				assert.Equal(t, det1, det2)

				// 4. MarshalAppend with prefix.
				prefix := []byte("PREFIX:")
				appended, err := m.MarshalAppend(append([]byte(nil), prefix...))
				require.NoError(t, err)
				require.True(t, bytes.HasPrefix(appended, prefix))

				for name, w := range map[string][]byte{
					"proto.Marshal": wire1,
					"m.Marshal":     wire2,
					"deterministic": det1,
					"MarshalAppend": appended[len(prefix):],
				} {
					got := test.Type.Gencode.New().Interface()
					require.NoError(t, proto.Unmarshal(w, got), name)
					assert.True(t, proto.Equal(got, want), "%s round-trip mismatch", name)
				}
			})
		}
	})
}

func TestPrototestConformance(t *testing.T) {
	t.Parallel()
	// Run Google's official prototest.Message conformance suite on hyperpb!
	for _, msg := range []proto.Message{
		(*weatherv1.WeatherReport)(nil),
		(*structpb.Struct)(nil),
		(*testpb.Scalars)(nil),
		(*testpb.Repeated)(nil),
		(*testpb.Maps)(nil),
		(*testpb.MessageMaps)(nil),
		(*testpb.Oneof)(nil),
		(*testpb.Graph)(nil),
		(*testpb.Groups)(nil),
		(*testpb.Proto2Strings)(nil),
		(*testpb.Extensions)(nil),
		(*descriptorpb.FileDescriptorProto)(nil),
	} {
		md := msg.ProtoReflect().Descriptor()
		t.Run(string(md.FullName()), func(t *testing.T) {
			ty := hyperpb.CompileMessageDescriptor(md, hyperpb.WithExtensionsFromTypes(protoregistry.GlobalTypes))
			prototest.Message{}.Test(t, ty)
		})
	}
}

func TestProtoCloneMergeAndUTF8Validation(t *testing.T) {
	t.Parallel()

	// 1. Standard proto.Clone and proto.Merge work natively on *hyperpb.Message!
	wTy := hyperpb.CompileMessageDescriptor((*weatherv1.WeatherReport)(nil).ProtoReflect().Descriptor())
	orig := &weatherv1.WeatherReport{
		Region: "DE-West",
		WeatherStations: []*weatherv1.StationReport{
			{Station: "EDDK", Temperature: 18.5, Pressure: 1013.25},
		},
	}
	wire, err := proto.Marshal(orig)
	require.NoError(t, err)

	m1 := hyperpb.NewMessage(wTy)
	require.NoError(t, proto.Unmarshal(wire, m1))

	cloned := proto.Clone(m1).(*hyperpb.Message)
	assert.True(t, proto.Equal(m1, cloned))

	// Mutating clone must not mutate original.
	cloned.Set(wTy.Descriptor().Fields().ByName("region"), protoreflect.ValueOfString("US-East"))
	assert.Equal(t, "DE-West", m1.Get(wTy.Descriptor().Fields().ByName("region")).String())
	assert.Equal(t, "US-East", cloned.Get(wTy.Descriptor().Fields().ByName("region")).String())

	// proto.Merge from a gencode message into a hyperpb.Message.
	extra := &weatherv1.WeatherReport{
		WeatherStations: []*weatherv1.StationReport{
			{Station: "KJFK", Temperature: 22.0},
		},
	}
	proto.Merge(cloned, extra)
	assert.Equal(t, 2, cloned.Get(wTy.Descriptor().Fields().ByName("weather_stations")).List().Len())

	// 2. Proto3 UTF-8 enforcement on Marshal vs editions utf8_validation = NONE.
	scTy := hyperpb.CompileMessageDescriptor((*testpb.Scalars)(nil).ProtoReflect().Descriptor())
	scMsg := hyperpb.NewMessage(scTy)
	scMsg.Set(scTy.Descriptor().Fields().ByName("a14"), protoreflect.ValueOfString("\xff\xfe\xfd"))
	_, err = scMsg.Marshal()
	require.Error(t, err, "proto3 string with invalid UTF-8 must fail Marshal")
	_, err = proto.Marshal(scMsg)
	require.Error(t, err, "proto3 string with invalid UTF-8 must fail proto.Marshal")

	p2Ty := hyperpb.CompileMessageDescriptor((*testpb.Proto2Strings)(nil).ProtoReflect().Descriptor())
	p2Msg := hyperpb.NewMessage(p2Ty)
	p2Msg.Set(p2Ty.Descriptor().Fields().ByName("s1"), protoreflect.ValueOfString("\xff\xfe\xfd"))
	rawP2, err := p2Msg.Marshal()
	require.NoError(t, err, "editions utf8_validation=NONE string must succeed Marshal")
	gotP2 := &testpb.Proto2Strings{}
	require.NoError(t, proto.Unmarshal(rawP2, gotP2))
	assert.Equal(t, "\xff\xfe\xfd", gotP2.GetS1())
}

func TestModifyAfterZeroCopyUnmarshalAndGCSafety(t *testing.T) {
	t.Parallel()

	orig := &testpb.Maps{
		Mce: map[string]string{
			"k1": "v1",
			"k2": "v2",
			"k3": "v3",
		},
		M1E: map[int32]string{
			-5: "neg",
			42: "pos",
		},
	}
	wire, err := proto.Marshal(orig)
	require.NoError(t, err)
	wireSnap := append([]byte(nil), wire...)

	ty := hyperpb.CompileMessageDescriptor(orig.ProtoReflect().Descriptor())
	shared := new(hyperpb.Shared)
	m := shared.NewMessage(ty)
	require.NoError(t, m.Unmarshal(wire, hyperpb.WithAllowAlias(true)))

	fds := mdFields(ty.Descriptor())
	strStr := m.Mutable(fds.ByName("mce")).Map()
	// Update existing key, delete another, insert 30 brand-new heap-allocated keys
	// (forcing SwissTable growth & tombstone cleanup).
	strStr.Set(protoreflect.ValueOfString("k1").MapKey(), protoreflect.ValueOfString("updated_v1"))
	strStr.Clear(protoreflect.ValueOfString("k2").MapKey())
	for i := range 30 {
		k := fmt.Sprintf("dynamic_key_%03d", i)
		v := fmt.Sprintf("dynamic_val_%03d_payload", i)
		strStr.Set(protoreflect.ValueOfString(k).MapKey(), protoreflect.ValueOfString(v))
	}
	// Delete half of the inserted keys to exercise tombstones + re-insert.
	for i := 0; i < 30; i += 2 {
		strStr.Clear(protoreflect.ValueOfString(fmt.Sprintf("dynamic_key_%03d", i)).MapKey())
	}

	// Mutate int32 map too.
	i32Str := m.Mutable(fds.ByName("m1e")).Map()
	i32Str.Clear(protoreflect.ValueOfInt32(-5).MapKey())
	i32Str.Set(protoreflect.ValueOfInt32(99).MapKey(), protoreflect.ValueOfString("ninety-nine"))

	// Force multiple GC cycles to verify zero use-after-free / GC safety!
	runtime.GC()
	runtime.GC()
	runtime.GC()

	// Ensure original zero-copy wire buffer was NEVER mutated!
	assert.Equal(t, wireSnap, wire)

	// Marshal mutated hyperpb message and decode into standard gencode struct.
	out, err := proto.Marshal(m)
	require.NoError(t, err)

	got := &testpb.Maps{}
	require.NoError(t, proto.Unmarshal(out, got))

	assert.Equal(t, "updated_v1", got.Mce["k1"])
	_, hasK2 := got.Mce["k2"]
	assert.False(t, hasK2)
	assert.Equal(t, "v3", got.Mce["k3"])
	assert.Equal(t, 17, len(got.Mce)) // k1, k3 + 15 odd dynamic keys
	for i := 1; i < 30; i += 2 {
		assert.Equal(t, fmt.Sprintf("dynamic_val_%03d_payload", i), got.Mce[fmt.Sprintf("dynamic_key_%03d", i)])
	}
	assert.Equal(t, map[int32]string{42: "pos", 99: "ninety-nine"}, got.M1E)

	// Verify Reset() clears all fields cleanly.
	m.Reset()
	assert.Equal(t, 0, m.Get(fds.ByName("mce")).Map().Len())
	emptyOut, err := m.Marshal()
	require.NoError(t, err)
	assert.Empty(t, emptyOut)

	shared.Free()
}

func TestCopyOnWriteListsAndCrossArenaAdoption(t *testing.T) {
	t.Parallel()

	// 1. Copy-on-write on zero-copy packed repeated scalars & inline repeated messages.
	repOrig := &testpb.Repeated{
		R1: []int32{1, 2, 3, 4},
		R3: []int32{-1, -2, 10},
		R6: []uint64{100, 200, 300},
		R7: []string{"alpha", "beta"},
		R8: [][]byte{[]byte("b1"), []byte("b2")},
	}
	wire, err := proto.Marshal(repOrig)
	require.NoError(t, err)
	wireSnap := append([]byte(nil), wire...)

	repTy := hyperpb.CompileMessageDescriptor(repOrig.ProtoReflect().Descriptor())
	m := hyperpb.NewMessage(repTy)
	require.NoError(t, m.Unmarshal(wire, hyperpb.WithAllowAlias(true)))

	fds := repTy.Descriptor().Fields()
	i32List := m.Mutable(fds.ByName("r1")).List()
	i32List.Set(1, protoreflect.ValueOfInt32(-999))
	i32List.Append(protoreflect.ValueOfInt32(50000))

	s32List := m.Mutable(fds.ByName("r3")).List()
	s32List.Set(0, protoreflect.ValueOfInt32(-123456))
	s32List.Append(protoreflect.ValueOfInt32(789))

	f64List := m.Mutable(fds.ByName("r6")).List()
	f64List.Set(2, protoreflect.ValueOfUint64(999))
	f64List.Truncate(3)

	strList := m.Mutable(fds.ByName("r7")).List()
	strList.Set(0, protoreflect.ValueOfString("gamma"))
	strList.Append(protoreflect.ValueOfString("delta"))

	bytesList := m.Mutable(fds.ByName("r8")).List()
	bytesList.Set(1, protoreflect.ValueOfBytes([]byte("b2-mut")))
	bytesList.Append(protoreflect.ValueOfBytes([]byte("b3")))

	// Unknown fields round-trip.
	var unk []byte
	unk = protowire.AppendTag(unk, 9999, protowire.VarintType)
	unk = protowire.AppendVarint(unk, 12345)
	m.SetUnknown(unk)

	runtime.GC()
	assert.Equal(t, wireSnap, wire, "input wire bytes must remain untouched after COW mutations")

	out, err := proto.Marshal(m)
	require.NoError(t, err)
	got := &testpb.Repeated{}
	require.NoError(t, proto.Unmarshal(out, got))
	assert.Equal(t, []int32{1, -999, 3, 4, 50000}, got.R1)
	assert.Equal(t, []int32{-123456, -2, 10, 789}, got.R3)
	assert.Equal(t, []uint64{100, 200, 999}, got.R6)
	assert.Equal(t, []string{"gamma", "beta", "delta"}, got.R7)
	assert.Equal(t, [][]byte{[]byte("b1"), []byte("b2-mut"), []byte("b3")}, got.R8)
	assert.Equal(t, protoreflect.RawFields(unk), got.ProtoReflect().GetUnknown())

	// 2. Cross-arena submessage adoption (setting a standard Go *weatherv1.WeatherStation
	// and a message from a SEPARATE hyperpb.Shared that gets Freed immediately!).
	wTy := hyperpb.CompileMessageDescriptor((*weatherv1.WeatherReport)(nil).ProtoReflect().Descriptor())
	stTy := hyperpb.CompileMessageDescriptor((*weatherv1.StationReport)(nil).ProtoReflect().Descriptor())
	report := hyperpb.NewMessage(wTy)
	wFds := wTy.Descriptor().Fields()
	report.Set(wFds.ByName("region"), protoreflect.ValueOfString("EU-West"))

	stations := report.Mutable(wFds.ByName("weather_stations")).List()
	// Append a regular gencode proto.Message!
	stations.Append(protoreflect.ValueOfMessage((&weatherv1.StationReport{
		Station:     "EDDK",
		Temperature: 21.5,
	}).ProtoReflect()))

	// Append a hyperpb.Message from ANOTHER Shared arena, then FREE that other arena!
	otherShared := new(hyperpb.Shared)
	otherStation := otherShared.NewMessage(stTy)
	stFds := stTy.Descriptor().Fields()
	otherStation.Set(stFds.ByName("station"), protoreflect.ValueOfString("KSEA"))
	otherStation.Set(stFds.ByName("temperature"), protoreflect.ValueOfFloat32(14.25))
	stations.Append(protoreflect.ValueOfMessage(otherStation))
	otherShared.Free() // Must NOT corrupt report because adoptMessage deep-copied it!

	runtime.GC()
	runtime.GC()

	wBytes, err := report.Marshal()
	require.NoError(t, err)
	wGot := &weatherv1.WeatherReport{}
	require.NoError(t, proto.Unmarshal(wBytes, wGot))
	assert.Equal(t, "EU-West", wGot.Region)
	require.Len(t, wGot.WeatherStations, 2)
	assert.Equal(t, "EDDK", wGot.WeatherStations[0].Station)
	assert.Equal(t, float32(21.5), wGot.WeatherStations[0].Temperature)
	assert.Equal(t, "KSEA", wGot.WeatherStations[1].Station)
	assert.Equal(t, float32(14.25), wGot.WeatherStations[1].Temperature)
}

func TestZeroSharedFreeNoPanic(t *testing.T) {
	t.Parallel()
	var s hyperpb.Shared
	s.Free()
	s.Free()
}

func mdFields(md protoreflect.MessageDescriptor) protoreflect.FieldDescriptors {
	return md.Fields()
}
