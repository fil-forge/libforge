package erasure_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"testing"

	"github.com/fil-forge/libforge/erasure"
	"github.com/stretchr/testify/require"
)

func chunkOf(size int, seed int64) []byte {
	b := make([]byte, size)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

// encode codes chunk with the layout and returns the pieces in slot order.
func encode(t *testing.T, l erasure.Layout, chunk []byte) [][]byte {
	t.Helper()
	bufs := make([]bytes.Buffer, l.Slots())
	writers := make([]io.Writer, l.Slots())
	for i := range bufs {
		writers[i] = &bufs[i]
	}
	require.NoError(t, l.Encode(bytes.NewReader(chunk), writers))
	pieces := make([][]byte, l.Slots())
	for i := range bufs {
		pieces[i] = bufs[i].Bytes()
		require.Len(t, pieces[i], int(l.PieceSize(i)), "slot %d", i)
	}
	return pieces
}

type shape struct{ size, k, m, cell uint64 }

func (s shape) String() string {
	return fmt.Sprintf("%d bytes rs %d+%d cell %d", s.size, s.k, s.m, s.cell)
}

// shapes covers a single row, full rows, and short last rows that end inside
// a cell, on a cell boundary and before some data pieces get a byte.
var shapes = []shape{
	{size: 32, k: 8, m: 4, cell: 4},
	{size: 50, k: 8, m: 4, cell: 7},
	{size: 1, k: 1, m: 1, cell: 1},
	{size: 10, k: 1, m: 2, cell: 4},
	{size: 38, k: 4, m: 2, cell: 4},
	{size: 40, k: 4, m: 2, cell: 4},
	{size: 33, k: 4, m: 2, cell: 4},
	{size: 48, k: 4, m: 2, cell: 4},
	{size: 1000, k: 2, m: 1, cell: 64},
	{size: 4097, k: 8, m: 4, cell: 128},
	{size: 300, k: 3, m: 3, cell: 100},
	{size: 7, k: 1, m: 1, cell: 8},
}

func layoutOf(t *testing.T, s shape) erasure.Layout {
	t.Helper()
	l, err := erasure.NewLayout(s.size, s.k, s.m, s.cell)
	require.NoError(t, err)
	return l
}

// The vector in the erasure coding RFC: an implementation of the scheme must
// reproduce these parity pieces.
func TestEncodeReproducesTheRFCVector(t *testing.T) {
	chunk := make([]byte, 32)
	for i := range chunk {
		chunk[i] = byte(i + 1)
	}
	l := layoutOf(t, shape{size: 32, k: 8, m: 4, cell: 4})
	pieces := encode(t, l, chunk)

	for i := 0; i < 8; i++ {
		require.Equal(t, chunk[i*4:i*4+4], pieces[i], "data piece %d", i)
	}
	for i, want := range []string{"21222399", "2526272a", "292a2bd7", "2d2e2f8e"} {
		require.Equal(t, want, hex.EncodeToString(pieces[8+i]), "parity piece %d", i)
	}
}

func TestCellSize(t *testing.T) {
	const mib = 1 << 20
	require.Equal(t, uint64(mib), erasure.CellSize(8*266305536, 8, erasure.DefaultCellCap))
	require.Equal(t, uint64(mib), erasure.CellSize(8*mib, 8, mib))
	require.Equal(t, uint64(mib), erasure.CellSize(8*mib-1, 8, mib))
	require.Equal(t, uint64(mib-1), erasure.CellSize(8*mib-8, 8, mib))
	require.Equal(t, uint64(7), erasure.CellSize(50, 8, mib))
	require.Equal(t, uint64(1), erasure.CellSize(1, 8, mib))
	require.Equal(t, uint64(0), erasure.CellSize(10, 0, mib))
}

func TestNewLayoutRejectsInvalidInput(t *testing.T) {
	for name, tc := range map[string]struct {
		s    shape
		want error
	}{
		"k is 0":            {shape{size: 10, k: 0, m: 1, cell: 1}, erasure.ErrInvalidScheme},
		"m is 0":            {shape{size: 10, k: 1, m: 0, cell: 1}, erasure.ErrInvalidScheme},
		"too many slots":    {shape{size: 1000, k: 200, m: 57, cell: 1}, erasure.ErrInvalidScheme},
		"huge k":            {shape{size: 1000, k: 1 << 63, m: 1 << 63, cell: 1}, erasure.ErrInvalidScheme},
		"cell is 0":         {shape{size: 10, k: 2, m: 1, cell: 0}, erasure.ErrInvalidScheme},
		"row too long":      {shape{size: math.MaxUint64, k: 2, m: 1, cell: 1 << 63}, erasure.ErrInvalidScheme},
		"empty":             {shape{size: 0, k: 2, m: 1, cell: 1}, erasure.ErrInvalidSize},
		"9 bytes for 8":     {shape{size: 9, k: 8, m: 4, cell: 2}, erasure.ErrInvalidSize},
		"49 bytes for 8":    {shape{size: 49, k: 8, m: 4, cell: 7}, erasure.ErrInvalidSize},
		"7 bytes for 8":     {shape{size: 7, k: 8, m: 4, cell: 1}, erasure.ErrInvalidSize},
		"cell past the end": {shape{size: 10, k: 2, m: 1, cell: 1 << 62}, erasure.ErrInvalidSize},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := erasure.NewLayout(tc.s.size, tc.s.k, tc.s.m, tc.s.cell)
			require.ErrorIs(t, err, tc.want)
		})
	}

	// 256 slots is the limit, and 43 bytes fill all eight data pieces.
	_, err := erasure.NewLayout(1000, 200, 56, 1)
	require.NoError(t, err)
	_, err = erasure.NewLayout(43, 8, 4, 6)
	require.NoError(t, err)
}

