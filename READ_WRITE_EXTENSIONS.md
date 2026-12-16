# Read/Write & Fast-Marshal Extensions (`tillknuesting/hyperpb-go`)

Upstream [`bufbuild/hyperpb-go`](https://github.com/bufbuild/hyperpb-go) is strictly read-only: mutating `protoreflect.Message` methods panic, and `proto.Marshal` falls back to generic `protoreflect` encoding.

This fork adds **Tier 1 (Fast Single-Pass Backward Marshal)** and **Tier 2 (Full GC-Safe `protoreflect` Mutation)** while keeping **0% overhead on the parser hot path**.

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

---

## Verification

- **Google `prototest.Message` conformance suite** (`TestPrototestConformance`): 100% pass across 12 message types including `weatherv1.WeatherReport`, `structpb.Struct`, `Scalars`, `Repeated`, `Maps` (all 192 map key/value combinations), `MessageMaps`, `Oneof`, `Graph`, `Groups` (proto2), `Proto2Strings` (editions), `Extensions`, and `descriptorpb.FileDescriptorProto`.
- **Full wire corpus round-trip** (`TestMarshalCorpus` + `TestUnmarshal`): 100% pass across all `internal/testdata` specimens (`descriptor`, `groups`, `maps`, `oneof`, `repeated`, `rsb/{log,mesh,minecraft,mk48}`, `scalars`, `tags`) verifying `proto.Marshal`, `m.Marshal`, `m.MarshalDeterministic`, and `m.MarshalAppend`.
- **GC safety, COW, `proto.Clone`/`proto.Merge`, UTF-8, & `-race`:** Tested with `runtime.GC()` stress, cross-arena `Shared.Free()`, input-buffer immutability checks, and `go test -race` (with `checkptr` enabled on all new packages).

---

## Benchmarks (Raspberry Pi 4 `linux/arm64`, Go 1.27.4)

Measured on the 5 payloads from [`golang-protobuf-json`](https://github.com/tillknuesting/golang-protobuf-json) (min of 3 runs, `-benchtime=400ms`, zero codegen, full UTF-8 validation):

### Marshal

| Payload | Stock `hyperpb v0.1.3` fallback | Stock `protobuf v1.36.12` | `vtprotobuf` (codegen) | `hyperpb-rw` (`m.Marshal()`) | `hyperpb-rw` (`MarshalAppend`) | Speedup vs stock `hyperpb` |
|---|--:|--:|--:|--:|--:|--:|
| **SmallEvent** (155 B) | 6,421 ns | 4,620 ns (13 allocs) | 1,088 ns (1 alloc) | **1,030 ns** (1 alloc) | **845 ns** (0 allocs) | **6.2×** (7.6× append) |
| **MediumOrder** (481 B) | 22,542 ns | 10,647 ns (25 allocs) | 2,638 ns (1 alloc) | **3,353 ns** (1 alloc) | **2,743 ns** (0 allocs) | **6.7×** (8.2× append) |
| **LargeBatch** (78,836 B) | 4,252,183 ns | 2,153,273 ns (6,001 allocs) | 492,633 ns (1 alloc) | **474,767 ns** (1 alloc) | **419,241 ns** (0 allocs) | **9.0×** (10.1× append) |
| **Telemetry** (36,039 B) | 773,105 ns | 82,699 ns (1 alloc) | 97,496 ns (1 alloc) | **80,903 ns** (1 alloc) | **58,392 ns** (0 allocs, 617 MB/s) | **9.6×** (13.2× append) |
| **LogEntry** (1,766 B) | 24,402 ns | 23,657 ns (81 allocs) | 6,060 ns (1 alloc) | **4,692 ns** (1 alloc) | **3,036 ns** (0 allocs, 582 MB/s) | **5.2×** (8.0× append) |

### RoundTrip (`Marshal` + `Unmarshal`) & Unmarshal Regression Check

| Payload | Stock `protobuf v1.36.12` | `vtprotobuf` (codegen) | `hyperpb-rw` (default) | `hyperpb-rw-arena` (0 allocs) | `hyperpb-rw-arena` Unmarshal |
|---|--:|--:|--:|--:|--:|
| **SmallEvent** | 12,299 ns | 3,542 ns (13 allocs) | 5,353 ns (6 allocs) | **2,186 ns** (0 allocs) | 1,148 ns (0 allocs) |
| **MediumOrder** | 33,564 ns | 11,463 ns (52 allocs) | 13,081 ns (7 allocs) | **6,533 ns** (0 allocs) | 3,393 ns (0 allocs) |
| **LargeBatch** | 5,574,161 ns | 1,755,539 ns (5,874 allocs) | 1,769,785 ns (18 allocs) | **912,746 ns** (0 allocs) | 455,322 ns (0 allocs) |
| **Telemetry** | 219,004 ns | 240,557 ns (6 allocs) | 223,814 ns (6 allocs) | **93,534 ns** (0 allocs) | 32,363 ns (0 allocs, 1,114 MB/s) |
| **LogEntry** | 64,852 ns | 22,276 ns (61 allocs) | 21,930 ns (8 allocs) | **9,093 ns** (0 allocs) | 5,942 ns (0 allocs) |

### Tier 2 Read-Modify-Write (`Unmarshal` → mutate string + upsert map entry → `Marshal`)

| Payload | Stock `protobuf v1.36.12` | `vtprotobuf` (codegen) | `hyperpb-rw-arena` |
|---|--:|--:|--:|
| **SmallEvent** | 12,796 ns (1,256 B, 41 allocs) | 3,222 ns (664 B, 12 allocs) | **3,839 ns** (48 B, 1 alloc) |
| **LogEntry** | 65,447 ns (8,832 B, 225 allocs) | 23,383 ns (6,048 B, 60 allocs) | **10,954 ns** (49 B, 1 alloc) |
