# Read/Write, Fast-Marshal & Typed Accessor Extensions (`tillknuesting/hyperpb-go`)

Upstream [`bufbuild/hyperpb-go`](https://github.com/bufbuild/hyperpb-go) is strictly read-only: mutating `protoreflect.Message` methods panic, `proto.Marshal` falls back to generic `protoreflect` encoding, and reading fields requires `protoreflect.Value` boxing.

This fork adds three tiers while keeping **0% overhead on the parser hot path**:
- **Tier 1:** Single-Pass Table-Driven Backward Marshaler (`Marshal`, `MarshalDeterministic`, `MarshalAppend`, `ProtoMethods().Marshal`).
- **Tier 2:** Full GC-Safe `protoreflect` Mutation (passing Google's `prototest.Message` conformance suite).
- **Tier 3:** Zero-Reflection, Zero-Allocation Typed Field Handles & Declarative Struct Binder (`Bind[S]` / `MustBind[S]`).

---

## Architecture

### 1. Tier 1 — Single-Pass Table-Driven Backward Marshaler ([`marshal.go`](marshal.go), [`internal/tdp/marshal_plan.go`](internal/tdp/marshal_plan.go))
- **Precomputed marshal plan:** During `Compile`, `Type.BuildMarshalPlan()` flattens every field descriptor into a compact `[]tdp.MarshalField` slice sorted in ascending field-number order.
- **Single-pass backward encoding:** Walking fields in reverse from the end of a pooled scratch buffer writes length-delimited submessages, packed repeated slices, and map entries **without a separate `Size()` pass** and without double-iterating maps.
- **Hooked into `proto.Marshal` automatically:** `ProtoMethods().Marshal` is wired to `marshalShim` (with `SupportMarshalDeterministic`), and `Methods.Size` is intentionally left `nil` so standard `google.golang.org/protobuf/proto.Marshal(m)` invokes the single-pass encoder directly.
- **Direct API:** `(*Message).Marshal()`, `(*Message).MarshalDeterministic()`, and `(*Message).MarshalAppend(dst)` (0 allocs/op when `cap(dst)` suffices).
- **Hot-path details:**
  - Single-pass SWAR UTF-8 copy+validation (`copyAndValidateUTF8`) on proto3/editions UTF-8 strings.
  - Direct little-endian bulk copies for packed `fixed32`/`fixed64`/`float`/`double` slices.
  - Direct `swiss.Table` map encoding across all 9 `(K, V)` storage widths, with a specialized `map<string, string>` path and SWAR bitmask iteration (`occ & 0x8080_8080_8080_8080` + `bits.TrailingZeros64`) in [`internal/swiss/table.go`](internal/swiss/table.go).

### 2. Tier 2 — Full GC-Safe `protoreflect` Mutation ([`mutate.go`](mutate.go), [`internal/zc/zc.go`](internal/zc/zc.go), [`internal/swiss/`](internal/swiss/table.go))
Upstream `hyperpb` uses pointer-free message slabs (`xunsafe.StoreNoWB`, zero GC write barriers), which is only GC-safe when every internal pointer stays inside `Shared.arena`. To support full mutation **without adding write barriers or touching the parser hot path**:

- **Bit-63 arena-tagged `zc.Range` ([`internal/zc/zc.go`](internal/zc/zc.go)):** Protobuf wire payloads are strictly `< 2 GiB`, so bit 63 of `zc.Range` (`offset | len<<32`) is always `0` on unmarshaled zero-copy ranges. Mutated strings, bytes, map string keys/values, and unknown fields are copied into `Shared.arena` as `[len uint32][bytes...]` and tagged with `arenaFlag = 1 << 63`. Unmarshaled fields stay zero-copy; mutated fields stay inside the arena with **0 GC write barriers** and **0 Go heap pointers**.
- **Copy-on-write lists (`mutableList`):** Mutating a zero-copy packed scalar slice (`IsZC() == true`) or an inline `repeated.Messages` slab spills once into `Shared.arena`, leaving the original input wire `[]byte` untouched even under `WithAllowAlias(true)`.
- **Tombstone-deleting & resizing SwissTable maps (`mutableMap`):** Added tombstone sentinel `deleted = 0x7e` and `deleted uint32` (fitting into existing 4-byte struct padding with 0 extra bytes) in [`internal/swiss/table.go`](internal/swiss/table.go), plus `Delete`/`DeleteFunc` and automatic growth/rehash updating the message's map slot pointer.
- **Cross-arena adoption (`adoptMessage`):** Assigning a message from another `Shared` arena or any foreign `protoreflect.Message` (such as standard gencode structs) deep-copies it into the target message's `Shared.arena`, so freeing the source arena can never dangle pointers.
- **Full `protoreflect` conformance:** Implemented `Set`, `Clear`, `Reset`, `Mutable`, `NewField`, `SetUnknown`, `MessageType.Zero()` returning an invalid `*Message`, and zero-alloc `xprotoreflect` extractors — enabling standard `proto.Clone`, `proto.Merge`, and passing Google's official `prototest.Message` conformance suite.

### 3. Tier 3 — Zero-Reflection Typed Field Handles & `MustBind[S]` ([`access.go`](access.go))
Even with arena allocation and backward marshaling, `protoreflect` still boxes `protoreflect.Value`, `&immutableMap`, `&immutableList`, and `&mutableMap` on the Go heap (`~1,282–1,448 ns, 3 allocs` just to read 6 fields + 1 map entry; `1 alloc / 49 B` on Read-Modify-Write).

Tier 3 binds each field's compiled byte offset, presence bit, and storage layout **once at startup** into strongly-typed Go value handles — eliminating all runtime reflection, interface boxing, and map-wrapper allocations without generating a single line of `.pb.go` code:

```go
type EventFields struct {
	ID     hyperpb.ScalarField[uint64]
	Type   hyperpb.ScalarField[pb.EventType] // accepts generated Go enum types directly!
	UserID hyperpb.ScalarField[uint64]
	IsBot  hyperpb.BoolField
	Page   hyperpb.StringField
	Attrs  hyperpb.StringStringMapField
}

// Once at startup (resolves snake_case, `hyperpb:"name"`, or `hyperpb:"<number>"` tags):
var evF = hyperpb.MustBind[EventFields](evType)

// Per-request hot path — 0 heap allocs/op end-to-end:
m := shared.NewMessage(evType)
_ = m.Unmarshal(wire, hyperpb.WithAllowAlias(true))
evF.Page.Set(m, "/checkout/confirmed")
evF.Attrs.Set(m, "enriched_by", "edge-gateway-eu1")
out, _ := m.MarshalAppend(buf[:0])
shared.Free()
```

- **Supported handle types:**
  - Singular / optional / oneof: `ScalarField[T]` (`~int32 | ~int64 | ~uint32 | ~uint64 | ~float32 | ~float64`), `BoolField`, `StringField`, `BytesField`, `MessageField` (`Get`, `Has`, `Set`, `Clear`, `Mutable`, `Type`). Handles proto2 non-zero defaults, `-0.0` float presence, multi-variant oneof switching, and cold fields.
  - Repeated lists: `ScalarListField[T]` (regular, packed fixed, zigzag `sint32`/`sint64`, COW spill, zero-copy `Slice()`), `BoolListField`, `StringListField`, `BytesListField`, `MessageListField` (`AppendNew`, `Values`).
  - Maps: `StringStringMapField`, `StringBytesMapField`, `StringBoolMapField`, `StringScalarMapField[V]`, `StringMessageMapField`, `IntStringMapField[K]`, `IntScalarMapField[K, V]` (`Len`, `Get`, `Has`, `Set`, `Delete`, `Clear`, `All`).
- **Stenciled non-generic SwissTable lookup/delete ([`internal/swiss/table.go`](internal/swiss/table.go)):** Concrete `LookupFuncU64x{U8,U32,U64}` and `DeleteFuncU64x{U8,U32,U64}` keep `zc.ExtractFrom.Bytes` stack-allocated so string-keyed map `Get`, `Set`, and `Delete` run at **0 allocs/op**.
- **Runtime type safety:** Every handle stores its owning `*tdp.Library` and `TypeOffset` and panics immediately if called with a `*Message` of a different type.

---

## Verification & Hardening

- **Google `prototest.Message` conformance suite** (`TestPrototestConformance`): 100% pass across 12 message types including `weatherv1.WeatherReport`, `structpb.Struct`, `Scalars`, `Repeated`, `Maps` (all 192 map key/value combinations), `MessageMaps`, `Oneof`, `Graph`, `Groups` (proto2), `Proto2Strings` (editions), `Extensions`, and `descriptorpb.FileDescriptorProto`.
- **Full wire corpus round-trip** (`TestMarshalCorpus` + `TestUnmarshal`): 100% pass across all `internal/testdata` specimens (`descriptor`, `groups`, `maps`, `oneof`, `repeated`, `rsb/{log,mesh,minecraft,mk48}`, `scalars`, `tags`) verifying `proto.Marshal`, `m.Marshal`, `m.MarshalDeterministic`, and `m.MarshalAppend`.
- **Tier 3 typed accessors & 0-alloc proof** (`TestTypedAccessors*`): End-to-end scalar/enum/oneof/repeated/map parity against `protoreflect`, `testing.AllocsPerRun == 0.0` across `Unmarshal → Typed Map Get/Set/Delete → MarshalAppend`, and wrong-type / invalid-tag / zero-handle panic guards.
- **Untrusted-input hardening ([`fuzz_rw_test.go`](fuzz_rw_test.go), `TestHardeningRecursionAndBounds`):**
  - Explicit recursion-depth limits (`maxMarshalDepth = 10000` on `Marshal` & `Initialized`, `maxAdoptDepth = 10000` on cross-arena/foreign `adoptMessage`) — cyclic singular/repeated/map graphs fail cleanly instead of overflowing the Go stack.
  - Strict 2 GiB (`math.MaxInt32`) bounds on parser wire inputs (`vm.Run`), arena string/bytes blobs (`zc.AllocString`/`zc.AllocBytes` + tag-bit collision guard), and `backwardEncoder.grow`.
  - Safe zero-value `&hyperpb.Message{}` (`IsValid()` checks `Shared != nil`), uninitialized Tier 3 handle guards (`h.lib == nil`), cross-type `mutableMap`/`mutableList` aliasing checks, and `TAGS=debug` SwissTable shrink-rehash compaction (`from.hard` assert fix).
- **Differential fuzzing ([`fuzz_rw_test.go`](fuzz_rw_test.go)):** 72,469 coverage-guided fuzz executions across 8 schema shapes against official generated `protobuf-go` with zero failures:
  - `FuzzMarshalRoundTrip` (**38,587 execs**): arbitrary wire bytes → `Unmarshal (WithAllowAlias)` → `Marshal` / `MarshalDeterministic` / `MarshalAppend` / `proto.Marshal` → decode equality & wire immutability.
  - `FuzzTier2MutationDifferential` (**16,625 execs**): random `protoreflect` mutation streams (scalars, lists, maps, tombstones, submessages, cross-arena `Shared.Free()`, unknowns, `proto.Clone`, `Reset`) vs official gencode oracle.
  - `FuzzTier3TypedAccessorsDifferential` (**17,257 execs**): random Tier 3 `MustBind[S]` handle operations (scalars, optional presence, COW lists, string/int SwissTable maps, nested messages) vs official gencode oracle.
- **GC safety, COW, `proto.Clone`/`proto.Merge`, UTF-8, `-tags=debug`, & `-race`:** Tested with `runtime.GC()` stress, cross-arena `Shared.Free()`, input-buffer immutability checks, `-tags=debug`, and `go test -race` (with `checkptr` enabled on all new packages).

---

## Benchmarks (Raspberry Pi 4 `linux/arm64`, Go 1.27.4)

Measured on the 5 payloads from [`golang-protobuf-json`](https://github.com/tillknuesting/golang-protobuf-json) (min of 3 runs, `-benchtime=500ms`, zero codegen, full UTF-8 validation):

### Tier 1 — Marshal

| Payload | Stock `hyperpb v0.1.3` fallback | Stock `protobuf v1.36.12` | `vtprotobuf` (codegen) | `hyperpb-rw` (`m.Marshal()`) | `hyperpb-rw` (`MarshalAppend`) | Speedup vs stock `hyperpb` |
|---|--:|--:|--:|--:|--:|--:|
| **SmallEvent** (155 B) | 6,421 ns | 4,620 ns (13 allocs) | 1,269 ns (1 alloc) | **1,091 ns** (1 alloc) | **840 ns** (0 allocs) | **5.9×** (7.6× append) |
| **MediumOrder** (481 B) | 22,542 ns | 10,647 ns (25 allocs) | 3,040 ns (1 alloc) | **3,737 ns** (1 alloc) | **2,860 ns** (0 allocs) | **6.0×** (7.9× append) |
| **LargeBatch** (78,836 B) | 4,252,183 ns | 2,153,273 ns (6,001 allocs) | 499,770 ns (1 alloc) | **474,187 ns** (1 alloc) | **422,583 ns** (0 allocs) | **9.0×** (10.1× append) |
| **Telemetry** (36,039 B) | 773,105 ns | 82,699 ns (1 alloc) | 113,982 ns (1 alloc) | **86,813 ns** (1 alloc) | **58,510 ns** (0 allocs, 616 MB/s) | **8.9×** (13.2× append) |
| **LogEntry** (1,766 B) | 24,402 ns | 23,657 ns (81 allocs) | 6,592 ns (1 alloc) | **5,605 ns** (1 alloc) | **3,134 ns** (0 allocs, 564 MB/s) | **4.4×** (7.8× append) |

### Full RoundTrip (`Marshal` + `Unmarshal`) & Unmarshal Regression Check

| Payload | Stock `protobuf v1.36.12` | `vtprotobuf` (codegen) | `hyperpb-rw` (default) | `hyperpb-rw-arena` (0 allocs) | `hyperpb-rw-arena` Unmarshal |
|---|--:|--:|--:|--:|--:|
| **SmallEvent** | 12,299 ns | 3,608 ns (13 allocs) | 6,614 ns (6 allocs) | **2,266 ns** (0 allocs) | 1,140 ns (0 allocs) |
| **MediumOrder** | 33,564 ns | 12,573 ns (52 allocs) | 14,038 ns (7 allocs) | **6,722 ns** (0 allocs) | 3,222 ns (0 allocs) |
| **LargeBatch** | 5,574,161 ns | 1,732,444 ns (5,874 allocs) | 1,500,603 ns (18 allocs) | **895,320 ns** (0 allocs) | 450,555 ns (0 allocs) |
| **Telemetry** | 219,004 ns | 249,054 ns (6 allocs) | 224,410 ns (6 allocs) | **92,832 ns** (0 allocs) | 32,276 ns (0 allocs, 1,117 MB/s) |
| **LogEntry** | 64,852 ns | 23,213 ns (61 allocs) | 24,307 ns (8 allocs) | **9,247 ns** (0 allocs) | 5,753 ns (0 allocs) |

### Tier 2 vs Tier 3 Read-Modify-Write (`Unmarshal` → mutate string + upsert map entry → `Marshal`)

| Payload | Stock `protobuf v1.36.12` | `vtprotobuf` (codegen) | Tier 2 `hyperpb-rw` (`protoreflect`) | **Tier 3 `hyperpb-rw-typed` (`MustBind`)** | Tier 3 vs `vtprotobuf` |
|---|--:|--:|--:|--:|--:|
| **SmallEvent** (155 B) | 12,759 ns (1,256 B, 41 allocs) | 3,232 ns (664 B, 12 allocs) | 3,812 ns (49 B, 1 alloc) | **2,583 ns (0 B, 0 allocs)** | **1.25× faster** (4.94× vs official) |
| **LogEntry** (1,766 B) | 63,881 ns (8,832 B, 225 allocs) | 22,861 ns (6,048 B, 60 allocs) | 10,893 ns (50 B, 1 alloc) | **9,711 ns (0 allocs)** | **2.35× faster** (6.58× vs official) |

### Tier 3 FieldRead Microbenchmark (6 fields + 1 map lookup on a decoded message)

| Payload | Upstream `hyperpb` (`protoreflect`) | **Tier 3 `hyperpb-typed` (`MustBind`)** | Generated Go Struct (`*pb.X`) | Tier 3 vs `protoreflect` |
|---|--:|--:|--:|--:|
| **SmallEvent** | 1,265 ns (64 B, 3 allocs) | **197.2 ns (0 B, 0 allocs)** | 45.1 ns (0 allocs) | **6.41× faster** (3 → 0 allocs) |
| **LogEntry** | 1,431 ns (104 B, 3 allocs) | **187.8 ns (0 B, 0 allocs)** | 50.6 ns (0 allocs) | **7.62× faster** (3 → 0 allocs) |
