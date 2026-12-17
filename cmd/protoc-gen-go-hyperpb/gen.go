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
	"fmt"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	hyperpbPkg       = protogen.GoImportPath("buf.build/go/hyperpb")
	syncPkg          = protogen.GoImportPath("sync")
	contextPkg       = protogen.GoImportPath("context")
	iterPkg          = protogen.GoImportPath("iter")
	protoPkg         = protogen.GoImportPath("google.golang.org/protobuf/proto")
	protodescPkg     = protogen.GoImportPath("google.golang.org/protobuf/reflect/protodesc")
	protoreflectPkg  = protogen.GoImportPath("google.golang.org/protobuf/reflect/protoreflect")
	protoregistryPkg = protogen.GoImportPath("google.golang.org/protobuf/reflect/protoregistry")
	descriptorpbPkg  = protogen.GoImportPath("google.golang.org/protobuf/types/descriptorpb")
	grpcPkg          = protogen.GoImportPath("google.golang.org/grpc")
)

type fieldSpec struct {
	field       *protogen.Field
	handleField string // exported Go name in handle struct (for MustBind)
	handleType  string // e.g. hyperpb.StringField
	goType      string // Go value type for scalar/list/map value
	keyGoType   string // Go key type for map
	kind        fieldKind
	sameFileMsg *protogen.Message // non-nil when message target is generated in this file
}

type fieldKind int

const (
	fkUnsupported fieldKind = iota
	fkScalar
	fkBool
	fkString
	fkBytes
	fkMessage
	fkScalarList
	fkBoolList
	fkStringList
	fkBytesList
	fkMessageList
	fkStringStringMap
	fkStringBytesMap
	fkStringBoolMap
	fkStringScalarMap
	fkStringMessageMap
	fkIntStringMap
	fkIntScalarMap
)

func collectMessages(msgs []*protogen.Message) []*protogen.Message {
	var out []*protogen.Message
	var walk func([]*protogen.Message)
	walk = func(list []*protogen.Message) {
		for _, m := range list {
			if m.Desc.IsMapEntry() {
				continue
			}
			out = append(out, m)
			walk(m.Messages)
		}
	}
	walk(msgs)
	return out
}

func collectEnums(file *protogen.File) []*protogen.Enum {
	var out []*protogen.Enum
	out = append(out, file.Enums...)
	var walk func([]*protogen.Message)
	walk = func(list []*protogen.Message) {
		for _, m := range list {
			if m.Desc.IsMapEntry() {
				continue
			}
			out = append(out, m.Enums...)
			walk(m.Messages)
		}
	}
	walk(file.Messages)
	return out
}

func scalarGoType(g *protogen.GeneratedFile, fd protoreflect.FieldDescriptor, field *protogen.Field, file *protogen.File) (string, bool) {
	switch fd.Kind() {
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return "int32", true
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return "uint32", true
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return "int64", true
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return "uint64", true
	case protoreflect.FloatKind:
		return "float32", true
	case protoreflect.DoubleKind:
		return "float64", true
	case protoreflect.EnumKind:
		if field != nil && field.Enum != nil && field.Enum.Location.SourceFile == file.Desc.Path() {
			return field.Enum.GoIdent.GoName, true
		}
		return g.QualifiedGoIdent(protoreflectPkg.Ident("EnumNumber")), true
	default:
		return "", false
	}
}

func mapIntKeyType(k protoreflect.Kind) (string, bool) {
	switch k {
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return "int32", true
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return "uint32", true
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return "int64", true
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return "uint64", true
	default:
		return "", false
	}
}