// Piece lengths follow the RFC's formulas: with R full rows and r bytes in
// the last row, data piece i holds R × c + min(c, max(0, r − i × c)) bytes
// and every parity piece R × c + min(c, r).
func TestPieceSizes(t *testing.T) {
	for _, s := range shapes {
		t.Run(s.String(), func(t *testing.T) {
			l := layoutOf(t, s)
			full, rem := s.size/(s.k*s.cell), s.size%(s.k*s.cell)
			var total uint64
			for i := uint64(0); i < s.k; i++ {
				want := full * s.cell
				if rem > i*s.cell {
					want += min(s.cell, rem-i*s.cell)
				}
				require.Equal(t, want, l.PieceSize(int(i)), "data piece %d", i)
				require.NotZero(t, want)
				total += want
			}
			require.Equal(t, s.size, total)
			for i := s.k; i < s.k+s.m; i++ {
				require.Equal(t, full*s.cell+min(s.cell, rem), l.PieceSize(int(i)), "parity piece %d", i)
			}
		})
	}

	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})
	require.Equal(t, uint64(3), l.Rows())
	require.Equal(t, 6, l.Slots())
	require.Equal(t, 4, l.K())
	require.Equal(t, 2, l.M())
	require.Equal(t, uint64(38), l.Size())
	require.Equal(t, uint64(4), l.CellSize())
	require.Panics(t, func() { l.PieceSize(6) })
}

// Every range of the chunk reads back from the ranges DataRanges names, and
// the ranges hold exactly the range's bytes.
func TestRangeRead(t *testing.T) {
	for _, s := range shapes {
		t.Run(s.String(), func(t *testing.T) {
			l := layoutOf(t, s)
			chunk := chunkOf(int(s.size), 1)
			pieces := encode(t, l, chunk)

			rng := rand.New(rand.NewSource(2))
			ranges := [][2]uint64{{0, s.size}, {0, 0}, {s.size, 0}, {s.size - 1, 1}, {0, 1}}
			for i := 0; i < 200; i++ {
				off := uint64(rng.Int63n(int64(s.size)))
				ranges = append(ranges, [2]uint64{off, uint64(rng.Int63n(int64(s.size-off) + 1))})
			}
			for _, r := range ranges {
				off, length := r[0], r[1]
				dr, err := l.DataRanges(off, length)
				require.NoError(t, err)
				require.Len(t, dr, int(s.k))

				var total uint64
				readers := make([]io.Reader, s.k)
				for i, pr := range dr {
					total += pr.Length
					if pr.Length > 0 {
						// One byte at a time, to show short reads are handled.
						readers[i] = iotestOneByte(bytes.NewReader(pieces[i][pr.Offset : pr.Offset+pr.Length]))
					}
				}
				require.Equal(t, length, total)

				rd, err := l.NewRangeReader(off, length, readers)
				require.NoError(t, err)
				got, err := io.ReadAll(rd)
				require.NoError(t, err)
				require.Equal(t, chunk[off:off+length], got, "range %d+%d", off, length)
			}
		})
	}
}

