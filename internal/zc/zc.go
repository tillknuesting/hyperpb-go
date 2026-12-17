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

// Package zc provides helpers for working with zero-copy ranges.
package zc

import (
	"fmt"
	"math"
	"unsafe"

	"buf.build/go/hyperpb/internal/arena"
	"buf.build/go/hyperpb/internal/debug"
	"buf.build/go/hyperpb/internal/xunsafe"
)

// arenaFlag occupies bit 63 of a Range.
//
// Normal zero-copy ranges encode (offset uint32 | len uint32<<32) where Protobuf
// wire buffers are strictly < 2 GiB (len <= math.MaxInt32), so bit 63 is always 0.
// When bit 63 is 1, the remaining 63 bits hold the arena address of a
// length-prefixed byte slice ([len uint32][bytes...]) allocated inside Shared.arena.
// Because arena memory stays alive as long as the owning Shared/Message is live,
// this requires zero GC write barriers and zero per-call heap allocations.
const arenaFlag Range = 1 << 63

// Range is a representation of a []byte as a slice relative to some larger byte
// array (bit 63 == 0), or as a pointer to an arena-allocated length-prefixed
// byte slice (bit 63 == 1).
//
// The zero value faithfully represents an empty slice.
type Range uint64

// New creates a new Range over the given source buffer with the given start
// and length.
func New(src *byte, start *byte, len int) Range {
	offset := xunsafe.Sub(start, src)
	return NewRaw(offset, len)
}

// NewRaw is like New, but it only takes the offset and length.
func NewRaw(offset, len int) Range {
	debug.Assert(offset >= 0 && offset <= math.MaxUint32 && len >= 0 && len <= math.MaxInt32,
		"offset too large for zc: [%d:%d]", offset, len)
	return Range(offset) | Range(len)<<32
}

// AllocBytes copies b into arena a as a length-prefixed blob and returns an
// arena-tagged Range. Returns 0 for empty slices.
func AllocBytes(a *arena.Arena, b []byte) Range {
	if len(b) == 0 {
		return 0
	}
	if len(b) > math.MaxInt32 {
		panic(fmt.Sprintf("hyperpb: arena bytes length %d exceeds 2 GiB Protobuf limit", len(b)))
	}
	p := a.Alloc(4 + len(b))
	addr := Range(xunsafe.AddrOf(p))
	if addr&arenaFlag != 0 {
		panic("hyperpb: arena address collides with Range tag bit")
	}
	*xunsafe.Cast[uint32](p) = uint32(len(b))
	copy(unsafe.Slice(xunsafe.Add(p, 4), len(b)), b)
	return arenaFlag | addr
}

// AllocString copies s into arena a as a length-prefixed blob and returns an
// arena-tagged Range. Returns 0 for empty strings.
func AllocString(a *arena.Arena, s string) Range {
	if len(s) == 0 {
		return 0
	}
	if len(s) > math.MaxInt32 {
		panic(fmt.Sprintf("hyperpb: arena string length %d exceeds 2 GiB Protobuf limit", len(s)))
	}
	p := a.Alloc(4 + len(s))
	addr := Range(xunsafe.AddrOf(p))
	if addr&arenaFlag != 0 {
		panic("hyperpb: arena address collides with Range tag bit")
	}
	*xunsafe.Cast[uint32](p) = uint32(len(s))
	copy(unsafe.Slice(xunsafe.Add(p, 4), len(s)), s)
	return arenaFlag | addr
}

// IsArena reports whether this Range points to an arena-allocated blob rather
// than an offset inside the parse source buffer.
func (r Range) IsArena() bool { return r&arenaFlag != 0 }

// Start returns the start offset of this slice within its source.
func (r Range) Start() int { return int(uint32(r)) }

// End returns the end offset of this slice within its source.
func (r Range) End() int { return r.Start() + r.Len() }

// Len returns the length of this Range.
func (r Range) Len() int {
	if r&arenaFlag != 0 {
		p := xunsafe.Addr[uint32](r &^ arenaFlag).AssertValid()
		return int(*p)
	}
	return int(r >> 32)
}

// Bytes converts this Range into a byte slice, given its source.
//
// NOTE: Go refuses to inline this function sometimes. Range.String does not
// appear to have this problem.
func (r Range) Bytes(src *byte) []byte {
	if r&arenaFlag != 0 {
		p := xunsafe.Addr[byte](r &^ arenaFlag).AssertValid()
		n := int(*xunsafe.Cast[uint32](p))
		if n == 0 {
			return nil
		}
		return unsafe.Slice(xunsafe.Add(p, 4), n)
	}
	if r.Len() == 0 {
		return nil
	}
	return unsafe.Slice(xunsafe.Add(src, r.Start()), r.Len())
}

// String converts this Range into a string, given its source.
func (r Range) String(src *byte) string {
	if r&arenaFlag != 0 {
		p := xunsafe.Addr[byte](r &^ arenaFlag).AssertValid()
		n := int(*xunsafe.Cast[uint32](p))
		if n == 0 {
			return ""
		}
		return unsafe.String(xunsafe.Add(p, 4), n)
	}
	if r.Len() == 0 {
		return ""
	}
	return unsafe.String(xunsafe.Add(src, r.Start()), r.Len())
}

// Format implements [fmt.Formatter].
func (r Range) Format(s fmt.State, verb rune) {
	if r&arenaFlag != 0 {
		debug.Fprintf("arena(%#x,len=%d)", uint64(r&^arenaFlag), r.Len()).Format(s, verb)
		return
	}
	debug.Fprintf("[%d:%d]", r.Start(), r.End()).Format(s, verb)
}

// ExtractFrom is a helper for creating extraction funcs. It exists to work
// around an inliner limitation.
type ExtractFrom struct {
	Src *byte
}

// Bytes calls [Range.Bytes] on the given raw range.
//
// This exists to work around inlining failure in certain places in the parser.
func (e ExtractFrom) Bytes(raw uint64) []byte {
	r := Range(raw)
	if r&arenaFlag != 0 {
		p := xunsafe.Addr[byte](r &^ arenaFlag).AssertValid()
		n := int(*xunsafe.Cast[uint32](p))
		if n == 0 {
			return nil
		}
		return unsafe.Slice(xunsafe.Add(p, 4), n)
	}
	if r.Len() == 0 {
		return nil
	}
	p := (*byte)(unsafe.Add(unsafe.Pointer(e.Src), r.Start()))
	return unsafe.Slice(p, r.Len())
}
