// Package chain holds the transforms' registry and builds the chain that
// implements transform.Chain and transform.Attempt (RFC 5 §3.1). Each shipped
// transform registers here at init; the node's content wiring builds a chain
// per store configuration and injects it into the codec and the engine.
package chain

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// NewChain builds the configured transforms, each through its registered
// Factory with its settings and m, and the decoders of every registered
// transform (RFC 5 §2.5). It refuses, rather than building a chain without it
// (RFC 5 §2.7): a deps without its Logger, Recorder or Encrypts, or a nil m,
// with an error naming the member, so a nil Encrypts never makes the implicit
// encrypt-stage check fail open and a nil Logger, Recorder or m fails here
// rather than panicking at its first use; an unregistered name, in cfg or in
// deps.Require; a compressor in deps.Require, since it declines chunks; a
// name in deps.Require that cfg does not configure, since no body the chain
// writes would carry it; a factory's failure, or a nil transform, for decoding or for
// cfg; a duplicate, two transforms of one stage, or a list out of stage order
// (RFC 5 §2.3), never reordering it; a transform, configured or registered,
// whose Stage is not one of StageCompress, StageEncrypt and StageRedundancy,
// or that reports another ID than it registered under; and an encrypt stage
// beside a compress stage whose settings do not carry with_encryption: accept
// (RFC 5 §3.2); and a Recorder whose For gives no recorder for a registered
// transform or for envelope. Every refusal but a missing member of deps is
// logged once at Error, with the reason and the transform at fault (RFC 5
// §6). Only an
// untyped nil Recorder is refused: a Recorder holding a nil pointer is the
// caller's bug.
func NewChain(ctx context.Context, cfg []transform.Config, m keys.Provider, deps Deps) (transform.Chain, error) {
	return process.newChain(ctx, cfg, m, deps)
}

// Deps is what a chain takes from its caller, the node's content wiring,
// rather than from a global or a context (RFC 25 §8).
type Deps struct {
	// Logger receives a chain's build failures, at Error with the transform
	// and the reason (RFC 5 §6). A transform logs nothing per chunk.
	Logger *slog.Logger

	// Recorder resolves RFC 5 §6's per-transform series, which the chain
	// records around each transform's call.
	Recorder Recorder

	// Require is the store configuration's require (RFC 5 §3.2): configured
	// transforms' names that every body must carry. A body decoded without
	// one of them is transform.ErrMalformed (RFC 5 §2.5).
	Require []string

	// Encrypts reports whether namespace ns encrypts, the setting bound when
	// ns was created and never changed (RFC 5 §3.2). In a namespace that
	// encrypts, the encrypt stage is implicitly required, so a body without it
	// is transform.ErrMalformed even after the chain has lost its encrypt
	// stage, and Pin refuses a chain with no encrypt stage there with
	// transform.ErrNoEncryptStage. NewChain refuses a nil Encrypts, so neither
	// check fails open.
	Encrypts func(ns entity.NamespaceID) bool
}

// Recorder resolves RFC 5 §6's series for one transform, labelled by its
// registered name. NewChain calls For once for every registered transform,
// since a body may name any of them, and once for envelope, the label of a
// decode refusal no transform owns, so a chunk's recording is an add on a series resolved at build, with no label
// lookup and no allocation (RFC 25 §2.9). Every NewChain calls For again, so
// For must give the same series for a name each time. A TransformRecorder
// holding a nil pointer is the caller's bug. The content wiring implements it
// over the node's metrics.
type Recorder interface {
	For(name string) TransformRecorder
}

// TransformRecorder records one transform's series, one call per moment the
// chain observes. The chain calls it from every goroutine that encodes or
// decodes, so it must be safe for concurrent use.
type TransformRecorder interface {
	// Encoded records one Encode call: transform_chunks_total by applied,
	// and transform_bytes_total and transform_seconds with direction encode.
	// A chunk encoded again, as a retried put does, is counted again.
	Encoded(applied bool, in, out int, took time.Duration)

	// Decoded records one successful decode of one body:
	// transform_bytes_total and transform_seconds with direction decode. The
	// time includes the material the step reads through its census view.
	Decoded(in, out int, took time.Duration)

	// DecodeFailed records one transform_decode_failures_total under reason's
	// error label.
	DecodeFailed(reason FailureReason)
}

// FailureReason is a decode failure's error label (RFC 5 §6). It is a small
// integer rather than the label itself, so a TransformRecorder resolves one
// series per reason in For and indexes it per call.
type FailureReason uint8

const (
	ReasonMalformed FailureReason = iota
	ReasonMaterialUnavailable
	ReasonMaterialUnknown
	ReasonMaterialDestroyed
	ReasonTooLarge

	// NumReasons is how many reasons there are: every FailureReason is
	// below it, and a reason added above it sizes reasonLabels.
	NumReasons = int(iota)
)

var reasonLabels = [NumReasons]string{
	ReasonMalformed:           "malformed",
	ReasonMaterialUnavailable: "material_unavailable",
	ReasonMaterialUnknown:     "material_unknown",
	ReasonMaterialDestroyed:   "material_destroyed",
	ReasonTooLarge:            "too_large",
}

// String is the reason's error label, as RFC 5 §6 spells it.
func (r FailureReason) String() string {
	if int(r) < len(reasonLabels) {
		return reasonLabels[r]
	}
	return "FailureReason(" + strconv.Itoa(int(r)) + ")"
}
