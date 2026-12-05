// Package erasure codes and decodes Reed-Solomon stripes in the interleaved
// layout, the scheme the stripe commands name "/stripe/rs/0".
//
// A stripe chunk is dealt out to k data pieces one cell at a time: the first
// cell to data piece 0, the next to data piece 1, and so on, returning to data
// piece 0 after data piece k-1. Each row of k data cells gives m parity cells,
// one for each parity piece. The last row may be short: its data cells keep
// their real lengths, bytes past the end of the chunk count as zeros when
// parity is computed, and each of its parity cells is as long as its longest
// data cell. No padding is stored.
//
// The code is systematic Reed-Solomon over GF(2^8) with the polynomial 0x11D.
// Its encoding matrix is the n × k Vandermonde matrix V[r][c] = r^c multiplied
// by the inverse of its top k rows. Everything here is part of what
// "/stripe/rs/0" pins: a change to any of it makes different pieces, and needs
// a new scheme version.
//
// A [Layout] holds the arithmetic: the length of each piece, and where a byte
// range of the chunk is found in the data pieces. [Layout.Encode] makes the
// pieces, [Layout.NewRangeReader] puts a range back together from the data
// pieces, and [Layout.Rebuild] makes any piece's cells from k others, for a
// read with a data piece missing and for repair.
package erasure

import (
	"errors"
	"fmt"
	"math"
)

// DefaultCellCap is the largest cell [CellSize] chooses by default, 1 MiB.
const DefaultCellCap = 1 << 20

// MaxSlots is the most pieces a stripe can have, the limit of GF(2^8).
const MaxSlots = 256

var (
	// ErrInvalidScheme says k, m or the cell size is out of range.
	ErrInvalidScheme = errors.New("invalid scheme")
	// ErrInvalidSize says the stripe chunk is empty, or too short to give
	// every data piece a byte.
	ErrInvalidSize = errors.New("invalid size")
)

// CellSize returns the cell size for a stripe chunk of size bytes coded into k
// data pieces: size divided by k, rounded up, when that is less than limit,
// and limit otherwise. A chunk smaller than k × limit is then coded in a
// single row.
func CellSize(size uint64, k int, limit uint64) uint64 {
	if k < 1 {
		return 0
	}
	c := size / uint64(k)
	if size%uint64(k) != 0 {
		c++
	}
	return min(c, limit)
}

// Range is a run of bytes in a piece.
type Range struct {
	Offset uint64
	Length uint64
}

// Layout says how a stripe chunk is dealt across the pieces of a stripe.
// Slots are numbered from 0: the data pieces first, then the parity pieces.
type Layout struct {
	size uint64
	k, m int
	cell uint64
}

// NewLayout returns the layout of a stripe chunk of size bytes coded into k
// data pieces and m parity pieces with the given cell size.
//
// It fails with [ErrInvalidScheme] if k, m or the cell size is less than 1,
// if k + m is greater than [MaxSlots] or if k cells are longer than a uint64
// can count, and with [ErrInvalidSize] if size is 0 or
// some data piece would be empty. It does not require the cell size to be the
// one [CellSize] chooses.
func NewLayout(size, k, m, cellSize uint64) (Layout, error) {
	if k < 1 || m < 1 || k > MaxSlots || m > MaxSlots || k+m > MaxSlots {
		return Layout{}, fmt.Errorf("%w: k = %d, m = %d", ErrInvalidScheme, k, m)
	}
	if cellSize < 1 {
		return Layout{}, fmt.Errorf("%w: cell size is 0", ErrInvalidScheme)
	}
	// A row of k cells must have a length a uint64 can hold.
	if cellSize > math.MaxUint64/k {
		return Layout{}, fmt.Errorf("%w: a row of %d cells of %d bytes is too long", ErrInvalidScheme, k, cellSize)
	}
	if size == 0 {
		return Layout{}, fmt.Errorf("%w: stripe chunk is empty", ErrInvalidSize)
	}
	// Every data piece has a byte when (k - 1) × cell < size, written here so
	// the product cannot overflow.
	if k > 1 && cellSize > (size-1)/(k-1) {
		return Layout{}, fmt.Errorf("%w: %d bytes leave a data piece empty with k = %d and %d-byte cells",
			ErrInvalidSize, size, k, cellSize)
	}
	if cellSize > size {
		// k is 1: a cell longer than the chunk holds no more than the chunk.
		cellSize = size
	}
	return Layout{size: size, k: int(k), m: int(m), cell: cellSize}, nil
}

// Size returns the length of the stripe chunk.
func (l Layout) Size() uint64 { return l.size }

// K returns the number of data pieces.
func (l Layout) K() int { return l.k }

// M returns the number of parity pieces.
func (l Layout) M() int { return l.m }