type oneByteReader struct{ r io.Reader }

func (o oneByteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return o.r.Read(p[:1])
}

func iotestOneByte(r io.Reader) io.Reader { return oneByteReader{r} }

func TestRangeReadRejectsBadInput(t *testing.T) {
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})

	_, err := l.DataRanges(30, 9)
	require.Error(t, err)
	_, err = l.DataRanges(39, 0)
	require.Error(t, err)
	_, err = l.DataRanges(1, ^uint64(0))
	require.Error(t, err)
	_, err = l.NewRangeReader(0, 38, make([]io.Reader, 3))
	require.Error(t, err)

	// A piece that ends early is an error, and so is a missing reader.
	readers := []io.Reader{bytes.NewReader(nil), nil, nil, nil}
	rd, err := l.NewRangeReader(0, 8, readers)
	require.NoError(t, err)
	_, err = io.ReadAll(rd)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)

	rd, err = l.NewRangeReader(4, 4, make([]io.Reader, 4))
	require.NoError(t, err)
	_, err = io.ReadAll(rd)
	require.Error(t, err)
}

func TestRows(t *testing.T) {
	// Rows of 16 bytes: two full rows, then 6 bytes.
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})

	first, last, err := l.RowsOf(0, 38)
	require.NoError(t, err)
	require.Equal(t, [2]uint64{0, 2}, [2]uint64{first, last})
	first, last, err = l.RowsOf(15, 2)
	require.NoError(t, err)
	require.Equal(t, [2]uint64{0, 1}, [2]uint64{first, last})
	first, last, err = l.RowsOf(16, 16)
	require.NoError(t, err)
	require.Equal(t, [2]uint64{1, 1}, [2]uint64{first, last})
	_, _, err = l.RowsOf(3, 0)
	require.Error(t, err)
	_, _, err = l.RowsOf(30, 9)
	require.Error(t, err)

	for _, tc := range []struct {
		slot        int
		first, last uint64
		want        erasure.Range
	}{
		{slot: 0, first: 0, last: 2, want: erasure.Range{Offset: 0, Length: 12}},
		{slot: 1, first: 0, last: 2, want: erasure.Range{Offset: 0, Length: 10}},
		{slot: 2, first: 0, last: 2, want: erasure.Range{Offset: 0, Length: 8}},
		{slot: 1, first: 2, last: 2, want: erasure.Range{Offset: 8, Length: 2}},
		{slot: 3, first: 2, last: 2, want: erasure.Range{Offset: 8, Length: 0}},
		{slot: 4, first: 2, last: 2, want: erasure.Range{Offset: 8, Length: 4}},
		{slot: 5, first: 1, last: 1, want: erasure.Range{Offset: 4, Length: 4}},
	} {
		got, err := l.RowRange(tc.slot, tc.first, tc.last)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "slot %d rows %d-%d", tc.slot, tc.first, tc.last)
	}
	_, err = l.RowRange(0, 2, 3)
	require.Error(t, err)
	_, err = l.RowRange(0, 2, 1)
	require.Error(t, err)
}

