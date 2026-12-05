//go:generate go run .

package main

import (
	jsg "github.com/alanshaw/dag-json-gen"
	dm "github.com/fil-forge/libforge/blobindex/datamodel"
	cbg "github.com/whyrusleeping/cbor-gen"
)

// maxSlices is the most slices one shard's index holds: one per block in the
// shard. The generators' default of 8192 is too few for a shard of small
// blocks.
const maxSlices = 131072

func main() {
	mapModels := []any{
		dm.ShardedDagIndexModel{},
		dm.ShardedDagIndexModel_0_1{},
	}
	tupleModels := []any{
		dm.RangeModel{},
		dm.BlobSliceModel{},
		dm.BlobIndexModel{},
	}

	// Slices is the only array in the tuple models.
	cborTuples := cbg.Gen{MaxArrayLength: maxSlices}
	jsonTuples := jsg.Gen{MaxArrayLength: maxSlices}

	if err := cborTuples.WriteTupleEncodersToFile("../cbor_gen.tuples.go", "datamodel", tupleModels...); err != nil {
		panic(err)
	}

	if err := cbg.WriteMapEncodersToFile("../cbor_gen.maps.go", "datamodel", mapModels...); err != nil {
		panic(err)
	}

	if err := jsonTuples.WriteTupleEncodersToFile("../json_gen.tuples.go", "datamodel", tupleModels...); err != nil {
		panic(err)
	}

	if err := jsg.WriteMapEncodersToFile("../json_gen.maps.go", "datamodel", mapModels...); err != nil {
		panic(err)
	}
}
