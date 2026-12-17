package hyperpb_test

import (
	"fmt"
	"math"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"buf.build/go/hyperpb"
	weatherv1 "buf.build/gen/go/bufbuild/hyperpb-examples/protocolbuffers/go/example/weather/v1"
	testpb "buf.build/go/hyperpb/internal/gen/test"
)

type weatherReportAccess struct {
	Region          hyperpb.StringField      `hyperpb:"region"`
	WeatherStations hyperpb.MessageListField `hyperpb:"weather_stations"`
	Ignored         string                   `hyperpb:"-"`
}

type stationReportAccess struct {
	Station     hyperpb.StringField                        `hyperpb:"1"`
	Frequency   hyperpb.ScalarField[float32]               // snake_case default: "frequency"
	Temperature hyperpb.ScalarField[float32]               `hyperpb:"temperature"`
	Pressure    hyperpb.ScalarField[float32]               `hyperpb:"pressure"`
	WindSpeed   hyperpb.ScalarField[float32]               // snake_case default: "wind_speed"
	Conditions  hyperpb.ScalarField[weatherv1.Condition]   `hyperpb:"conditions"`
}

func TestTypedAccessorsEndToEnd(t *testing.T) {
	t.Parallel()

	// 1. Struct-tag binding (name, field number, default snake_case, typed enum) + Build from scratch!
	repTy := hyperpb.CompileMessageDescriptor((*weatherv1.WeatherReport)(nil).ProtoReflect().Descriptor())
	repF := hyperpb.MustBind[weatherReportAccess](repTy)
	stF := hyperpb.MustBind[stationReportAccess](repF.WeatherStations.Type())

	sh := new(hyperpb.Shared)
	defer sh.Free()
	m := sh.NewMessage(repTy)
	repF.Region.Set(m, "EU-Central")

	st1 := repF.WeatherStations.AppendNew(m)
	stF.Station.Set(st1, "EDDK")
	stF.Frequency.Set(st1, 118.6)
	stF.Temperature.Set(st1, 19.5)
	stF.Pressure.Set(st1, 1013.25)
	stF.WindSpeed.Set(st1, 12.0)
	stF.Conditions.Set(st1, weatherv1.Condition_CONDITION_SUNNY)

	st2 := repF.WeatherStations.AppendNew(m)
	stF.Station.Set(st2, "EDDF")
	stF.Temperature.Set(st2, 21.0)
	stF.Conditions.Set(st2, weatherv1.Condition_CONDITION_RAINY)

	assert.Equal(t, "EU-Central", repF.Region.Get(m))
	assert.Equal(t, 2, repF.WeatherStations.Len(m))
	assert.Equal(t, "EDDK", stF.Station.Get(repF.WeatherStations.Get(m, 0)))
	assert.Equal(t, weatherv1.Condition_CONDITION_RAINY, stF.Conditions.Get(repF.WeatherStations.Get(m, 1)))

	wire, err := m.Marshal()
	require.NoError(t, err)
	got := &weatherv1.WeatherReport{}
	require.NoError(t, proto.Unmarshal(wire, got))
	assert.Equal(t, "EU-Central", got.Region)
	require.Len(t, got.WeatherStations, 2)
	assert.Equal(t, "EDDK", got.WeatherStations[0].Station)
	assert.Equal(t, float32(19.5), got.WeatherStations[0].Temperature)
	assert.Equal(t, weatherv1.Condition_CONDITION_SUNNY, got.WeatherStations[0].Conditions)
	assert.Equal(t, "EDDF", got.WeatherStations[1].Station)
	assert.Equal(t, weatherv1.Condition_CONDITION_RAINY, got.WeatherStations[1].Conditions)
}