// Slots returns the number of pieces, k + m.
func (l Layout) Slots() int { return l.k + l.m }

// CellSize returns the cell size.
func (l Layout) CellSize() uint64 { return l.cell }

// rowSize is the number of chunk bytes in a full row.
func (l Layout) rowSize() uint64 { return uint64(l.k) * l.cell }

// Rows returns the number of rows, counting a short last row.
func (l Layout) Rows() uint64 {
	rows := l.size / l.rowSize()
	if l.size%l.rowSize() != 0 {
		rows++
	}
	return rows
}

// dataBefore returns how many of the first x bytes of the chunk are in data
// piece i.
func (l Layout) dataBefore(i int, x uint64) uint64 {
	rows, rem := x/l.rowSize(), x%l.rowSize()
	n := rows * l.cell
	if start := uint64(i) * l.cell; rem > start {
		n += min(rem-start, l.cell)
	}
	return n
}

// parityBefore returns how many bytes a parity piece holds for the first x
// bytes of the chunk, where x ends a row or the chunk.
func (l Layout) parityBefore(x uint64) uint64 {
	return x/l.rowSize()*l.cell + min(x%l.rowSize(), l.cell)
}

// before returns how many bytes the piece in slot holds for the first x bytes
// of the chunk, where x ends a row or the chunk.
func (l Layout) before(slot int, x uint64) uint64 {
	if slot < l.k {
		return l.dataBefore(slot, x)
	}
	return l.parityBefore(x)
}

// PieceSize returns the length of the piece in slot. It panics if slot is out
// of range.
func (l Layout) PieceSize(slot int) uint64 {
	l.checkSlot(slot)
	return l.before(slot, l.size)
}

func (l Layout) checkSlot(slot int) {
	if slot < 0 || slot >= l.Slots() {
		panic(fmt.Sprintf("erasure: slot %d out of range for %d slots", slot, l.Slots()))
	}
}

// checkRange fails unless offset and length name bytes inside the chunk.
func (l Layout) checkRange(offset, length uint64) error {
	if offset > l.size || length > l.size-offset {
		return fmt.Errorf("erasure: range of %d bytes at %d is outside a stripe chunk of %d bytes", length, offset, l.size)
	}
	return nil
}

// DataRanges returns where the length bytes at offset in the stripe chunk are
// found in the data pieces: one range for each data piece, in slot order. A
// range may be empty. Read in the order the layout deals them, the ranges
// hold the bytes of the chunk's range and nothing else.
func (l Layout) DataRanges(offset, length uint64) ([]Range, error) {
	if err := l.checkRange(offset, length); err != nil {
		return nil, err
	}
	ranges := make([]Range, l.k)
	for i := range ranges {
		start := l.dataBefore(i, offset)
		ranges[i] = Range{Offset: start, Length: l.dataBefore(i, offset+length) - start}
	}
	return ranges, nil
}

// RowsOf returns the first and last rows that hold any of the length bytes at
// offset in the stripe chunk. The length must be at least 1.
func (l Layout) RowsOf(offset, length uint64) (first, last uint64, err error) {
	if err := l.checkRange(offset, length); err != nil {
		return 0, 0, err
	}
	if length == 0 {
		return 0, 0, fmt.Errorf("erasure: an empty range is in no row")
	}
	return offset / l.rowSize(), (offset + length - 1) / l.rowSize(), nil
}

// RowRange returns the bytes of the piece in slot that belong to the rows
// from first to last. It is empty when the piece has no bytes in those rows,
// as a data piece may have none in a short last row.
func (l Layout) RowRange(slot int, first, last uint64) (Range, error) {
	l.checkSlot(slot)
	if first > last || last >= l.Rows() {
		return Range{}, fmt.Errorf("erasure: rows %d to %d are outside a stripe of %d rows", first, last, l.Rows())
	}
	start := l.before(slot, first*l.rowSize())
	// The last row ends at the end of the chunk. The end of a full last row
	// may be past what a uint64 can hold, so it is never multiplied out.
	chunkEnd := l.size
	if last < l.Rows()-1 {
		chunkEnd = (last + 1) * l.rowSize()
	}
	end := l.before(slot, chunkEnd)
	return Range{Offset: start, Length: end - start}, nil
}

// cellLen returns the length of the cell of the piece in slot in a row that
// holds rowBytes bytes of the chunk.
func (l Layout) cellLen(slot int, rowBytes uint64) uint64 {
	if slot >= l.k {
		return min(rowBytes, l.cell)
	}
	if start := uint64(slot) * l.cell; rowBytes > start {
		return min(rowBytes-start, l.cell)
	}
	return 0
}

// rowBytes returns how many bytes of the chunk are in row.
func (l Layout) rowBytes(row uint64) uint64 {
	return min(l.rowSize(), l.size-row*l.rowSize())
}