// Any m pieces can be lost: each is rebuilt byte for byte from the rest.
func TestRebuildEveryPiece(t *testing.T) {
	for _, s := range shapes {
		t.Run(s.String(), func(t *testing.T) {
			l := layoutOf(t, s)
			pieces := encode(t, l, chunkOf(int(s.size), 3))
			last := l.Rows() - 1

			rng := rand.New(rand.NewSource(4))
			for round := 0; round < 20; round++ {
				lost := rng.Perm(l.Slots())[:s.m]
				isLost := map[int]bool{}
				out := map[int]*bytes.Buffer{}
				want := map[int]io.Writer{}
				for _, slot := range lost {
					isLost[slot] = true
					out[slot] = &bytes.Buffer{}
					want[slot] = out[slot]
				}
				have := map[int]io.Reader{}
				for slot := range pieces {
					if !isLost[slot] {
						have[slot] = bytes.NewReader(pieces[slot])
					}
				}
				require.NoError(t, l.Rebuild(0, last, have, want))
				for _, slot := range lost {
					require.Equal(t, pieces[slot], out[slot].Bytes(), "slot %d", slot)
				}
			}
		})
	}
}

// A parity piece is rebuilt while a data piece is missing and not asked for.
func TestRebuildParityWithADataPieceMissing(t *testing.T) {
	for _, s := range shapes {
		t.Run(s.String(), func(t *testing.T) {
			l := layoutOf(t, s)
			pieces := encode(t, l, chunkOf(int(s.size), 10))
			if s.m < 2 {
				t.Skip("needs a second parity piece to rebuild from")
			}
			// Data piece 0 and the last parity piece are gone. Only the
			// parity piece is wanted.
			parity := l.Slots() - 1
			have := map[int]io.Reader{}
			for slot := 1; slot < parity; slot++ {
				have[slot] = bytes.NewReader(pieces[slot])
			}
			var out bytes.Buffer
			require.NoError(t, l.Rebuild(0, l.Rows()-1, have, map[int]io.Writer{parity: &out}))
			require.Equal(t, pieces[parity], out.Bytes())
		})
	}
}

// Given more than k pieces, Rebuild reads the k lowest slots and no others.
func TestRebuildReadsOnlyKPieces(t *testing.T) {
	for _, s := range shapes {
		t.Run(s.String(), func(t *testing.T) {
			l := layoutOf(t, s)
			pieces := encode(t, l, chunkOf(int(s.size), 11))
			if s.m < 2 {
				t.Skip("needs a spare piece beyond the k read")
			}
			// Every piece but data piece 0 is given: k + m - 1 of them.
			have := map[int]io.Reader{}
			readers := map[int]*bytes.Reader{}
			for slot := 1; slot < l.Slots(); slot++ {
				readers[slot] = bytes.NewReader(pieces[slot])
				have[slot] = readers[slot]
			}
			var out bytes.Buffer
			require.NoError(t, l.Rebuild(0, l.Rows()-1, have, map[int]io.Writer{0: &out}))
			require.Equal(t, pieces[0], out.Bytes())
			for slot, r := range readers {
				if slot <= int(s.k) {
					require.Zero(t, r.Len(), "slot %d is read to the end", slot)
				} else {
					require.Equal(t, len(pieces[slot]), r.Len(), "slot %d is left unread", slot)
				}
			}
		})
	}
}

// A data piece with no bytes in a short last row gets no write for that row,
// so a writer that has been closed after its last byte is left alone.
func TestNoEmptyWrites(t *testing.T) {
	// The last row holds one byte, in data piece 0.
	l := layoutOf(t, shape{size: 33, k: 4, m: 2, cell: 4})
	chunk := chunkOf(33, 12)
	bufs := make([]bytes.Buffer, l.Slots())
	writers := make([]io.Writer, l.Slots())
	for i := range bufs {
		writers[i] = noEmptyWrites{&bufs[i]}
	}
	require.NoError(t, l.Encode(bytes.NewReader(chunk), writers))

	have := map[int]io.Reader{}
	for _, slot := range []int{0, 2, 4, 5} {
		have[slot] = bytes.NewReader(bufs[slot].Bytes())
	}
	var one, three bytes.Buffer
	want := map[int]io.Writer{1: noEmptyWrites{&one}, 3: noEmptyWrites{&three}}
	require.NoError(t, l.Rebuild(0, l.Rows()-1, have, want))
	require.Equal(t, bufs[1].Bytes(), one.Bytes())
	require.Equal(t, bufs[3].Bytes(), three.Bytes())
}