func TestTypedAccessorsScalarsOneofRepeatedMaps(t *testing.T) {
	t.Parallel()

	// 1. Scalars: implicit presence, explicit optional presence, -0.0 float, Clear.
	scTy := hyperpb.CompileMessageDescriptor((*testpb.Scalars)(nil).ProtoReflect().Descriptor())
	type scalarsAccess struct {
		A1  hyperpb.ScalarField[int32]   `hyperpb:"a1"`
		A5  hyperpb.ScalarField[int32]   `hyperpb:"a5"`  // sint32
		A11 hyperpb.ScalarField[float32] `hyperpb:"a11"` // float
		A13 hyperpb.BoolField            `hyperpb:"a13"`
		A14 hyperpb.StringField          `hyperpb:"a14"`
		A15 hyperpb.BytesField           `hyperpb:"a15"`
		B1  hyperpb.ScalarField[int32]   `hyperpb:"b1"`  // optional int32
		B13 hyperpb.BoolField            `hyperpb:"b13"` // optional bool
		B14 hyperpb.StringField          `hyperpb:"b14"` // optional string
	}
	scF := hyperpb.MustBind[scalarsAccess](scTy)

	m := hyperpb.NewMessage(scTy)
	assert.False(t, scF.B1.Has(m))
	assert.False(t, scF.B13.Has(m))

	scF.A1.Set(m, -42)
	scF.A5.Set(m, -1000)
	scF.A11.Set(m, float32(math.Copysign(0, -1))) // -0.0
	scF.A13.Set(m, true)
	scF.A14.Set(m, "hello")
	scF.A15.Set(m, []byte{1, 2, 3})
	scF.B1.Set(m, 0)      // explicit zero!
	scF.B13.Set(m, false) // explicit false!
	scF.B14.Set(m, "")    // explicit empty string!

	assert.True(t, scF.A11.Has(m), "-0.0 must report Has == true")
	assert.True(t, scF.B1.Has(m))
	assert.Equal(t, int32(0), scF.B1.Get(m))
	assert.True(t, scF.B13.Has(m))
	assert.False(t, scF.B13.Get(m))
	assert.True(t, scF.B14.Has(m))
	assert.Equal(t, "", scF.B14.Get(m))

	raw, err := m.Marshal()
	require.NoError(t, err)
	gotSc := &testpb.Scalars{}
	require.NoError(t, proto.Unmarshal(raw, gotSc))
	assert.Equal(t, int32(-42), gotSc.A1)
	assert.Equal(t, int32(-1000), gotSc.A5)
	assert.True(t, math.Signbit(float64(gotSc.A11)))
	assert.True(t, gotSc.A13)
	assert.Equal(t, "hello", gotSc.A14)
	assert.Equal(t, []byte{1, 2, 3}, gotSc.A15)
	require.NotNil(t, gotSc.B1)
	assert.Equal(t, int32(0), *gotSc.B1)
	require.NotNil(t, gotSc.B13)
	assert.False(t, *gotSc.B13)
	require.NotNil(t, gotSc.B14)
	assert.Equal(t, "", *gotSc.B14)

	scF.B1.Clear(m)
	assert.False(t, scF.B1.Has(m))

	// 2. Multi-variant Oneof switching.
	ooTy := hyperpb.CompileMessageDescriptor((*testpb.Oneof)(nil).ProtoReflect().Descriptor())
	type oneofAccess struct {
		S1  hyperpb.ScalarField[int32] `hyperpb:"s1"`
		M1  hyperpb.ScalarField[int32] `hyperpb:"m1"`
		M7  hyperpb.BoolField          `hyperpb:"m7"`
		M8  hyperpb.StringField        `hyperpb:"m8"`
		M10 hyperpb.MessageField       `hyperpb:"m10"`
	}
	ooF := hyperpb.MustBind[oneofAccess](ooTy)
	om := hyperpb.NewMessage(ooTy)
	ooF.S1.Set(om, 7)
	ooF.M1.Set(om, 100)
	assert.True(t, ooF.M1.Has(om))
	assert.False(t, ooF.M8.Has(om))

	ooF.M8.Set(om, "switched")
	assert.False(t, ooF.M1.Has(om))
	assert.True(t, ooF.M8.Has(om))
	assert.Equal(t, "switched", ooF.M8.Get(om))

	sub := ooF.M10.Mutable(om)
	ooF.M7.Set(sub, true)
	assert.False(t, ooF.M8.Has(om))
	assert.True(t, ooF.M10.Has(om))
	assert.True(t, ooF.M7.Get(ooF.M10.Get(om)))

	// 3. Repeated fields: COW on zero-copy packed varint, zigzag, fixed64, string, bytes.
	repOrig := &testpb.Repeated{
		R1: []int32{1, 2, 3},
		R3: []int32{-1, 5, -9},
		R6: []uint64{10, 20, 30},
		R7: []string{"a", "b"},
		R8: [][]byte{[]byte("x")},
	}
	repWire, err := proto.Marshal(repOrig)
	require.NoError(t, err)
	repSnap := append([]byte(nil), repWire...)

	repTy := hyperpb.CompileMessageDescriptor(repOrig.ProtoReflect().Descriptor())
	type repAccess struct {
		R1 hyperpb.ScalarListField[int32]  `hyperpb:"r1"`
		R3 hyperpb.ScalarListField[int32]  `hyperpb:"r3"`
		R6 hyperpb.ScalarListField[uint64] `hyperpb:"r6"`
		R7 hyperpb.StringListField         `hyperpb:"r7"`
		R8 hyperpb.BytesListField          `hyperpb:"r8"`
	}
	rF := hyperpb.MustBind[repAccess](repTy)
	rm := hyperpb.NewMessage(repTy)
	require.NoError(t, rm.Unmarshal(repWire, hyperpb.WithAllowAlias(true)))

	// Zero-copy fixed64 Slice view!
	sl, ok := rF.R6.Slice(rm)
	require.True(t, ok)
	assert.Equal(t, []uint64{10, 20, 30}, sl)

	rF.R1.Set(rm, 1, -555)
	rF.R1.Append(rm, 99999)
	rF.R3.Set(rm, 0, -12345)
	rF.R3.Append(rm, 777)
	rF.R6.Set(rm, 2, 333)
	rF.R6.Append(rm, 444)
	rF.R7.Set(rm, 0, "alpha")
	rF.R7.Append(rm, "gamma")
	rF.R8.Append(rm, []byte("y"))

	assert.Equal(t, repSnap, repWire, "input wire must stay immutable after typed COW writes")
	repOut, err := rm.Marshal()
	require.NoError(t, err)
	gotRep := &testpb.Repeated{}
	require.NoError(t, proto.Unmarshal(repOut, gotRep))
	assert.Equal(t, []int32{1, -555, 3, 99999}, gotRep.R1)
	assert.Equal(t, []int32{-12345, 5, -9, 777}, gotRep.R3)
	assert.Equal(t, []uint64{10, 20, 333, 444}, gotRep.R6)
	assert.Equal(t, []string{"alpha", "b", "gamma"}, gotRep.R7)
	assert.Equal(t, [][]byte{[]byte("x"), []byte("y")}, gotRep.R8)

	// 4. Maps: StringString, StringScalar, StringBool, StringBytes, IntString, IntScalar, StringMessage.
	mapsTy := hyperpb.CompileMessageDescriptor((*testpb.Maps)(nil).ProtoReflect().Descriptor())
	type mapsAccess struct {
		StrStr   hyperpb.StringStringMapField            `hyperpb:"mce"`
		StrBytes hyperpb.StringBytesMapField             `hyperpb:"mcf"`
		StrBool  hyperpb.StringBoolMapField              `hyperpb:"mcc"`
		StrI32   hyperpb.StringScalarMapField[int32]     `hyperpb:"mc0"`
		StrF64   hyperpb.StringScalarMapField[float64]   `hyperpb:"mcb"`
		I32Str   hyperpb.IntStringMapField[int32]        `hyperpb:"m1e"`
		I64I32   hyperpb.IntScalarMapField[int64, int32] `hyperpb:"m20"`
	}
	mF := hyperpb.MustBind[mapsAccess](mapsTy)
	mm := hyperpb.NewMessage(mapsTy)
	for i := range 20 {
		mF.StrStr.Set(mm, fmt.Sprintf("k%02d", i), fmt.Sprintf("v%02d", i))
	}
	mF.StrStr.Set(mm, "k00", "updated")
	assert.True(t, mF.StrStr.Delete(mm, "k01"))
	assert.False(t, mF.StrStr.Delete(mm, "missing"))
	v, ok := mF.StrStr.Get(mm, "k00")
	assert.True(t, ok)
	assert.Equal(t, "updated", v)
	assert.Equal(t, 19, mF.StrStr.Len(mm))

	mF.StrBytes.Set(mm, "bin", []byte{9, 8, 7})
	mF.StrBool.Set(mm, "flag", true)
	mF.StrI32.Set(mm, "cnt", -77)
	mF.StrF64.Set(mm, "pi", 3.14159)
	mF.I32Str.Set(mm, -5, "minusfive")
	mF.I64I32.Set(mm, 1<<40, 42)

	runtime.GC()
	runtime.GC()

	mOut, err := mm.Marshal()
	require.NoError(t, err)
	gotMaps := &testpb.Maps{}
	require.NoError(t, proto.Unmarshal(mOut, gotMaps))
	assert.Equal(t, "updated", gotMaps.Mce["k00"])
	_, has01 := gotMaps.Mce["k01"]
	assert.False(t, has01)
	assert.Len(t, gotMaps.Mce, 19)
	assert.Equal(t, []byte{9, 8, 7}, gotMaps.Mcf["bin"])
	assert.True(t, gotMaps.Mcc["flag"])
	assert.Equal(t, int32(-77), gotMaps.Mc0["cnt"])
	assert.Equal(t, 3.14159, gotMaps.Mcb["pi"])
	assert.Equal(t, "minusfive", gotMaps.M1E[-5])
	assert.Equal(t, int32(42), gotMaps.M20[1<<40])

	// MessageMaps: StringMessageMapField.
	mmTy := hyperpb.CompileMessageDescriptor((*testpb.MessageMaps)(nil).ProtoReflect().Descriptor())
	mcF, err := hyperpb.BindStringMessageMap(mmTy, "mc")
	require.NoError(t, err)
	scSubF, err := hyperpb.BindMessage(mmTy, "scalars")
	require.NoError(t, err)
	a1SubF, err := hyperpb.BindScalar[int32](scSubF.Type(), "a1")
	require.NoError(t, err)

	msgMap := hyperpb.NewMessage(mmTy)
	entry := mcF.Mutable(msgMap, "node1")
	a1SubF.Set(scSubF.Mutable(entry), 1234)
	gotEntry, found := mcF.Get(msgMap, "node1")
	require.True(t, found)
	assert.Equal(t, int32(1234), a1SubF.Get(scSubF.Get(gotEntry)))
}

