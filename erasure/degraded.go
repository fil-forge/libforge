package erasure

import (
	"fmt"
	"io"
	"slices"

	"github.com/klauspost/reedsolomon"
)

// NewDegradedRangeReader returns a reader of the length bytes at offset in
// the stripe chunk when some data pieces cannot be read. It makes the cells
// of the missing data pieces from the pieces it is given, a row at a time.
//
// rows maps a slot to a reader of that piece's [Layout.RowRange] for the rows
// [Layout.RowsOf] gives for the range. It needs at least k slots, of data
// pieces, parity pieces or both. Given more, the reader uses the k lowest
// slots and leaves the rest unread. A slot whose row range is empty may have
// a nil reader, and an empty range needs no readers.
//
// The pieces are trusted, as they are by [Layout.Rebuild]: a wrong byte in
// one gives wrong bytes out, with no error. A piece that fails to read gives
// a [SlotError]. The reader holds one row in memory.
func (l Layout) NewDegradedRangeReader(offset, length uint64, rows map[int]io.Reader) (io.Reader, error) {
	if err := l.checkRange(offset, length); err != nil {
		return nil, err
	}
	if length == 0 {
		return &degradedReader{}, nil
	}
	if len(rows) < l.k {
		return nil, fmt.Errorf("erasure: reading needs %d pieces, have %d", l.k, len(rows))
	}
	sources := make([]int, 0, len(rows))
	for slot := range rows {
		if slot < 0 || slot >= l.Slots() {
			return nil, fmt.Errorf("erasure: slot %d out of range for %d slots", slot, l.Slots())
		}
		sources = append(sources, slot)
	}
	// Data pieces before parity, which leaves the least to compute.
	slices.Sort(sources)
	sources = sources[:l.k]

	// The data cells of a row sit side by side at the start of the buffer, in
	// slot order, so they read as the bytes of the row. The cells of the
	// parity pieces used follow them.
	r := &degradedReader{
		l:        l,
		pos:      offset,
		end:      offset + length,
		pieces:   rows,
		sources:  sources,
		at:       make([]int, l.Slots()),
		required: make([]bool, l.Slots()),
		shards:   make([][]byte, l.Slots()),
	}
	for i := 0; i < l.k; i++ {
		r.at[i] = i
		r.required[i] = true
	}
	cells := l.k
	for _, slot := range sources {
		if slot < l.k {
			r.required[slot] = false
			continue
		}
		r.at[slot] = cells
		cells++
	}
	r.rebuild = cells > l.k

	// The first of the rows has the longest cells.
	cellLen := l.cellLen(l.k, l.rowBytes(offset/l.rowSize()))
	size, err := bufLen(cells, cellLen)
	if err != nil {
		return nil, err
	}
	r.cell = int(cellLen)
	r.buf = make([]byte, size)
	return r, nil
}

type degradedReader struct {
	l        Layout
	pos, end uint64
	pieces   map[int]io.Reader
	// sources are the k slots read, in order.
	sources []int
	// at is the index of a slot's cell in buf.
	at []int
	// required marks the data slots that are not read.
	required []bool
	rebuild  bool
	enc      reedsolomon.Encoder

	cell   int
	buf    []byte
	shards [][]byte
	// loaded says buf holds the row that pos is in.
	loaded bool
	err    error
}

func (r *degradedReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if r.pos == r.end {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if !r.loaded {
		if err := r.load(r.pos / r.l.rowSize()); err != nil {
			r.err = err
			return 0, err
		}
		r.loaded = true
	}
	inRow := r.pos % r.l.rowSize()
	// Stay inside the row and the range.
	rowEnd := r.l.rowBytes(r.pos / r.l.rowSize())
	n := copy(p, r.buf[inRow:min(rowEnd, inRow+(r.end-r.pos))])
	r.pos += uint64(n)
	if inRow+uint64(n) == rowEnd {
		r.loaded = false
	}
	return n, nil
}

// load reads a row's cells from the sources and makes those of the missing
// data pieces.
func (r *degradedReader) load(row uint64) error {
	l := r.l
	n := l.rowBytes(row)
	plen := int(l.cellLen(l.k, n))
	clear(r.shards)
	for _, slot := range r.sources {
		start := r.at[slot] * r.cell
		shard := r.buf[start : start+plen]
		real := l.cellLen(slot, n)
		if err := readFull(r.pieces[slot], shard[:real]); err != nil {
			return slotError(slot, fmt.Errorf("reading row %d: %w", row, err))
		}
		// A short data cell is coded with zeros after its last byte.
		clear(shard[real:])
		r.shards[slot] = shard
	}
	if !r.rebuild {
		return nil
	}
	if r.enc == nil {
		enc, err := l.coder()
		if err != nil {
			return err
		}
		r.enc = enc
	}
	for slot := 0; slot < l.k; slot++ {
		if r.required[slot] {
			// An empty shard with room to grow is rebuilt in place.
			start := slot * r.cell
			r.shards[slot] = r.buf[start : start : start+plen]
		}
	}
	if err := r.enc.ReconstructSome(r.shards, r.required); err != nil {
		return fmt.Errorf("erasure: rebuilding row %d: %w", row, err)
	}
	for slot := 0; slot < l.k; slot++ {
		if r.required[slot] {
			copy(r.buf[slot*r.cell:], r.shards[slot])
		}
	}
	return nil
}