func classifyField(g *protogen.GeneratedFile, file *protogen.File, msgSet map[protoreflect.FullName]*protogen.Message, f *protogen.Field) fieldSpec {
	hp := func(name string) string {
		return g.QualifiedGoIdent(hyperpbPkg.Ident(name))
	}
	spec := fieldSpec{
		field:       f,
		handleField: f.GoName,
	}
	fd := f.Desc

	if fd.IsMap() {
		kd := fd.MapKey()
		vd := fd.MapValue()
		if kd.Kind() == protoreflect.StringKind {
			spec.keyGoType = "string"
			switch vd.Kind() {
			case protoreflect.StringKind:
				spec.kind = fkStringStringMap
				spec.goType = "string"
				spec.handleType = hp("StringStringMapField")
			case protoreflect.BytesKind:
				spec.kind = fkStringBytesMap
				spec.goType = "[]byte"
				spec.handleType = hp("StringBytesMapField")
			case protoreflect.BoolKind:
				spec.kind = fkStringBoolMap
				spec.goType = "bool"
				spec.handleType = hp("StringBoolMapField")
			case protoreflect.MessageKind, protoreflect.GroupKind:
				spec.kind = fkStringMessageMap
				spec.handleType = hp("StringMessageMapField")
				if target, ok := msgSet[vd.Message().FullName()]; ok {
					spec.sameFileMsg = target
					spec.goType = "*" + target.GoIdent.GoName
				} else {
					spec.goType = "*" + hp("Message")
				}
			default:
				if vt, ok := scalarGoType(g, vd, nil, file); ok {
					spec.kind = fkStringScalarMap
					spec.goType = vt
					spec.handleType = fmt.Sprintf("%s[%s]", hp("StringScalarMapField"), vt)
				}
			}
			return spec
		}
		if kt, ok := mapIntKeyType(kd.Kind()); ok {
			spec.keyGoType = kt
			if vd.Kind() == protoreflect.StringKind {
				spec.kind = fkIntStringMap
				spec.goType = "string"
				spec.handleType = fmt.Sprintf("%s[%s]", hp("IntStringMapField"), kt)
				return spec
			}
			if vt, ok := scalarGoType(g, vd, nil, file); ok {
				spec.kind = fkIntScalarMap
				spec.goType = vt
				spec.handleType = fmt.Sprintf("%s[%s, %s]", hp("IntScalarMapField"), kt, vt)
				return spec
			}
		}
		return spec
	}

	if fd.IsList() {
		switch fd.Kind() {
		case protoreflect.BoolKind:
			spec.kind = fkBoolList
			spec.goType = "bool"
			spec.handleType = hp("BoolListField")
		case protoreflect.StringKind:
			spec.kind = fkStringList
			spec.goType = "string"
			spec.handleType = hp("StringListField")
		case protoreflect.BytesKind:
			spec.kind = fkBytesList
			spec.goType = "[]byte"
			spec.handleType = hp("BytesListField")
		case protoreflect.MessageKind, protoreflect.GroupKind:
			spec.kind = fkMessageList
			spec.handleType = hp("MessageListField")
			if target, ok := msgSet[fd.Message().FullName()]; ok {
				spec.sameFileMsg = target
				spec.goType = "*" + target.GoIdent.GoName
			} else {
				spec.goType = "*" + hp("Message")
			}
		default:
			if vt, ok := scalarGoType(g, fd, f, file); ok {
				spec.kind = fkScalarList
				spec.goType = vt
				spec.handleType = fmt.Sprintf("%s[%s]", hp("ScalarListField"), vt)
			}
		}
		return spec
	}

	// Singular field.
	switch fd.Kind() {
	case protoreflect.BoolKind:
		spec.kind = fkBool
		spec.goType = "bool"
		spec.handleType = hp("BoolField")
	case protoreflect.StringKind:
		spec.kind = fkString
		spec.goType = "string"
		spec.handleType = hp("StringField")
	case protoreflect.BytesKind:
		spec.kind = fkBytes
		spec.goType = "[]byte"
		spec.handleType = hp("BytesField")
	case protoreflect.MessageKind, protoreflect.GroupKind:
		spec.kind = fkMessage
		spec.handleType = hp("MessageField")
		if target, ok := msgSet[fd.Message().FullName()]; ok {
			spec.sameFileMsg = target
			spec.goType = "*" + target.GoIdent.GoName
		} else {
			spec.goType = "*" + hp("Message")
		}
	default:
		if vt, ok := scalarGoType(g, fd, f, file); ok {
			spec.kind = fkScalar
			spec.goType = vt
			spec.handleType = fmt.Sprintf("%s[%s]", hp("ScalarField"), vt)
		}
	}
	return spec
}

