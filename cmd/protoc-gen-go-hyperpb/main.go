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

// Command protoc-gen-go-hyperpb is a protoc plugin that generates thin,
// Opaque-API-style typed Go wrappers over hyperpb-rw Tier 3 handles.
//
// Unlike codegen-heavy serializers such as vtprotobuf (which emit thousands of
// lines of per-message wire parsing/encoding code), protoc-gen-go-hyperpb
// emits only zero-overhead `type Foo hyperpb.Message` definitions and tiny
// inlineable getter/setter methods forwarding to pre-bound hyperpb handles.
// All wire parsing and marshaling runs on hyperpb's shared O(1) bytecode VM.
//
// Plugin flags (--go-hyperpb_opt=...):
//   - grpc=true: also generate <file>_hyperpb_grpc.pb.go with typed gRPC
//     Server/Client interfaces, GC-safe default registration, and a method
//     descriptor table for opt-in pooled-arena registration.
package main

import (
	"flag"

	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/types/pluginpb"
)

func main() {
	var flags flag.FlagSet
	genGRPC := flags.Bool("grpc", false, "also generate typed gRPC service stubs (*_hyperpb_grpc.pb.go)")

	protogen.Options{
		ParamFunc: flags.Set,
	}.Run(func(plugin *protogen.Plugin) error {
		plugin.SupportedFeatures = uint64(pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL)
		for _, f := range plugin.Files {
			if !f.Generate {
				continue
			}
			generateFile(plugin, f)
			if *genGRPC && len(f.Services) > 0 {
				generateGRPCFile(plugin, f)
			}
		}
		return nil
	})
}
