package erasure_test

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"testing"

	"github.com/fil-forge/libforge/erasure"
	"github.com/stretchr/testify/require"
)

// rowReaders returns a reader of each slot's row range for the rows that
// hold the range.
func rowReaders(t *testing.T, l erasure.Layout, pieces [][]byte, offset, length uint64, slots []int) map[int]*bytes.Reader {
	t.Helper()
	first, last, err := l.RowsOf(offset, length)
	require.NoError(t, err)
	readers := map[int]*bytes.Reader{}
	for _, slot := range slots {
		rr, err := l.RowRange(slot, first, last)
		require.NoError(t, err)
		readers[slot] = bytes.NewReader(pieces[slot][rr.Offset : rr.Offset+rr.Length])
	}
	return readers
}

func asReaders(m map[int]*bytes.Reader) map[int]io.Reader {
	out := map[int]io.Reader{}
	for slot, r := range m {
		out[slot] = r
	}
	return out
}

// Any k pieces read any range, whichever data pieces are missing.
func TestDegradedRangeRead(t *testing.T) {
	for _, s := range shapes {
		t.Run(s.String(), func(t *testing.T) {
			l := layoutOf(t, s)
			chunk := chunkOf(int(s.size), 20)
			pieces := encode(t, l, chunk)

			rng := rand.New(rand.NewSource(21))
			for round := 0; round < 200; round++ {
				off := uint64(rng.Int63n(int64(s.size)))
				length := uint64(rng.Int63n(int64(s.size-off))) + 1
				if round == 0 {
					off, length = 0, s.size
				}
				slots := rng.Perm(l.Slots())[:s.k]
				rows := rowReaders(t, l, pieces, off, length, slots)

				r, err := l.NewDegradedRangeReader(off, length, asReaders(rows))
				require.NoError(t, err)
				if round%2 == 1 {
					r = iotestOneByte(r)
				}
				got, err := io.ReadAll(r)
				require.NoError(t, err)
				require.True(t, bytes.Equal(chunk[off:off+length], got), "range %d+%d from slots %v", off, length, slots)
			}
		})
	}
}

// Given more than k pieces, the reader uses the k lowest slots and no others.
func TestDegradedRangeReadUsesOnlyKPieces(t *testing.T) {
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})
	chunk := chunkOf(38, 22)
	pieces := encode(t, l, chunk)

	rows := rowReaders(t, l, pieces, 0, 38, []int{1, 2, 3, 4, 5})
	r, err := l.NewDegradedRangeReader(0, 38, asReaders(rows))
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, chunk, got)
	for _, slot := range []int{1, 2, 3, 4} {
		require.Zero(t, rows[slot].Len(), "slot %d is read to the end", slot)
	}
	require.Equal(t, len(pieces[5]), rows[5].Len(), "slot 5 is left unread")
}

func TestDegradedRangeReadRejectsBadInput(t *testing.T) {
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})
	pieces := encode(t, l, chunkOf(38, 23))

	// Too few pieces.
	_, err := l.NewDegradedRangeReader(0, 38, asReaders(rowReaders(t, l, pieces, 0, 38, []int{1, 2, 3})))
	require.Error(t, err)
	// A slot and a range out of bounds.
	rows := asReaders(rowReaders(t, l, pieces, 0, 38, []int{1, 2, 3, 4}))
	rows[6] = bytes.NewReader(nil)
	_, err = l.NewDegradedRangeReader(0, 38, rows)
	require.Error(t, err)
	_, err = l.NewDegradedRangeReader(30, 9, asReaders(rowReaders(t, l, pieces, 0, 38, []int{1, 2, 3, 4})))
	require.Error(t, err)

	// An empty range reads as nothing and needs no pieces.
	r, err := l.NewDegradedRangeReader(5, 0, nil)
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Empty(t, got)
}

// A failure to read or write a piece names its slot and wraps the cause.
func TestSlotError(t *testing.T) {
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})
	chunk := chunkOf(38, 24)
	pieces := encode(t, l, chunk)
	boom := errors.New("boom")
	requireSlot := func(err error, slot int) {
		t.Helper()
		var se *erasure.SlotError
		require.ErrorAs(t, err, &se)
		require.Equal(t, slot, se.Slot)
		require.ErrorIs(t, err, boom)
	}
	failing := func(b []byte) io.Reader { return &errWithLastBytes{r: bytes.NewReader(b), err: boom} }

	// Encode: a writer fails.
	ws := make([]io.Writer, l.Slots())
	for i := range ws {
		ws[i] = io.Discard
	}
	ws[3] = failWriter{boom}
	requireSlot(l.Encode(bytes.NewReader(chunk), ws), 3)

	// A range read: a data piece fails.
	readers := []io.Reader{bytes.NewReader(pieces[0]), failing(pieces[1]), bytes.NewReader(pieces[2]), bytes.NewReader(pieces[3])}
	r, err := l.NewRangeReader(0, 38, readers)
	require.NoError(t, err)
	_, err = io.ReadAll(r)
	requireSlot(err, 1)

	// Rebuild: a reader fails, and a writer fails.
	have := func() map[int]io.Reader {
		return asReaders(rowReaders(t, l, pieces, 0, 38, []int{1, 2, 3, 4}))
	}
	h := have()
	h[4] = failing(pieces[4])
	requireSlot(l.Rebuild(0, l.Rows()-1, h, map[int]io.Writer{0: io.Discard}), 4)
	requireSlot(l.Rebuild(0, l.Rows()-1, have(), map[int]io.Writer{0: failWriter{boom}}), 0)

	// A degraded range read: a piece fails, and the error stays.
	h = have()
	h[2] = failing(pieces[2])
	r, err = l.NewDegradedRangeReader(0, 38, h)
	require.NoError(t, err)
	_, err = io.ReadAll(r)
	requireSlot(err, 2)
	_, err = r.Read(make([]byte, 1))
	requireSlot(err, 2)

	// A piece that ends early.
	h = have()
	h[3] = bytes.NewReader(pieces[3][:5])
	r, err = l.NewDegradedRangeReader(0, 38, h)
	require.NoError(t, err)
	_, err = io.ReadAll(r)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	var se *erasure.SlotError
	require.ErrorAs(t, err, &se)
	require.Equal(t, 3, se.Slot)
}

