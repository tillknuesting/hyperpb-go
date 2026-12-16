package maps

import (
	"buf.build/go/hyperpb/internal/swiss"
	"buf.build/go/hyperpb/internal/zc"
)

func (m *IntToScalar[K, V]) Table() *swiss.Table[K, V]        { return &m.table }
func (m *IntToString[K]) Table() *swiss.Table[K, zc.Range]    { return &m.table }
func (m *IntToBytes[K]) Table() *swiss.Table[K, zc.Range]     { return &m.table }
func (m *IntToMessage[K, M]) Table() *swiss.Table[K, *M]      { return &m.table }

func (m *StringToScalar[V]) Table() *swiss.Table[zc.Range, V]     { return &m.table }
func (m *StringToString) Table() *swiss.Table[zc.Range, zc.Range] { return &m.table }
func (m *StringToBytes) Table() *swiss.Table[zc.Range, zc.Range]  { return &m.table }
func (m *StringToMessage[M]) Table() *swiss.Table[zc.Range, *M]   { return &m.table }

func (m *BoolToScalar[V]) Table() *swiss.Table[byte, V]     { return &m.table }
func (m *BoolToString) Table() *swiss.Table[byte, zc.Range] { return &m.table }
func (m *BoolToBytes) Table() *swiss.Table[byte, zc.Range]  { return &m.table }
func (m *BoolToMessage[M]) Table() *swiss.Table[byte, *M]   { return &m.table }