func TestTypedAccessorsZeroAllocs(t *testing.T) {
	// Not parallel: testing.AllocsPerRun measures global mallocs.
	mapsOrig := &testpb.Maps{
		Mce: map[string]string{"env": "prod", "region": "eu-west", "tier": "gold"},
	}
	wire, err := proto.Marshal(mapsOrig)
	require.NoError(t, err)

	mapsTy := hyperpb.CompileMessageDescriptor(mapsOrig.ProtoReflect().Descriptor())
	mceF, err := hyperpb.BindStringStringMap(mapsTy, "mce")
	require.NoError(t, err)

	sh := new(hyperpb.Shared)
	defer sh.Free()
	optAlias := hyperpb.WithAllowAlias(true)
	buf := make([]byte, 0, len(wire)+128)

	// Warm up arena & marshal pool once.
	m := sh.NewMessage(mapsTy)
	require.NoError(t, m.Unmarshal(wire, optAlias))
	mceF.Set(m, "env", "staging")
	mceF.Set(m, "enriched_by", "edge-gw")
	_, _ = mceF.Get(m, "enriched_by")
	mceF.Delete(m, "tier")
	buf, err = m.MarshalAppend(buf[:0])
	require.NoError(t, err)
	sh.Free()

	// 1. Unmarshal + Typed Map Get/Set/Delete allocates 0 heap objects even under -race.
	mutAllocs := testing.AllocsPerRun(500, func() {
		m := sh.NewMessage(mapsTy)
		if err := m.Unmarshal(wire, optAlias); err != nil {
			t.Fatal(err)
		}
		mceF.Set(m, "env", "staging")
		mceF.Set(m, "enriched_by", "edge-gw")
		v, ok := mceF.Get(m, "enriched_by")
		if !ok || v != "edge-gw" {
			t.Fatal("unexpected map value")
		}
		mceF.Delete(m, "tier")
		sh.Free()
	})
	assert.Equal(t, 0.0, mutAllocs, "Unmarshal + Typed Map Get/Set/Delete must allocate 0 heap objects")

	// 2. Full pipeline including MarshalAppend (Go's race detector intentionally drops sync.Pool entries).
	if !raceEnabled {
		allocs := testing.AllocsPerRun(500, func() {
			m := sh.NewMessage(mapsTy)
			if err := m.Unmarshal(wire, optAlias); err != nil {
				t.Fatal(err)
			}
			mceF.Set(m, "env", "staging")
			mceF.Set(m, "enriched_by", "edge-gw")
			v, ok := mceF.Get(m, "enriched_by")
			if !ok || v != "edge-gw" {
				t.Fatal("unexpected map value")
			}
			mceF.Delete(m, "tier")
			var err error
			buf, err = m.MarshalAppend(buf[:0])
			if err != nil {
				t.Fatal(err)
			}
			sh.Free()
		})
		assert.Equal(t, 0.0, allocs, "full Unmarshal -> Typed Map Get/Set/Delete -> MarshalAppend must allocate 0 heap objects")
	}
}

