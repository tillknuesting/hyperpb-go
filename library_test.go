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
	"testing"

	weatherv1 "buf.build/gen/go/bufbuild/hyperpb-examples/protocolbuffers/go/example/weather/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"buf.build/go/hyperpb"
)

func TestCompileFileDescriptorSharedLibrary(t *testing.T) {
	t.Parallel()

	fd := (&weatherv1.WeatherReport{}).ProtoReflect().Descriptor().ParentFile()
	lib := hyperpb.CompileFileDescriptor(fd)
	require.NotNil(t, lib)

	reportTy := lib.Type((&weatherv1.WeatherReport{}).ProtoReflect().Descriptor())
	stationTy := lib.Type((&weatherv1.StationReport{}).ProtoReflect().Descriptor())
	require.NotNil(t, reportTy)
	require.NotNil(t, stationTy)

	type reportAccess struct {
		Region   hyperpb.StringField      `hyperpb:"region"`
		Stations hyperpb.MessageListField `hyperpb:"weather_stations"`
	}
	type stationAccess struct {
		Station     hyperpb.StringField          `hyperpb:"station"`
		Temperature hyperpb.ScalarField[float32] `hyperpb:"temperature"`
	}

	reportH := hyperpb.MustBind[reportAccess](reportTy)
	stationH := hyperpb.MustBind[stationAccess](stationTy)

	// Both parent and standalone child message can share ONE *hyperpb.Shared arena!
	var shared hyperpb.Shared
	defer shared.Free()

	rep := shared.NewMessage(reportTy)
	reportH.Region.Set(rep, "EU-Central")

	st := shared.NewMessage(stationTy)
	stationH.Station.Set(st, "EDDF")
	stationH.Temperature.Set(st, 19.5)
	reportH.Stations.Append(rep, st)

	// Read child back through parent list using the standalone stationH handle!
	gotChild := reportH.Stations.Get(rep, 0)
	assert.Equal(t, "EDDF", stationH.Station.Get(gotChild))
	assert.Equal(t, float32(19.5), stationH.Temperature.Get(gotChild))

	// Round-trip through wire format and standard proto.Unmarshal.
	raw, err := rep.Marshal()
	require.NoError(t, err)

	var wire weatherv1.WeatherReport
	require.NoError(t, proto.Unmarshal(raw, &wire))
	assert.Equal(t, "EU-Central", wire.Region)
	require.Len(t, wire.WeatherStations, 1)
	assert.Equal(t, "EDDF", wire.WeatherStations[0].Station)
	assert.Equal(t, float32(19.5), wire.WeatherStations[0].Temperature)

	// Wrapper interface check on *hyperpb.Message.
	var w hyperpb.Wrapper = rep
	assert.Equal(t, rep, w.HyperMessage())
}