// When Rebuild feeds a range reader through a pipe and one of its pieces
// fails, the error names that piece.
func TestSlotErrorThroughAPipe(t *testing.T) {
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})
	pieces := encode(t, l, chunkOf(38, 25))
	boom := errors.New("boom")

	have := asReaders(rowReaders(t, l, pieces, 0, 38, []int{1, 2, 3, 4}))
	have[4] = &errWithLastBytes{r: bytes.NewReader(pieces[4]), err: boom}
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(l.Rebuild(0, l.Rows()-1, have, map[int]io.Writer{0: pw}))
	}()
	readers := []io.Reader{pr, bytes.NewReader(pieces[1]), bytes.NewReader(pieces[2]), bytes.NewReader(pieces[3])}
	r, err := l.NewRangeReader(0, 38, readers)
	require.NoError(t, err)
	_, err = io.ReadAll(r)
	var se *erasure.SlotError
	require.ErrorAs(t, err, &se)
	require.Equal(t, 4, se.Slot)
	require.ErrorIs(t, err, boom)
}

// An error that wraps the end of a reader is a failure. A slot error that
// does so keeps its slot, whether it comes before the bytes wanted or with
// the last of them.
func TestSlotErrorWrappingEOF(t *testing.T) {
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})
	pieces := encode(t, l, chunkOf(38, 27))
	inner := &erasure.SlotError{Slot: 5, Err: io.EOF}
	requireInner := func(err error) {
		t.Helper()
		var se *erasure.SlotError
		require.ErrorAs(t, err, &se)
		require.Same(t, inner, se)
	}
	// early fails before its last byte, late with it.
	early := func(b []byte) io.Reader { return io.MultiReader(bytes.NewReader(b[:len(b)-1]), errReader{inner}) }
	late := func(b []byte) io.Reader { return &errWithLastBytes{r: bytes.NewReader(b), err: inner} }

	for name, failing := range map[string]func([]byte) io.Reader{"early": early, "late": late} {
		t.Run(name, func(t *testing.T) {
			have := asReaders(rowReaders(t, l, pieces, 0, 38, []int{1, 2, 3, 4}))
			have[2] = failing(pieces[2])
			requireInner(l.Rebuild(0, l.Rows()-1, have, map[int]io.Writer{0: io.Discard}))

			rows := asReaders(rowReaders(t, l, pieces, 0, 38, []int{1, 2, 3, 4}))
			rows[2] = failing(pieces[2])
			r, err := l.NewDegradedRangeReader(0, 38, rows)
			require.NoError(t, err)
			_, err = io.ReadAll(r)
			requireInner(err)

			readers := []io.Reader{bytes.NewReader(pieces[0]), bytes.NewReader(pieces[1]), failing(pieces[2]), bytes.NewReader(pieces[3])}
			r, err = l.NewRangeReader(0, 38, readers)
			require.NoError(t, err)
			_, err = io.ReadAll(r)
			requireInner(err)
		})
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// A slot given with no reader is an error once its bytes are needed, and is
// fine when its row range is empty.
func TestNilReaders(t *testing.T) {
	// The last row holds one byte, in data piece 0.
	l := layoutOf(t, shape{size: 33, k: 4, m: 2, cell: 4})
	chunk := chunkOf(33, 26)
	pieces := encode(t, l, chunk)
	requireSlot := func(err error, slot int) {
		t.Helper()
		var se *erasure.SlotError
		require.ErrorAs(t, err, &se)
		require.Equal(t, slot, se.Slot)
	}

	rows := asReaders(rowReaders(t, l, pieces, 0, 33, []int{0, 1, 3, 4}))
	rows[1] = nil
	r, err := l.NewDegradedRangeReader(0, 33, rows)
	require.NoError(t, err)
	_, err = io.ReadAll(r)
	requireSlot(err, 1)

	have := asReaders(rowReaders(t, l, pieces, 0, 33, []int{0, 1, 3, 4}))
	have[3] = nil
	requireSlot(l.Rebuild(0, l.Rows()-1, have, map[int]io.Writer{2: io.Discard}), 3)

	readers := []io.Reader{bytes.NewReader(pieces[0]), bytes.NewReader(pieces[1]), nil, bytes.NewReader(pieces[3])}
	r, err = l.NewRangeReader(0, 33, readers)
	require.NoError(t, err)
	_, err = io.ReadAll(r)
	requireSlot(err, 2)

	// Only the last row is read: data pieces 1 and 3 have no bytes in it.
	rows = asReaders(rowReaders(t, l, pieces, 32, 1, []int{0, 4}))
	rows[1], rows[3] = nil, nil
	r, err = l.NewDegradedRangeReader(32, 1, rows)
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, chunk[32:], got)
}

// A range in rows too long to hold in memory is refused before any buffer is
// made.
func TestDegradedRangeReadRowsTooLargeForMemory(t *testing.T) {
	l := layoutOf(t, shape{size: 1<<63 + 1, k: 2, m: 1, cell: 1 << 62})
	rows := map[int]io.Reader{1: bytes.NewReader(nil), 2: bytes.NewReader(nil)}
	_, err := l.NewDegradedRangeReader(0, 10, rows)
	require.Error(t, err)
}
