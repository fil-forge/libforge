# erasure

Package `erasure` codes a stripe chunk into Reed-Solomon pieces and reads it back, in the interleaved layout that the stripe commands name `/stripe/rs/0`. Any k of a stripe's k + m pieces are enough to read the chunk or to rebuild the others.

Everything streams. Encoding and rebuilding hold one row of cells in memory at a time, so pieces can go to storage nodes while the chunk is still arriving.

## The layout

A stripe chunk is dealt to k data pieces one cell at a time: the first cell to data piece 0, the next to data piece 1, and back to data piece 0 after data piece k − 1. Each row of k data cells gives m parity cells, one for each parity piece. Slots are numbered from 0, data pieces first and then parity pieces.

The last row may be short. Its data cells keep their real lengths, and each parity cell is as long as the longest data cell in the row. No padding is stored, so pieces can differ in length.

The package documentation defines the code itself (the field, the polynomial and the encoding matrix). `/stripe/rs/0` pins all of it, and the tests include the vector from the erasure coding RFC.

## Making a layout

A `Layout` holds the arithmetic for one stripe chunk: the length of each piece and where any byte of the chunk is stored. `CellSize` chooses the cell size the same way for every writer: the chunk size divided by k, rounded up, with a cap.

```go
const k, m = 8, 4

size := uint64(len(chunk))
cell := erasure.CellSize(size, k, erasure.DefaultCellCap)
layout, err := erasure.NewLayout(size, k, m, cell)
if err != nil {
	return err
}

for slot := 0; slot < layout.Slots(); slot++ {
	fmt.Printf("slot %d holds %d bytes\n", slot, layout.PieceSize(slot))
}
```

`NewLayout` fails with `ErrInvalidScheme` when k, m or the cell size is out of range, and with `ErrInvalidSize` when the chunk is empty or too short to give every data piece a byte. A reader builds the same layout from the size, k, m and cell size in the stripe record.

## Encoding

`Encode` reads the chunk once and writes each piece to its own writer, a row at a time, in slot order.

```go
pieces := make([]bytes.Buffer, layout.Slots())
writers := make([]io.Writer, layout.Slots())
for slot := range pieces {
	writers[slot] = &pieces[slot]
}
if err := layout.Encode(bytes.NewReader(chunk), writers); err != nil {
	return err
}
```

In a service the writers are usually the bodies of uploads to storage nodes, each behind a hash, so the piece digests are known when `Encode` returns. `Encode` fails if the source holds fewer or more bytes than the layout's size.

## Reading a range

A range of the chunk maps to at most one range in each data piece. `DataRanges` gives those ranges, and `NewRangeReader` puts the bytes back in order.

```go
offset, length := uint64(1000), uint64(5000)

ranges, err := layout.DataRanges(offset, length)
if err != nil {
	return err
}
readers := make([]io.Reader, layout.K())
for slot, r := range ranges {
	if r.Length == 0 {
		continue // nothing to fetch, and the reader may stay nil
	}
	// In a service: a ranged GET of r.Length bytes at r.Offset of the piece.
	readers[slot] = bytes.NewReader(pieces[slot].Bytes()[r.Offset : r.Offset+r.Length])
}
r, err := layout.NewRangeReader(offset, length, readers)
if err != nil {
	return err
}
got, err := io.ReadAll(r)
```

To read the whole chunk, use offset 0 and `layout.Size()`.

## Reading with data pieces missing

When a data piece cannot be fetched, `NewDegradedRangeReader` reads the range from any k pieces, data or parity, and makes the missing cells as it goes. It takes whole rows: `RowsOf` names the rows the range covers, and `RowRange` says which bytes of each piece belong to them.

This example reads the same range as above with data piece 2 missing.

```go
first, last, err := layout.RowsOf(offset, length)
if err != nil {
	return err
}

// Fetch the rows from k pieces: the remaining data pieces and one parity
// piece.
rows := map[int]io.Reader{}
for _, slot := range []int{0, 1, 3, 4, 5, 6, 7, 8} {
	rr, err := layout.RowRange(slot, first, last)
	if err != nil {
		return err
	}
	// In a service: a ranged GET of rr.Length bytes at rr.Offset of the piece.
	rows[slot] = bytes.NewReader(pieces[slot].Bytes()[rr.Offset : rr.Offset+rr.Length])
}
dr, err := layout.NewDegradedRangeReader(offset, length, rows)
if err != nil {
	return err
}
got, err = io.ReadAll(dr)
```

Each piece is fetched once. The row ranges can be up to one cell longer at each end than the ranges a healthy read fetches. Given more than k pieces, the reader uses the k lowest slots and leaves the rest unread.

## Finding the piece that failed

When a piece's reader or writer fails, the error is a `*SlotError` that names the slot and wraps the cause. A consumer can drop that piece and read again from the others.

How much to read again depends on the cause. After a network failure the bytes already read are as good as any, and the rest of the range is enough. After a failed digest check, bytes already read from that piece may be wrong: keep only what has been checked some other way, such as against an authentication tag, and read everything else again.

```go
var slotErr *erasure.SlotError
if errors.As(err, &slotErr) {
	// Read what is still needed with NewDegradedRangeReader, from k pieces
	// other than slotErr.Slot.
	fmt.Printf("piece %d failed: %v\n", slotErr.Slot, slotErr.Err)
}
```

## Rebuilding whole pieces

`Rebuild` makes the cells of any pieces from k others, parity included, and writes each to its own writer. Repair runs it over every row.

```go
have := map[int]io.Reader{}
for _, slot := range []int{0, 1, 2, 3, 4, 5, 6, 7} {
	have[slot] = bytes.NewReader(pieces[slot].Bytes())
}
var p9, p11 bytes.Buffer
want := map[int]io.Writer{9: &p9, 11: &p11}
if err := layout.Rebuild(0, layout.Rows()-1, have, want); err != nil {
	return err
}
```

`Rebuild` also takes a run of rows, with each reader holding its piece's `RowRange` for them. It writes each row's cells in slot order, as `Encode` does, and given more than k pieces it reads the k lowest slots.

## Checking what is read

The package does not check bytes against digests. `Rebuild` trusts its inputs: a wrong byte in one gives wrong bytes out, with no error. Check whole pieces against their digests before rebuilding from them, or check what comes out, as Ingot does with the authentication tags of the encrypted chunk.

A reader that checks a digest as it goes can report a mismatch with its last bytes. `Encode`, `Rebuild` and both range readers pass that error on.

## Limits

- k + m is at most `MaxSlots`, 256.
- A row of k + m cells has to fit in memory. With the default 1 MiB cap, RS 8+4 holds 12 MiB.
