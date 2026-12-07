package erasure

import (
	"errors"
	"fmt"
	"io"
	"math"
	"slices"

	"github.com/klauspost/reedsolomon"
)

// SlotError is a failure to read or write the piece in one slot. A reader or
// writer of this package returns it, wrapping the error the piece's own
// reader or writer gave, so a caller can tell which piece failed and carry on
// without it.
//
// An error that already holds a SlotError is passed on as it is. When
// [Layout.Rebuild] feeds a range reader through a pipe and one of its pieces
// fails, the error names the piece that failed, whichever slot the range
// reader was reading.
type SlotError struct {
	Slot int
	Err  error
}

func (e *SlotError) Error() string { return fmt.Sprintf("erasure: slot %d: %v", e.Slot, e.Err) }

func (e *SlotError) Unwrap() error { return e.Err }

// slotError returns err as a failure of the piece in slot, unless err already
// names the slot that failed.
func slotError(slot int, err error) error {
	var se *SlotError
	if errors.As(err, &se) {
		return err
	}
	return &SlotError{Slot: slot, Err: err}
}

// atEnd reports whether err is a reader's plain end, [io.EOF] itself. An
// error that wraps io.EOF is a failure like any other: a [SlotError] from a
// rebuild that ran out of a piece must reach the caller as it is.
func atEnd(err error) bool {
	return err == io.EOF
}

var errNoReader = errors.New("no reader")

// bufLen returns the length of a buffer of cells cells of cell bytes each, or
// an error when that is more than a slice can hold.
func bufLen(cells int, cell uint64) (int, error) {
	if cell > uint64(math.MaxInt)/uint64(cells) {
		return 0, fmt.Errorf("erasure: a row of %d cells of %d bytes is too large to hold in memory", cells, cell)
	}
	return cells * int(cell), nil
}