func TestTypedAccessorsValidationAndSafety(t *testing.T) {
	t.Parallel()

	scTy := hyperpb.CompileMessageDescriptor((*testpb.Scalars)(nil).ProtoReflect().Descriptor())
	repTy := hyperpb.CompileMessageDescriptor((*testpb.Repeated)(nil).ProtoReflect().Descriptor())

	// Wrong type binding must return error.
	_, err := hyperpb.BindScalar[int64](scTy, "a1") // a1 is int32
	require.Error(t, err)
	_, err = hyperpb.BindString(scTy, "a1")
	require.Error(t, err)
	_, err = hyperpb.BindScalar[int32](scTy, "does_not_exist")
	require.Error(t, err)

	// Passing wrong *Message type must panic.
	a1F, err := hyperpb.BindScalar[int32](scTy, "a1")
	require.NoError(t, err)
	wrongMsg := hyperpb.NewMessage(repTy)
	assert.Panics(t, func() { _ = a1F.Get(wrongMsg) })
	assert.Panics(t, func() { a1F.Set(wrongMsg, 5) })

	// Mutating invalid Type().Zero() must panic, while reading returns default.
	zeroMsg := scTy.Zero().(*hyperpb.Message)
	assert.Equal(t, int32(0), a1F.Get(zeroMsg))
	assert.False(t, a1F.Has(zeroMsg))
	assert.Panics(t, func() { a1F.Set(zeroMsg, 1) })
}