// Rebuild writes a row's cells in slot order, so a range reader can take
// rebuilt data pieces straight from pipes.
func TestRebuildFeedsARangeReaderThroughPipes(t *testing.T) {
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})
	chunk := chunkOf(38, 13)
	pieces := encode(t, l, chunk)

	// Data pieces 0 and 1 are missing, and the read is of the whole chunk.
	for round := 0; round < 20; round++ {
		have := map[int]io.Reader{}
		for _, slot := range []int{2, 3, 4, 5} {
			have[slot] = bytes.NewReader(pieces[slot])
		}
		r0, w0 := io.Pipe()
		r1, w1 := io.Pipe()
		go func() {
			err := l.Rebuild(0, l.Rows()-1, have, map[int]io.Writer{0: w0, 1: w1})
			w0.CloseWithError(err)
			w1.CloseWithError(err)
		}()
		readers := []io.Reader{r0, r1, bytes.NewReader(pieces[2]), bytes.NewReader(pieces[3])}
		r, err := l.NewRangeReader(0, l.Size(), readers)
		require.NoError(t, err)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		require.Equal(t, chunk, got)
	}
}

// A reader that checks a digest may report a mismatch together with its last
// bytes. Encode, Rebuild and a range read all pass the error on.
func TestAnErrorWithTheLastBytesIsReported(t *testing.T) {
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})
	chunk := chunkOf(38, 14)
	pieces := encode(t, l, chunk)
	mismatch := errors.New("digest mismatch")
	failing := func(b []byte) io.Reader { return &errWithLastBytes{r: bytes.NewReader(b), err: mismatch} }

	discard := make([]io.Writer, l.Slots())
	for i := range discard {
		discard[i] = io.Discard
	}
	require.ErrorIs(t, l.Encode(failing(chunk), discard), mismatch)

	have := map[int]io.Reader{}
	for _, slot := range []int{1, 2, 3} {
		have[slot] = bytes.NewReader(pieces[slot])
	}
	have[4] = failing(pieces[4])
	require.ErrorIs(t, l.Rebuild(0, l.Rows()-1, have, map[int]io.Writer{0: io.Discard}), mismatch)

	readers := []io.Reader{bytes.NewReader(pieces[0]), bytes.NewReader(pieces[1]), failing(pieces[2]), bytes.NewReader(pieces[3])}
	r, err := l.NewRangeReader(0, l.Size(), readers)
	require.NoError(t, err)
	_, err = io.ReadAll(r)
	require.ErrorIs(t, err, mismatch)
}

// errWithLastBytes returns err from the read that empties r.
type errWithLastBytes struct {
	r   *bytes.Reader
	err error
}

func (e *errWithLastBytes) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == nil && e.r.Len() == 0 {
		err = e.err
	}
	return n, err
}

type noEmptyWrites struct{ w io.Writer }

func (n noEmptyWrites) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, errors.New("empty write")
	}
	return n.w.Write(p)
}

// A layout whose rows are too long to hold in memory is refused before any
// buffer is made.
func TestRowsTooLargeForMemory(t *testing.T) {
	// Two rows: one of 2^63 bytes and one of a single byte.
	l := layoutOf(t, shape{size: 1<<63 + 1, k: 2, m: 1, cell: 1 << 62})
	discard := []io.Writer{io.Discard, io.Discard, io.Discard}
	require.Error(t, l.Encode(bytes.NewReader(nil), discard))

	have := map[int]io.Reader{1: bytes.NewReader(nil), 2: bytes.NewReader(nil)}
	require.Error(t, l.Rebuild(0, 0, have, map[int]io.Writer{0: io.Discard}))

	l = layoutOf(t, shape{size: 1 << 63, k: 2, m: 1, cell: 1 << 62})
	require.Error(t, l.Encode(bytes.NewReader(nil), discard))
}

