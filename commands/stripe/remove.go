//go:build !codegen

package stripe

import (
	"github.com/fil-forge/libforge/commands"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/ucan/command"
)

type RemoveOK = commands.Unit

// Remove (/stripe/remove) removes a complete stripe from a space.
//
// Served by the upload service (subject = the space). The service deletes the
// stripe's record from the space and releases each piece's claim on its
// storage node, unless something else in the space still refers to the same
// bytes on that node. Each release names this invocation as its cause and
// carries the stripe's record in its metadata, so the node can check that the
// space removed a stripe holding the piece (see blob.Release).
//
// Idempotent: removing a stripe the space does not hold, or has already
// removed, succeeds. A successful receipt is final: afterwards the space
// holds no such stripe. The receipt carries no payload (Unit).
//
// A stripe that never completed has no record, so it cannot be removed with
// this command. Its [Accept] task fails, and the service drops what was
// allocated for it.
var Remove = binding.Bind[*RemoveArguments, *RemoveOK](command.MustParse("/stripe/remove"))
