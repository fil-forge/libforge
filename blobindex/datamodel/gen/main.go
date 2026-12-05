//go:generate go run .

package main

import (
	jsg "github.com/alanshaw/dag-json-gen"
	dm "github.com/fil-forge/libforge/blobindex/datamodel"
	cbg "github.com/whyrusleeping/cbor-gen"
)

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
	cborTuples := cbg.Gen{MaxArrayLength: dm.MaxSlices}
	jsonTuples := jsg.Gen{MaxArrayLength: dm.MaxSlices}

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