// A cell longer than the chunk, which only k = 1 allows, is kept as given, so
// a record made from the layout names the scheme's cell size.
func TestCellSizeIsKeptAsGiven(t *testing.T) {
	l := layoutOf(t, shape{size: 7, k: 1, m: 1, cell: 8})
	require.Equal(t, uint64(8), l.CellSize())
	require.Equal(t, uint64(1), l.Rows())
	require.Equal(t, uint64(7), l.PieceSize(0))
	require.Equal(t, uint64(7), l.PieceSize(1))
}

// A read with a data piece missing rebuilds only the rows the range covers,
// from the row ranges of k other pieces, and reads the range as usual.
func TestRangeReadWithAPieceMissing(t *testing.T) {
	for _, s := range shapes {
		t.Run(s.String(), func(t *testing.T) {
			l := layoutOf(t, s)
			chunk := chunkOf(int(s.size), 5)
			pieces := encode(t, l, chunk)

			rng := rand.New(rand.NewSource(6))
			for round := 0; round < 50; round++ {
				off := uint64(rng.Int63n(int64(s.size)))
				length := uint64(rng.Int63n(int64(s.size-off))) + 1
				missing := rng.Intn(int(s.k))

				first, last, err := l.RowsOf(off, length)
				require.NoError(t, err)

				// k other pieces, parity among them, give the missing rows.
				have := map[int]io.Reader{}
				for slot := l.Slots() - 1; slot >= 0 && len(have) < int(s.k); slot-- {
					if slot == missing {
						continue
					}
					rr, err := l.RowRange(slot, first, last)
					require.NoError(t, err)
					have[slot] = bytes.NewReader(pieces[slot][rr.Offset : rr.Offset+rr.Length])
				}
				var rebuilt bytes.Buffer
				require.NoError(t, l.Rebuild(first, last, have, map[int]io.Writer{missing: &rebuilt}))
				rows, err := l.RowRange(missing, first, last)
				require.NoError(t, err)
				require.True(t, bytes.Equal(pieces[missing][rows.Offset:rows.Offset+rows.Length], rebuilt.Bytes()))

				dr, err := l.DataRanges(off, length)
				require.NoError(t, err)
				readers := make([]io.Reader, s.k)
				for i, pr := range dr {
					if i == missing {
						// The rebuilt rows start at the row range's offset.
						start := pr.Offset - rows.Offset
						readers[i] = bytes.NewReader(rebuilt.Bytes()[start : start+pr.Length])
						continue
					}
					readers[i] = bytes.NewReader(pieces[i][pr.Offset : pr.Offset+pr.Length])
				}
				rd, err := l.NewRangeReader(off, length, readers)
				require.NoError(t, err)
				got, err := io.ReadAll(rd)
				require.NoError(t, err)
				require.Equal(t, chunk[off:off+length], got)
			}
		})
	}
}

func TestRebuildRejectsBadInput(t *testing.T) {
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})
	pieces := encode(t, l, chunkOf(38, 7))
	readers := func(slots ...int) map[int]io.Reader {
		m := map[int]io.Reader{}
		for _, s := range slots {
			m[s] = bytes.NewReader(pieces[s])
		}
		return m
	}
	var out bytes.Buffer

	// Too few pieces.
	require.Error(t, l.Rebuild(0, 2, readers(1, 2, 3), map[int]io.Writer{0: &out}))
	// A slot both given and wanted.
	require.Error(t, l.Rebuild(0, 2, readers(0, 1, 2, 3), map[int]io.Writer{0: &out}))
	// Slots and rows out of range.
	require.Error(t, l.Rebuild(0, 2, readers(1, 2, 3, 4), map[int]io.Writer{6: &out}))
	require.Error(t, l.Rebuild(0, 3, readers(1, 2, 3, 4), map[int]io.Writer{0: &out}))
	require.Error(t, l.Rebuild(2, 1, readers(1, 2, 3, 4), map[int]io.Writer{0: &out}))
	// A piece that ends early.
	short := readers(1, 2, 3, 4)
	short[4] = bytes.NewReader(pieces[4][:5])
	require.ErrorIs(t, l.Rebuild(0, 2, short, map[int]io.Writer{0: &out}), io.ErrUnexpectedEOF)
}