// readFull fills buf from r. Unlike [io.ReadFull] it keeps an error that
// arrives with the last bytes, as a reader that checks a digest may give one.
// A reader that ends before buf is full gives [io.ErrUnexpectedEOF]. A nil
// reader is an error unless buf is empty.
func readFull(r io.Reader, buf []byte) error {
	if r == nil && len(buf) > 0 {
		return errNoReader
	}
	for n := 0; n < len(buf); {
		m, err := r.Read(buf[n:])
		n += m
		switch {
		case err == nil:
		case !atEnd(err):
			return err
		case n < len(buf):
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

// coder returns the Reed-Solomon coder for the layout's k and m, in the
// library's default configuration, which is the code the package defines.
func (l Layout) coder() (reedsolomon.Encoder, error) {
	enc, err := reedsolomon.New(l.k, l.m)
	if err != nil {
		return nil, fmt.Errorf("erasure: making a %d+%d coder: %w", l.k, l.m, err)
	}
	return enc, nil
}

// Encode reads the stripe chunk from src and writes each piece to the writer
// in its slot. It reads one row at a time, so it holds one row of k + m cells
// in memory, and every piece grows together. A slow writer slows them all.
//
// It fails if pieces does not hold one writer for each slot, if src ends
// before the chunk's length, or if src holds more.
func (l Layout) Encode(src io.Reader, pieces []io.Writer) error {
	if len(pieces) != l.Slots() {
		return fmt.Errorf("erasure: %d writers for %d slots", len(pieces), l.Slots())
	}
	enc, err := l.coder()
	if err != nil {
		return err
	}
	// The first row has the longest cells.
	cellLen := l.cellLen(l.k, l.rowBytes(0))
	if _, err := bufLen(l.Slots(), cellLen); err != nil {
		return err
	}
	cell := int(cellLen)
	data := make([]byte, l.k*cell)
	parity := make([]byte, l.m*cell)
	shards := make([][]byte, l.Slots())

	for row := uint64(0); row < l.Rows(); row++ {
		n := l.rowBytes(row)
		if err := readFull(src, data[:n]); err != nil {
			return fmt.Errorf("erasure: reading row %d of the stripe chunk: %w", row, err)
		}
		// Bytes past the end of the chunk count as zeros.
		clear(data[n:])
		// Every cell of a row is coded at the length of its parity cell.
		plen := int(l.cellLen(l.k, n))
		for i := 0; i < l.k; i++ {
			shards[i] = data[i*cell : i*cell+plen]
		}
		for i := 0; i < l.m; i++ {
			shards[l.k+i] = parity[i*cell : i*cell+plen]
		}
		if err := enc.Encode(shards); err != nil {
			return fmt.Errorf("erasure: coding row %d: %w", row, err)
		}
		for slot, w := range pieces {
			// A data piece may have no bytes in a short last row. Nothing is
			// written for it: its writer has had the whole piece already.
			real := l.cellLen(slot, n)
			if real == 0 {
				continue
			}
			if _, err := w.Write(shards[slot][:real]); err != nil {
				return slotError(slot, fmt.Errorf("writing: %w", err))
			}
		}
	}

	var extra [1]byte
	switch n, err := io.ReadFull(src, extra[:]); {
	case n > 0:
		return fmt.Errorf("erasure: stripe chunk is longer than %d bytes", l.size)
	case !atEnd(err):
		return fmt.Errorf("erasure: reading the end of the stripe chunk: %w", err)
	}
	return nil
}

// NewRangeReader returns a reader of the length bytes at offset in the stripe
// chunk, put together from the data pieces. Each reader in pieces holds the
// bytes of its slot's range from [Layout.DataRanges] for the same offset and
// length, and is read in order as the layout deals the cells. A slot with an
// empty range is never read, and its reader may be nil.
func (l Layout) NewRangeReader(offset, length uint64, pieces []io.Reader) (io.Reader, error) {
	if err := l.checkRange(offset, length); err != nil {
		return nil, err
	}
	if len(pieces) != l.k {
		return nil, fmt.Errorf("erasure: %d readers for %d data pieces", len(pieces), l.k)
	}
	return &rangeReader{l: l, pos: offset, end: offset + length, pieces: pieces}, nil
}

type rangeReader struct {
	l        Layout
	pos, end uint64
	pieces   []io.Reader
}

func (r *rangeReader) Read(p []byte) (int, error) {
	if r.pos == r.end {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	inRow := r.pos % r.l.rowSize()
	slot := int(inRow / r.l.cell)
	// Stay inside the cell and the range.
	want := min(r.l.cell-inRow%r.l.cell, r.end-r.pos, uint64(len(p)))
	src := r.pieces[slot]
	if src == nil {
		return 0, fmt.Errorf("erasure: no reader for slot %d", slot)
	}
	n, err := src.Read(p[:want])
	r.pos += uint64(n)
	if err != nil && (!atEnd(err) || n == 0) {
		if atEnd(err) {
			err = io.ErrUnexpectedEOF
		}
		return n, slotError(slot, fmt.Errorf("reading: %w", err))
	}
	return n, nil
}

// Rebuild makes the cells of the pieces in want for the rows from first to
// last, from the same rows of other pieces. It serves a read with a data
// piece missing, where want is the missing piece and the rows are those the
// read covers, and repair, where the rows are the whole stripe.
//
// have maps a slot to a reader of that piece's [Layout.RowRange] for the
// rows, and needs at least k slots. Given more, Rebuild reads the k lowest
// slots and leaves the rest unread. want maps a slot to the writer that
// receives its row range. A slot cannot be in both. Rebuild holds one row in
// memory at a time, and writes each row's cells in slot order, as
// [Layout.Encode] does, so the writers may be pipes read in that order.
//
// The pieces in have are trusted: a wrong byte in one gives wrong bytes out,
// with no error. Check whole pieces against their digests first, or check
// what comes out.
func (l Layout) Rebuild(first, last uint64, have map[int]io.Reader, want map[int]io.Writer) error {
	if first > last || last >= l.Rows() {
		return fmt.Errorf("erasure: rows %d to %d are outside a stripe of %d rows", first, last, l.Rows())
	}
	if len(have) < l.k {
		return fmt.Errorf("erasure: rebuilding needs %d pieces, have %d", l.k, len(have))
	}
	for slot := range have {
		if slot < 0 || slot >= l.Slots() {
			return fmt.Errorf("erasure: slot %d out of range for %d slots", slot, l.Slots())
		}
	}
	required := make([]bool, l.Slots())
	for slot := range want {
		if slot < 0 || slot >= l.Slots() {
			return fmt.Errorf("erasure: slot %d out of range for %d slots", slot, l.Slots())
		}
		if _, ok := have[slot]; ok {
			return fmt.Errorf("erasure: slot %d is both given and wanted", slot)
		}
		required[slot] = true
	}
	// k pieces are enough, so only the k lowest slots are read: data pieces
	// before parity, which leaves the least to compute.
	sources := make([]int, 0, len(have))
	for slot := range have {
		sources = append(sources, slot)
	}
	slices.Sort(sources)
	sources = sources[:l.k]
	targets := make([]int, 0, len(want))
	for slot := range want {
		targets = append(targets, slot)
	}
	slices.Sort(targets)

	enc, err := l.coder()
	if err != nil {
		return err
	}
	// One cell for each piece read and each piece made, reused for every row.
	// The first of the rows has the longest cells.
	cellLen := l.cellLen(l.k, l.rowBytes(first))
	bufSize, err := bufLen(len(sources)+len(want), cellLen)
	if err != nil {
		return err
	}
	cell := int(cellLen)
	buf := make([]byte, bufSize)
	shards := make([][]byte, l.Slots())

	for row := first; row <= last; row++ {
		n := l.rowBytes(row)
		plen := int(l.cellLen(l.k, n))
		clear(shards)
		next := 0
		for _, slot := range sources {
			src := have[slot]
			shard := buf[next*cell : next*cell+plen]
			next++
			real := l.cellLen(slot, n)
			if err := readFull(src, shard[:real]); err != nil {
				return slotError(slot, fmt.Errorf("reading row %d: %w", row, err))
			}
			// A short data cell is coded with zeros after its last byte.
			clear(shard[real:])
			shards[slot] = shard
		}
		for _, slot := range targets {
			// An empty shard with room to grow is rebuilt in place.
			shards[slot] = buf[next*cell : next*cell : next*cell+plen]
			next++
		}
		if err := enc.ReconstructSome(shards, required); err != nil {
			return fmt.Errorf("erasure: rebuilding row %d: %w", row, err)
		}
		for _, slot := range targets {
			real := l.cellLen(slot, n)
			if real == 0 {
				continue
			}
			if _, err := want[slot].Write(shards[slot][:real]); err != nil {
				return slotError(slot, fmt.Errorf("writing: %w", err))
			}
		}
	}
	return nil
}
