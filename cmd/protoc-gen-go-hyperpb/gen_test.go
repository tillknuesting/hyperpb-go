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

package main

import (
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"
)

func buildTestFileDescriptorProto() *descriptorpb.FileDescriptorProto {
	lblOpt := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
	lblRep := descriptorpb.FieldDescriptorProto_LABEL_REPEATED
	tStr := descriptorpb.FieldDescriptorProto_TYPE_STRING
	tI64 := descriptorpb.FieldDescriptorProto_TYPE_INT64
	tF64 := descriptorpb.FieldDescriptorProto_TYPE_DOUBLE
	tBool := descriptorpb.FieldDescriptorProto_TYPE_BOOL
	tBytes := descriptorpb.FieldDescriptorProto_TYPE_BYTES
	tMsg := descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
	tEnum := descriptorpb.FieldDescriptorProto_TYPE_ENUM
	mapEntry := true

	field := func(name string, num int32, lbl descriptorpb.FieldDescriptorProto_Label, typ descriptorpb.FieldDescriptorProto_Type, typeName string) *descriptorpb.FieldDescriptorProto {
		f := &descriptorpb.FieldDescriptorProto{
			Name:     proto.String(name),
			Number:   proto.Int32(num),
			Label:    &lbl,
			Type:     &typ,
			JsonName: proto.String(name),
		}
		if typeName != "" {
			f.TypeName = proto.String(typeName)
		}
		return f
	}

	strMapEntry := func(name string, valType descriptorpb.FieldDescriptorProto_Type, valTypeName string) *descriptorpb.DescriptorProto {
		return &descriptorpb.DescriptorProto{
			Name:    proto.String(name),
			Options: &descriptorpb.MessageOptions{MapEntry: &mapEntry},
			Field: []*descriptorpb.FieldDescriptorProto{
				field("key", 1, lblOpt, tStr, ""),
				field("value", 2, lblOpt, valType, valTypeName),
			},
		}
	}

	return &descriptorpb.FileDescriptorProto{
		Name:    proto.String("demo.proto"),
		Package: proto.String("demo.v1"),
		Syntax:  proto.String("proto3"),
		Options: &descriptorpb.FileOptions{
			GoPackage: proto.String("example.com/demo/hpb;hpb"),
		},
		EnumType: []*descriptorpb.EnumDescriptorProto{
			{
				Name: proto.String("Status"),
				Value: []*descriptorpb.EnumValueDescriptorProto{
					{Name: proto.String("STATUS_UNSPECIFIED"), Number: proto.Int32(0)},
					{Name: proto.String("STATUS_OK"), Number: proto.Int32(1)},
				},
			},
		},
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("Item"),
				Field: []*descriptorpb.FieldDescriptorProto{
					field("sku", 1, lblOpt, tStr, ""),
					field("price", 2, lblOpt, tI64, ""),
				},
			},
			{
				Name: proto.String("Order"),
				Field: []*descriptorpb.FieldDescriptorProto{
					field("id", 1, lblOpt, tI64, ""),
					field("active", 2, lblOpt, tBool, ""),
					field("raw", 3, lblOpt, tBytes, ""),
					field("status", 4, lblOpt, tEnum, ".demo.v1.Status"),
					field("primary", 5, lblOpt, tMsg, ".demo.v1.Item"),
					field("items", 6, lblRep, tMsg, ".demo.v1.Item"),
					field("readings", 7, lblRep, tF64, ""),
					field("tags", 8, lblRep, tStr, ""),
					field("attrs", 9, lblRep, tMsg, ".demo.v1.Order.AttrsEntry"),
					field("counts", 10, lblRep, tMsg, ".demo.v1.Order.CountsEntry"),
					field("by_key", 11, lblRep, tMsg, ".demo.v1.Order.ByKeyEntry"),
				},
				NestedType: []*descriptorpb.DescriptorProto{
					strMapEntry("AttrsEntry", tStr, ""),
					strMapEntry("CountsEntry", tI64, ""),
					strMapEntry("ByKeyEntry", tMsg, ".demo.v1.Item"),
				},
			},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{
			{
				Name: proto.String("OrderService"),
				Method: []*descriptorpb.MethodDescriptorProto{
					{
						Name:       proto.String("Process"),
						InputType:  proto.String(".demo.v1.Order"),
						OutputType: proto.String(".demo.v1.Order"),
					},
				},
			},
		},
	}
}

func TestGenerateValidGo(t *testing.T) {
	t.Parallel()

	req := &pluginpb.CodeGeneratorRequest{
		FileToGenerate: []string{"demo.proto"},
		ProtoFile:      []*descriptorpb.FileDescriptorProto{buildTestFileDescriptorProto()},
	}
	plugin, err := protogen.Options{}.New(req)
	require.NoError(t, err)
	for _, f := range plugin.Files {
		generateFile(plugin, f)
		generateGRPCFile(plugin, f)
	}
	resp := plugin.Response()
	require.Empty(t, resp.GetError())
	require.Len(t, resp.File, 2)

	fset := token.NewFileSet()
	for _, gf := range resp.File {
		content := gf.GetContent()
		_, parseErr := parser.ParseFile(fset, gf.GetName(), content, parser.AllErrors)
		require.NoError(t, parseErr, "generated file %s failed to parse", gf.GetName())
	}

	msgCode := resp.File[0].GetContent()
	assert.Contains(t, msgCode, "type Order hyperpb.Message")
	assert.Contains(t, msgCode, "func (m *Order) ReadingsSlice() ([]float64, bool)")
	assert.Contains(t, msgCode, "func (m *Order) ItemsAt(i int) *Item")
	assert.Contains(t, msgCode, "func (m *Order) GetAttrs(k string) (string, bool)")
	assert.Contains(t, msgCode, "func (m *Order) GetCounts(k string) (int64, bool)")
	assert.Contains(t, msgCode, "func (m *Order) GetByKey(k string) (*Item, bool)")

	grpcCode := resp.File[1].GetContent()
	assert.Contains(t, grpcCode, "type OrderServiceServer interface")
	assert.Contains(t, grpcCode, "Process(context.Context, *Order) (*Order, error)")
	assert.Contains(t, grpcCode, "func RegisterOrderServiceServer")
	assert.Contains(t, grpcCode, "func OrderServiceHyperMethods() []HyperMethodSpec")
}