func TestEncodeRejectsBadInput(t *testing.T) {
	l := layoutOf(t, shape{size: 38, k: 4, m: 2, cell: 4})
	discard := func(n int) []io.Writer {
		ws := make([]io.Writer, n)
		for i := range ws {
			ws[i] = io.Discard
		}
		return ws
	}

	require.Error(t, l.Encode(bytes.NewReader(chunkOf(38, 8)), discard(5)))
	require.ErrorIs(t, l.Encode(bytes.NewReader(chunkOf(37, 8)), discard(6)), io.ErrUnexpectedEOF)
	require.ErrorIs(t, l.Encode(bytes.NewReader(nil), discard(6)), io.ErrUnexpectedEOF)
	require.Error(t, l.Encode(bytes.NewReader(chunkOf(39, 8)), discard(6)))

	boom := errors.New("boom")
	ws := discard(6)
	ws[3] = failWriter{boom}
	require.ErrorIs(t, l.Encode(bytes.NewReader(chunkOf(38, 8)), ws), boom)
}

type failWriter struct{ err error }

func (f failWriter) Write([]byte) (int, error) { return 0, f.err }

func BenchmarkEncode(b *testing.B) {
	const size = 64 << 20
	l, err := erasure.NewLayout(size, 8, 4, erasure.DefaultCellCap)
	if err != nil {
		b.Fatal(err)
	}
	chunk := chunkOf(size, 9)
	ws := make([]io.Writer, l.Slots())
	for i := range ws {
		ws[i] = io.Discard
	}
	b.SetBytes(size)
	b.ReportAllocs()
	for b.Loop() {
		if err := l.Encode(bytes.NewReader(chunk), ws); err != nil {
			b.Fatal(err)
		}
	}
}

// The arithmetic holds at the largest sizes a uint64 can name: the end of the
// last row is the end of the chunk, and is never multiplied out.
func TestLayoutAtTheLargestSizes(t *testing.T) {
	const half = uint64(1) << 63

	// Rows of 2 bytes, all full but the last, which holds one byte.
	l := layoutOf(t, shape{size: math.MaxUint64, k: 2, m: 1, cell: 1})
	require.Equal(t, half, l.Rows())
	require.Equal(t, half, l.PieceSize(0))
	require.Equal(t, half-1, l.PieceSize(1))
	require.Equal(t, half, l.PieceSize(2))

	last := l.Rows() - 1
	for slot, want := range []erasure.Range{
		{Offset: 0, Length: half},
		{Offset: 0, Length: half - 1},
		{Offset: 0, Length: half},
	} {
		got, err := l.RowRange(slot, 0, last)
		require.NoError(t, err)
		require.Equal(t, want, got, "slot %d", slot)
	}
	got, err := l.RowRange(1, last, last)
	require.NoError(t, err)
	require.Equal(t, erasure.Range{Offset: half - 1, Length: 0}, got)

	first, lastOf, err := l.RowsOf(0, math.MaxUint64)
	require.NoError(t, err)
	require.Equal(t, [2]uint64{0, last}, [2]uint64{first, lastOf})
	dr, err := l.DataRanges(0, math.MaxUint64)
	require.NoError(t, err)
	require.Equal(t, []erasure.Range{{Offset: 0, Length: half}, {Offset: 0, Length: half - 1}}, dr)

	// One row as long as a uint64 can count.
	l = layoutOf(t, shape{size: math.MaxUint64, k: 3, m: 1, cell: math.MaxUint64 / 3})
	require.Equal(t, uint64(1), l.Rows())
	for slot := 0; slot < 4; slot++ {
		require.Equal(t, uint64(math.MaxUint64/3), l.PieceSize(slot))
		got, err := l.RowRange(slot, 0, 0)
		require.NoError(t, err)
		require.Equal(t, erasure.Range{Offset: 0, Length: math.MaxUint64 / 3}, got)
	}
}
