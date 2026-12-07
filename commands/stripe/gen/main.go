//go:generate go run -tags codegen .

package main

import (
	"os"

	jsg "github.com/alanshaw/dag-json-gen"
	"github.com/fil-forge/libforge/commands/stripe"
	cbg "github.com/whyrusleeping/cbor-gen"
)

const buildTag = "//go:build !codegen\n\n"

func tag(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(path, append([]byte(buildTag), data...), 0644); err != nil {
		panic(err)
	}
}

func main() {
	// Scheme and Record have hand-written codecs (see codec.go), over the
	// generated codecs of SchemeUnion and RecordUnion.
	commandModels := []any{
		stripe.ReedSolomonScheme{},
		stripe.CopiesScheme{},
		stripe.SchemeUnion{},
		stripe.AddArguments{},
		stripe.AddOK{},
		stripe.AcceptArguments{},
		stripe.AcceptOK{},
		stripe.RemoveArguments{},
	}
	// The record is only ever DAG-CBOR, so it has no DAG-JSON codec.
	recordModels := []any{
		stripe.ReedSolomonStripe{},
		stripe.CopiesStripe{},
		stripe.RecordUnion{},
	}
	const (
		cborFile = "../cbor_gen.go"
		jsonFile = "../json_gen.go"
	)
	if err := cbg.WriteMapEncodersToFile(cborFile, "stripe", append(commandModels, recordModels...)...); err != nil {
		panic(err)
	}
	if err := jsg.WriteMapEncodersToFile(jsonFile, "stripe", commandModels...); err != nil {
		panic(err)
	}
	tag(cborFile)
	tag(jsonFile)
}