func fileSymbolPrefix(file *protogen.File) string {
	s := file.Desc.Path()
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func generateFile(plugin *protogen.Plugin, file *protogen.File) {
	filename := file.GeneratedFilenamePrefix + "_hyperpb.pb.go"
	g := plugin.NewGeneratedFile(filename, file.GoImportPath)

	msgs := collectMessages(file.Messages)
	enums := collectEnums(file)
	msgSet := make(map[protoreflect.FullName]*protogen.Message, len(msgs))
	for _, m := range msgs {
		msgSet[m.Desc.FullName()] = m
	}

	prefix := fileSymbolPrefix(file)
	rawDescBytes, err := proto.Marshal(file.Proto)
	if err != nil {
		plugin.Error(fmt.Errorf("marshal FileDescriptorProto %s: %w", file.Desc.Path(), err))
		return
	}

	g.P("// Code generated by protoc-gen-go-hyperpb. DO NOT EDIT.")
	g.P("// source: ", file.Desc.Path())
	g.P()
	g.P("package ", file.GoPackageName)
	g.P()

	// Emit enums.
	for _, e := range enums {
		ename := e.GoIdent.GoName
		g.P("type ", ename, " int32")
		g.P()
		g.P("const (")
		for _, v := range e.Values {
			g.P("\t", v.GoIdent.GoName, " ", ename, " = ", v.Desc.Number())
		}
		g.P(")")
		g.P()
	}

	// File-scoped shared hyperpb.Library & lazy/eager initialization.
	libVar := "hyperLib_" + prefix
	fdVar := "hyperFileDesc_" + prefix
	onceVar := "hyperInitOnce_" + prefix
	initFn := "initHyper_" + prefix
	rawVar := "hyperRawDesc_" + prefix

	g.P("var (")
	g.P("\t", onceVar, " ", syncPkg.Ident("Once"))
	g.P("\t", fdVar, " ", protoreflectPkg.Ident("FileDescriptor"))
	g.P("\t", libVar, " *", hyperpbPkg.Ident("Library"))
	for _, m := range msgs {
		g.P("\thyperTy_", m.GoIdent.GoName, " *", hyperpbPkg.Ident("MessageType"))
		g.P("\thyperH_", m.GoIdent.GoName, " hyperHandles_", m.GoIdent.GoName)
	}
	g.P(")")
	g.P()

	// Exported eager initializer so servers can pay the one-time compile cost at startup.
	exportInit := "InitHyperFile_" + prefix
	g.P("// ", exportInit, " eagerly compiles all message types in ", file.Desc.Path(), " into a single shared hyperpb.Library.")
	g.P("func ", exportInit, "() { ", onceVar, ".Do(", initFn, ") }")
	g.P()

	// Exported FileDescriptor & Library accessors.
	g.P("// HyperLibrary_", prefix, " returns the compiled shared *hyperpb.Library for ", file.Desc.Path(), ".")
	g.P("func HyperLibrary_", prefix, "() *", hyperpbPkg.Ident("Library"), " {")
	g.P("\t", onceVar, ".Do(", initFn, ")")
	g.P("\treturn ", libVar)
	g.P("}")
	g.P()

	g.P("func ", initFn, "() {")
	g.P("\tvar fdp ", descriptorpbPkg.Ident("FileDescriptorProto"))
	g.P("\tif err := ", protoPkg.Ident("Unmarshal"), "(", rawVar, ", &fdp); err != nil {")
	g.P("\t\tpanic(err)")
	g.P("\t}")
	g.P("\tfd, err := ", protodescPkg.Ident("NewFile"), "(&fdp, ", protoregistryPkg.Ident("GlobalFiles"), ")")
	g.P("\tif err != nil {")
	g.P("\t\tpanic(err)")
	g.P("\t}")
	g.P("\t", fdVar, " = fd")
	g.P("\t", libVar, " = ", hyperpbPkg.Ident("CompileFileDescriptor"), "(fd)")
	for _, m := range msgs {
		lookup := descriptorLookupExpr(fdVar, m)
		g.P("\thyperTy_", m.GoIdent.GoName, " = ", libVar, ".Type(", lookup, ")")
		g.P("\thyperH_", m.GoIdent.GoName, " = ", hyperpbPkg.Ident("MustBind"), "[hyperHandles_", m.GoIdent.GoName, "](hyperTy_", m.GoIdent.GoName, ")")
	}
	g.P("}")
	g.P()

	// Emit each message's handle struct, zero-overhead wrapper type, and typed methods.
	for _, m := range msgs {
		mname := m.GoIdent.GoName
		specs := make([]fieldSpec, 0, len(m.Fields))
		for _, f := range m.Fields {
			specs = append(specs, classifyField(g, file, msgSet, f))
		}

		// Handle struct bound once via MustBind.
		g.P("type hyperHandles_", mname, " struct {")
		for _, sp := range specs {
			if sp.kind == fkUnsupported {
				continue
			}
			g.P("\t", sp.handleField, " ", sp.handleType, " `hyperpb:\"", sp.field.Desc.Number(), "\"`")
		}
		g.P("}")
		g.P()

		// Zero-overhead wrapper type! *Foo IS an arena-allocated *hyperpb.Message.
		g.P("// ", mname, " is a zero-overhead typed wrapper over hyperpb.Message.")
		g.P("type ", mname, " ", hyperpbPkg.Ident("Message"))
		g.P()
		g.P("var (")
		g.P("\t_ ", protoPkg.Ident("Message"), " = (*", mname, ")(nil)")
		g.P("\t_ ", hyperpbPkg.Ident("Wrapper"), " = (*", mname, ")(nil)")
		g.P(")")
		g.P()

		g.P("// ", mname, "HyperType returns the compiled *hyperpb.MessageType for ", mname, ".")
		g.P("func ", mname, "HyperType() *", hyperpbPkg.Ident("MessageType"), " {")
		g.P("\t", onceVar, ".Do(", initFn, ")")
		g.P("\treturn hyperTy_", mname)
		g.P("}")
		g.P()

		g.P("// New", mname, " allocates a GC-managed ", mname, " backed by its own hyperpb.Shared arena.")
		g.P("func New", mname, "() *", mname, " {")
		g.P("\treturn (*", mname, ")(", hyperpbPkg.Ident("NewMessage"), "(", mname, "HyperType()))")
		g.P("}")
		g.P()

		g.P("// New", mname, "In allocates a ", mname, " inside s (or a fresh GC-managed arena when s == nil).")
		g.P("func New", mname, "In(s *", hyperpbPkg.Ident("Shared"), ") *", mname, " {")
		g.P("\tif s == nil {")
		g.P("\t\treturn New", mname, "()")
		g.P("\t}")
		g.P("\treturn (*", mname, ")(s.NewMessage(", mname, "HyperType()))")
		g.P("}")
		g.P()

		g.P("// ", mname, "FromRaw casts a *hyperpb.Message of type ", mname, " to *", mname, " with zero allocation.")
		g.P("func ", mname, "FromRaw(m *", hyperpbPkg.Ident("Message"), ") *", mname, " { return (*", mname, ")(m) }")
		g.P()

		g.P("// HyperMessage implements hyperpb.Wrapper with zero allocation.")
		g.P("func (m *", mname, ") HyperMessage() *", hyperpbPkg.Ident("Message"), " { return (*", hyperpbPkg.Ident("Message"), ")(m) }")
		g.P()

		g.P("// ProtoReflect implements proto.Message.")
		g.P("func (m *", mname, ") ProtoReflect() ", protoreflectPkg.Ident("Message"), " {")
		g.P("\tif m == nil {")
		g.P("\t\treturn ", mname, "HyperType().Zero()")
		g.P("\t}")
		g.P("\treturn (*", hyperpbPkg.Ident("Message"), ")(m)")
		g.P("}")
		g.P()

		g.P("func (m *", mname, ") Marshal() ([]byte, error) { return (*", hyperpbPkg.Ident("Message"), ")(m).Marshal() }")
		g.P("func (m *", mname, ") MarshalAppend(dst []byte) ([]byte, error) { return (*", hyperpbPkg.Ident("Message"), ")(m).MarshalAppend(dst) }")
		g.P("func (m *", mname, ") Unmarshal(data []byte, opts ...", hyperpbPkg.Ident("UnmarshalOption"), ") error { return (*", hyperpbPkg.Ident("Message"), ")(m).Unmarshal(data, opts...) }")
		g.P()

		// Typed field accessors.
		hvar := "hyperH_" + mname
		for _, sp := range specs {
			emitFieldMethods(g, mname, hvar, sp)
		}
	}

	// Emit embedded FileDescriptorProto bytes at bottom.
	g.P("var ", rawVar, " = []byte{")
	for i := 0; i < len(rawDescBytes); i += 16 {
		end := i + 16
		if end > len(rawDescBytes) {
			end = len(rawDescBytes)
		}
		var line strings.Builder
		line.WriteByte('\t')
		for j := i; j < end; j++ {
			fmt.Fprintf(&line, "0x%02x, ", rawDescBytes[j])
		}
		g.P(line.String())
	}
	g.P("}")
}

func descriptorLookupExpr(fdVar string, m *protogen.Message) string {
	// Walk from top-level message down through any nested parents.
	var chain []string
	for cur := protoreflect.Descriptor(m.Desc); cur != nil; cur = cur.Parent() {
		if md, ok := cur.(protoreflect.MessageDescriptor); ok {
			chain = append(chain, string(md.Name()))
		} else {
			break
		}
	}
	var b strings.Builder
	b.WriteString(fdVar)
	for i := len(chain) - 1; i >= 0; i-- {
		fmt.Fprintf(&b, `.Messages().ByName(%q)`, chain[i])
	}
	return b.String()
}

func emitFieldMethods(g *protogen.GeneratedFile, mname, hvar string, sp fieldSpec) {
	fn := sp.field.GoName
	rawExpr := fmt.Sprintf("(*%s)(m)", g.QualifiedGoIdent(hyperpbPkg.Ident("Message")))
	hfield := hvar + "." + sp.handleField

	switch sp.kind {
	case fkUnsupported:
		g.P("// Field ", fn, " has an unsupported map key/value combination; access via m.ProtoReflect().")

	case fkScalar, fkBool, fkString, fkBytes:
		zeroRet := zeroValueExpr(sp.kind)
		g.P("func (m *", mname, ") Get", fn, "() ", sp.goType, " {")
		g.P("\tif m == nil { return ", zeroRet, " }")
		g.P("\treturn ", hfield, ".Get(", rawExpr, ")")
		g.P("}")
		g.P("func (m *", mname, ") Set", fn, "(v ", sp.goType, ") { ", hfield, ".Set(", rawExpr, ", v) }")
		g.P("func (m *", mname, ") Has", fn, "() bool { return m != nil && ", hfield, ".Has(", rawExpr, ") }")
		g.P("func (m *", mname, ") Clear", fn, "() { if m != nil { ", hfield, ".Clear(", rawExpr, ") } }")
		g.P()

	case fkMessage:
		g.P("func (m *", mname, ") Get", fn, "() ", sp.goType, " {")
		g.P("\tif m == nil { return nil }")
		if sp.sameFileMsg != nil {
			g.P("\treturn (*", sp.sameFileMsg.GoIdent.GoName, ")(", hfield, ".Get(", rawExpr, "))")
		} else {
			g.P("\treturn ", hfield, ".Get(", rawExpr, ")")
		}
		g.P("}")
		if sp.sameFileMsg != nil {
			g.P("func (m *", mname, ") Set", fn, "(v ", sp.goType, ") { ", hfield, ".Set(", rawExpr, ", (*", hyperpbPkg.Ident("Message"), ")(v)) }")
		} else {
			g.P("func (m *", mname, ") Set", fn, "(v ", sp.goType, ") { ", hfield, ".Set(", rawExpr, ", v) }")
		}
		g.P("func (m *", mname, ") Has", fn, "() bool { return m != nil && ", hfield, ".Has(", rawExpr, ") }")
		g.P("func (m *", mname, ") Clear", fn, "() { if m != nil { ", hfield, ".Clear(", rawExpr, ") } }")
		g.P()

	case fkScalarList:
		g.P("func (m *", mname, ") ", fn, "Len() int { if m == nil { return 0 }; return ", hfield, ".Len(", rawExpr, ") }")
		g.P("func (m *", mname, ") ", fn, "At(i int) ", sp.goType, " { return ", hfield, ".Get(", rawExpr, ", i) }")
		g.P("func (m *", mname, ") ", fn, "Slice() ([]", sp.goType, ", bool) { if m == nil { return nil, true }; return ", hfield, ".Slice(", rawExpr, ") }")
		g.P("func (m *", mname, ") Set", fn, "At(i int, v ", sp.goType, ") { ", hfield, ".Set(", rawExpr, ", i, v) }")
		g.P("func (m *", mname, ") Append", fn, "(v ", sp.goType, ") { ", hfield, ".Append(", rawExpr, ", v) }")
		g.P("func (m *", mname, ") Clear", fn, "() { if m != nil { ", hfield, ".Clear(", rawExpr, ") } }")
		g.P()

	case fkBoolList, fkStringList, fkBytesList:
		g.P("func (m *", mname, ") ", fn, "Len() int { if m == nil { return 0 }; return ", hfield, ".Len(", rawExpr, ") }")
		g.P("func (m *", mname, ") ", fn, "At(i int) ", sp.goType, " { return ", hfield, ".Get(", rawExpr, ", i) }")
		g.P("func (m *", mname, ") Set", fn, "At(i int, v ", sp.goType, ") { ", hfield, ".Set(", rawExpr, ", i, v) }")
		g.P("func (m *", mname, ") Append", fn, "(v ", sp.goType, ") { ", hfield, ".Append(", rawExpr, ", v) }")
		g.P("func (m *", mname, ") Clear", fn, "() { if m != nil { ", hfield, ".Clear(", rawExpr, ") } }")
		g.P()

	case fkMessageList:
		g.P("func (m *", mname, ") ", fn, "Len() int { if m == nil { return 0 }; return ", hfield, ".Len(", rawExpr, ") }")
		if sp.sameFileMsg != nil {
			tname := sp.sameFileMsg.GoIdent.GoName
			g.P("func (m *", mname, ") ", fn, "At(i int) *", tname, " { return (*", tname, ")(", hfield, ".Get(", rawExpr, ", i)) }")
			g.P("func (m *", mname, ") Set", fn, "At(i int, v *", tname, ") { ", hfield, ".Set(", rawExpr, ", i, (*", hyperpbPkg.Ident("Message"), ")(v)) }")
			g.P("func (m *", mname, ") Append", fn, "(v *", tname, ") { ", hfield, ".Append(", rawExpr, ", (*", hyperpbPkg.Ident("Message"), ")(v)) }")
			g.P("func (m *", mname, ") AppendNew", fn, "() *", tname, " { return (*", tname, ")(", hfield, ".AppendNew(", rawExpr, ")) }")
		} else {
			g.P("func (m *", mname, ") ", fn, "At(i int) ", sp.goType, " { return ", hfield, ".Get(", rawExpr, ", i) }")
			g.P("func (m *", mname, ") Set", fn, "At(i int, v ", sp.goType, ") { ", hfield, ".Set(", rawExpr, ", i, v) }")
			g.P("func (m *", mname, ") Append", fn, "(v ", sp.goType, ") { ", hfield, ".Append(", rawExpr, ", v) }")
			g.P("func (m *", mname, ") AppendNew", fn, "() ", sp.goType, " { return ", hfield, ".AppendNew(", rawExpr, ") }")
		}
		g.P("func (m *", mname, ") Clear", fn, "() { if m != nil { ", hfield, ".Clear(", rawExpr, ") } }")
		g.P()

	case fkStringStringMap:
		g.P("func (m *", mname, ") ", fn, "Len() int { if m == nil { return 0 }; return ", hfield, ".Len(", rawExpr, ") }")
		g.P("func (m *", mname, ") Get", fn, "(k string) (string, bool) { if m == nil { return \"\", false }; return ", hfield, ".Get(", rawExpr, ", k) }")
		g.P("func (m *", mname, ") Set", fn, "(k, v string) { ", hfield, ".Set(", rawExpr, ", k, v) }")
		g.P("func (m *", mname, ") Delete", fn, "(k string) bool { if m == nil { return false }; return ", hfield, ".Delete(", rawExpr, ", k) }")
		g.P("func (m *", mname, ") Clear", fn, "() { if m != nil { ", hfield, ".Clear(", rawExpr, ") } }")
		g.P("func (m *", mname, ") All", fn, "() ", iterPkg.Ident("Seq2"), "[string, string] { if m == nil { return func(func(string, string) bool) {} }; return ", hfield, ".All(", rawExpr, ") }")
		g.P()

	case fkStringBytesMap, fkStringBoolMap, fkStringScalarMap, fkIntStringMap, fkIntScalarMap:
		g.P("func (m *", mname, ") ", fn, "Len() int { if m == nil { return 0 }; return ", hfield, ".Len(", rawExpr, ") }")
		g.P("func (m *", mname, ") Get", fn, "(k ", sp.keyGoType, ") (", sp.goType, ", bool) { if m == nil { var z ", sp.goType, "; return z, false }; return ", hfield, ".Get(", rawExpr, ", k) }")
		g.P("func (m *", mname, ") Set", fn, "(k ", sp.keyGoType, ", v ", sp.goType, ") { ", hfield, ".Set(", rawExpr, ", k, v) }")
		g.P("func (m *", mname, ") Delete", fn, "(k ", sp.keyGoType, ") bool { if m == nil { return false }; return ", hfield, ".Delete(", rawExpr, ", k) }")
		g.P("func (m *", mname, ") Clear", fn, "() { if m != nil { ", hfield, ".Clear(", rawExpr, ") } }")
		g.P()

	case fkStringMessageMap:
		g.P("func (m *", mname, ") ", fn, "Len() int { if m == nil { return 0 }; return ", hfield, ".Len(", rawExpr, ") }")
		if sp.sameFileMsg != nil {
			tname := sp.sameFileMsg.GoIdent.GoName
			g.P("func (m *", mname, ") Get", fn, "(k string) (*", tname, ", bool) {")
			g.P("\tif m == nil { return nil, false }")
			g.P("\tv, ok := ", hfield, ".Get(", rawExpr, ", k)")
			g.P("\treturn (*", tname, ")(v), ok")
			g.P("}")
			g.P("func (m *", mname, ") Mutable", fn, "(k string) *", tname, " { return (*", tname, ")(", hfield, ".Mutable(", rawExpr, ", k)) }")
			g.P("func (m *", mname, ") Set", fn, "(k string, v *", tname, ") { ", hfield, ".Set(", rawExpr, ", k, (*", hyperpbPkg.Ident("Message"), ")(v)) }")
		} else {
			g.P("func (m *", mname, ") Get", fn, "(k string) (", sp.goType, ", bool) { if m == nil { return nil, false }; return ", hfield, ".Get(", rawExpr, ", k) }")
			g.P("func (m *", mname, ") Mutable", fn, "(k string) ", sp.goType, " { return ", hfield, ".Mutable(", rawExpr, ", k) }")
			g.P("func (m *", mname, ") Set", fn, "(k string, v ", sp.goType, ") { ", hfield, ".Set(", rawExpr, ", k, v) }")
		}
		g.P("func (m *", mname, ") Delete", fn, "(k string) bool { if m == nil { return false }; return ", hfield, ".Delete(", rawExpr, ", k) }")
		g.P("func (m *", mname, ") Clear", fn, "() { if m != nil { ", hfield, ".Clear(", rawExpr, ") } }")
		g.P()
	}
}

func zeroValueExpr(k fieldKind) string {
	switch k {
	case fkBool:
		return "false"
	case fkString:
		return `""`
	case fkBytes:
		return "nil"
	default:
		return "0"
	}
}

// generateGRPCFile emits <file>_hyperpb_grpc.pb.go with standard typed Go gRPC
// Client/Server interfaces backed by hyperpb-rw wrappers:
//   - Register<Service>Server registers the 100% GC-safe default (1 arena/RPC).
//   - <Service>HyperMethods returns a lightweight method table for opt-in
//     pooled-arena registration via hypergrpc without changing handler code.
func generateGRPCFile(plugin *protogen.Plugin, file *protogen.File) {
	filename := file.GeneratedFilenamePrefix + "_hyperpb_grpc.pb.go"
	g := plugin.NewGeneratedFile(filename, file.GoImportPath)

	g.P("// Code generated by protoc-gen-go-hyperpb (grpc=true). DO NOT EDIT.")
	g.P("// source: ", file.Desc.Path())
	g.P()
	g.P("package ", file.GoPackageName)
	g.P()

	// Emit shared HyperMethodSpec once per file.
	g.P("// HyperMethodSpec describes a unary RPC method so an external gRPC")
	g.P("// adapter (such as pkg/hypergrpc) can run the exact same typed server")
	g.P("// implementation with opt-in pooled arenas and zero-copy frame pinning.")
	g.P("type HyperMethodSpec struct {")
	g.P("\tName    string")
	g.P("\tReqType *", hyperpbPkg.Ident("MessageType"))
	g.P("\tInvoke  func(srv any, ctx ", contextPkg.Ident("Context"), ", req *", hyperpbPkg.Ident("Message"), ") (*", hyperpbPkg.Ident("Message"), ", error)")
	g.P("}")
	g.P()

	for _, svc := range file.Services {
		sname := svc.GoName
		fullSvc := string(svc.Desc.FullName())

		g.P("const ", sname, "_ServiceName = ", fmt.Sprintf("%q", fullSvc))
		g.P()
		g.P("const (")
		for _, m := range svc.Methods {
			if m.Desc.IsStreamingClient() || m.Desc.IsStreamingServer() {
				continue
			}
			fullPath := fmt.Sprintf("/%s/%s", fullSvc, m.Desc.Name())
			g.P("\t", sname, "_", m.GoName, "_FullMethodName = ", fmt.Sprintf("%q", fullPath))
		}
		g.P(")")
		g.P()

		// Client interface + implementation (100% GC-safe default).
		g.P("type ", sname, "Client interface {")
		for _, m := range svc.Methods {
			if m.Desc.IsStreamingClient() || m.Desc.IsStreamingServer() {
				continue
			}
			g.P("\t", m.GoName, "(ctx ", contextPkg.Ident("Context"), ", in *", m.Input.GoIdent.GoName, ", opts ...", grpcPkg.Ident("CallOption"), ") (*", m.Output.GoIdent.GoName, ", error)")
		}
		g.P("}")
		g.P()

		clientStruct := strings.ToLower(sname[:1]) + sname[1:] + "Client"
		g.P("type ", clientStruct, " struct { cc ", grpcPkg.Ident("ClientConnInterface"), " }")
		g.P()
		g.P("func New", sname, "Client(cc ", grpcPkg.Ident("ClientConnInterface"), ") ", sname, "Client { return &", clientStruct, "{cc: cc} }")
		g.P()

		for _, m := range svc.Methods {
			if m.Desc.IsStreamingClient() || m.Desc.IsStreamingServer() {
				continue
			}
			g.P("func (c *", clientStruct, ") ", m.GoName, "(ctx ", contextPkg.Ident("Context"), ", in *", m.Input.GoIdent.GoName, ", opts ...", grpcPkg.Ident("CallOption"), ") (*", m.Output.GoIdent.GoName, ", error) {")
			g.P("\tout := New", m.Output.GoIdent.GoName, "()")
			g.P("\tif err := c.cc.Invoke(ctx, ", sname, "_", m.GoName, "_FullMethodName, in, out, opts...); err != nil {")
			g.P("\t\treturn nil, err")
			g.P("\t}")
			g.P("\treturn out, nil")
			g.P("}")
			g.P()
		}

		// Server interface.
		g.P("type ", sname, "Server interface {")
		for _, m := range svc.Methods {
			if m.Desc.IsStreamingClient() || m.Desc.IsStreamingServer() {
				continue
			}
			g.P("\t", m.GoName, "(", contextPkg.Ident("Context"), ", *", m.Input.GoIdent.GoName, ") (*", m.Output.GoIdent.GoName, ", error)")
		}
		g.P("}")
		g.P()

		// GC-safe default registration (standard google.golang.org/grpc pattern).
		g.P("// Register", sname, "Server registers srv on s in 100% GC-safe mode")
		g.P("// (1 arena per RPC; callers may safely retain req/resp past return).")
		g.P("// Requires a hyperpb-capable CodecV2 on s (e.g. grpc.ForceServerCodecV2(hypergrpc.NewCodec())).")
		g.P("func Register", sname, "Server(s ", grpcPkg.Ident("ServiceRegistrar"), ", srv ", sname, "Server) {")
		g.P("\ts.RegisterService(&", sname, "_ServiceDesc, srv)")
		g.P("}")
		g.P()

		for _, m := range svc.Methods {
			if m.Desc.IsStreamingClient() || m.Desc.IsStreamingServer() {
				continue
			}
			hname := fmt.Sprintf("_%s_%s_Handler", sname, m.GoName)
			inName := m.Input.GoIdent.GoName
			g.P("func ", hname, "(srv any, ctx ", contextPkg.Ident("Context"), ", dec func(any) error, interceptor ", grpcPkg.Ident("UnaryServerInterceptor"), ") (any, error) {")
			g.P("\tin := New", inName, "()")
			g.P("\tif err := dec(in); err != nil { return nil, err }")
			g.P("\tif interceptor == nil { return srv.(", sname, "Server).", m.GoName, "(ctx, in) }")
			g.P("\tinfo := &", grpcPkg.Ident("UnaryServerInfo"), "{Server: srv, FullMethod: ", sname, "_", m.GoName, "_FullMethodName}")
			g.P("\thandler := func(ctx ", contextPkg.Ident("Context"), ", req any) (any, error) {")
			g.P("\t\treturn srv.(", sname, "Server).", m.GoName, "(ctx, req.(*", inName, "))")
			g.P("\t}")
			g.P("\treturn interceptor(ctx, in, info, handler)")
			g.P("}")
			g.P()
		}

		g.P("var ", sname, "_ServiceDesc = ", grpcPkg.Ident("ServiceDesc"), "{")
		g.P("\tServiceName: ", sname, "_ServiceName,")
		g.P("\tHandlerType: (*", sname, "Server)(nil),")
		g.P("\tMethods: []", grpcPkg.Ident("MethodDesc"), "{")
		for _, m := range svc.Methods {
			if m.Desc.IsStreamingClient() || m.Desc.IsStreamingServer() {
				continue
			}
			hname := fmt.Sprintf("_%s_%s_Handler", sname, m.GoName)
			g.P("\t\t{MethodName: ", fmt.Sprintf("%q", m.Desc.Name()), ", Handler: ", hname, "},")
		}
		g.P("\t},")
		g.P("\tMetadata: ", fmt.Sprintf("%q", file.Desc.Path()), ",")
		g.P("}")
		g.P()

		// HyperMethods table for opt-in pooled-arena registration.
		g.P("// ", sname, "HyperMethods returns the method table for opt-in pooled-arena")
		g.P("// gRPC registration with zero changes to ", sname, "Server implementations.")
		g.P("func ", sname, "HyperMethods() []HyperMethodSpec {")
		g.P("\treturn []HyperMethodSpec{")
		for _, m := range svc.Methods {
			if m.Desc.IsStreamingClient() || m.Desc.IsStreamingServer() {
				continue
			}
			inName := m.Input.GoIdent.GoName
			g.P("\t\t{")
			g.P("\t\t\tName: ", fmt.Sprintf("%q", m.Desc.Name()), ",")
			g.P("\t\t\tReqType: ", inName, "HyperType(),")
			g.P("\t\t\tInvoke: func(srv any, ctx ", contextPkg.Ident("Context"), ", raw *", hyperpbPkg.Ident("Message"), ") (*", hyperpbPkg.Ident("Message"), ", error) {")
			g.P("\t\t\t\tresp, err := srv.(", sname, "Server).", m.GoName, "(ctx, (*", inName, ")(raw))")
			g.P("\t\t\t\tif err != nil || resp == nil { return nil, err }")
			g.P("\t\t\t\treturn (*", hyperpbPkg.Ident("Message"), ")(resp), nil")
			g.P("\t\t\t},")
			g.P("\t\t},")
		}
		g.P("\t}")
		g.P("}")
		g.P()
	}
}
