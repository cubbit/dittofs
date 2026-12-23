// Package step is what an operation's step function speaks to the node's
// operation runner: what one turn of the work answers, and how its progress
// reads. A step defined outside the node imports this package, never the node.
package step

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/secrets/secreterr"
)

// ErrStepFailed, wrapped by a step's error or its End's, fails the operation
// with that error. A step or an End returns a *apiv1.Problem instead to fail
// it with a coded problem. An error wrapping secreterr.ErrNoRoleKey fails it
// too. Any other error is retried.
var ErrStepFailed = errors.New("step failed")

// StepResult is what one turn of an operation's work answers.
type StepResult struct {
	// Next is the step's durable cursor, recorded as Operation.Step and
	// handed back on the next turn.
	Next []byte
	// Done says the work has ended.
	Done bool
	// More, with Done unset, says work is left that the step can do at once,
	// so the runner runs the next turn without waiting. Leave it unset while
	// the step waits on something else, such as time passing.
	More bool
	// Result, set with Done, is recorded as Operation.Result; set beside an
	// error that fails the operation, it is recorded too, as what the work
	// did before it failed.
	Result json.RawMessage
	// End, set with Done, writes in the transaction that ends the operation:
	// both commit or neither does. Its error is sorted as a step's is, and
	// its panic fails the operation.
	End func(tx entity.ControlPlaneTx) error
}

// Step runs one bounded turn of op's work from op.Step, the cursor its last
// committed turn answered, and must be safe to run again from that cursor:
// a turn whose answer was not committed runs again.
type Step func(ctx context.Context, op entity.Operation) (StepResult, error)

// Progress reads an operation's progress: a runner-driven kind from op.Step,
// a kind whose owner keeps its cursor from the owner's records.
type Progress func(ctx context.Context, op entity.Operation) apiv1.Progress

// Run runs s on op, answering a panic as a failure of the operation.
func Run(ctx context.Context, s Step, op entity.Operation) (res StepResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%w: panic: %v", ErrStepFailed, p)
		}
	}()
	return s(ctx, op)
}

// Failure reports whether err fails the operation a step returned it for,
// and the problem body recorded as its Error: a *apiv1.Problem as it is, a
// role key this node does not hold with the status and code the management
// API answers it with, any other error wrapping ErrStepFailed as an internal
// problem carrying its text. Any other error is retried, and Failure answers
// false.
//
// decision: a missing role key fails the operation rather than being
// retried, since the keys are read once, when the node is built, so no later
// turn on this node can find it, also when the error reaches here wrapped as
// an unavailable directory's. An operation a restart without the key resumes
// fails too, though a later start with it could finish it: it is started
// again by hand. Overturned if a running node can take a key.
//
// decision: the problem names keys.protocol without reading the error's role,
// since a node with no keys.storage is never built, so protocol is the only
// key a running node can lack. Overturned if a node can start without its
// storage key.
//
// ponytail: of the owners' error values only the missing role key has a
// code here; another that should fail an operation needs a case of its own.
// Share the management API's problem table once a second one does.
func Failure(err error) ([]byte, bool) {
	p, ok := errors.AsType[*apiv1.Problem](err)
	switch {
	case ok:
	case errors.Is(err, secreterr.ErrNoRoleKey):
		p = &apiv1.Problem{Status: http.StatusConflict, Code: "no_role_key", Title: "the operation failed",
			Detail: "keys.protocol is not set: the operation's secret is sealed under it; set it and restart the node"}
	case errors.Is(err, ErrStepFailed):
		p = &apiv1.Problem{Status: http.StatusInternalServerError, Title: "the operation failed", Detail: err.Error()}
	default:
		return nil, false
	}
	b, _ := json.Marshal(p) // a Problem holds strings, ints and bools, which always marshal
	return b, true
}
