package v4

import (
	"context"
	"errors"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// maxTestStateids is the most stateids a TEST_STATEID may carry to decode, and
// so the most statuses its reply answers: as many stateid4s, each its seqid
// and its other, as a record holds.
const maxTestStateids = wire.MaxRecord / (wire.XDRUnit + len(stateid4{}.Other))

// testStateidArgs is TEST_STATEID4args (RFC 8881 section 18.48.1): the
// stateids to test.
type testStateidArgs struct {
	Stateids []stateid4 `xdr:"max=65792"` // at maxTestStateids
}

// testStateidResOk is TEST_STATEID4resok (RFC 8881 section 18.48.2): one
// status per stateid tested, in their order.
type testStateidResOk struct {
	Codes []uint32 `xdr:"max=65792"` // at maxTestStateids
}

// testStateidRes is TEST_STATEID4res past its status: the statuses on a
// success, the fail arm void.
type testStateidRes struct {
	Ok *testStateidResOk `xdr:"arm"`
}

// testStateidBound is TEST_STATEID's reply bound, sized by its request: the
// count of statuses and one nfsstat4 per stateid it carries, rather than the
// codec's bound for a record of stateids, which a session's reply budget
// would refuse whatever the request held.
func testStateidBound(_ *core.Request, a *testStateidArgs, _ int) (int, bool) {
	return wire.XDRUnit + wire.XDRUnit*len(a.Stateids), true
}

// testStateid is TEST_STATEID's handler, errs the members' table, which maps
// each stateid's answer to its status.
//
// It answers TEST_STATEID with one TestState, which changes nothing, of every
// stateid that names state, for the session's client, then a status per
// stateid: NFS4_OK for one the client may use, for any other the status a
// call presenting it meets, one of those RFC 8881 section 18.48.3 lists. Each
// is read by pkg/vfs's codec, by its shard and index, never through the
// current filehandle, which the operation does not read; a special stateid,
// the current stateid among them, is NFS4ERR_BAD_STATEID with no call, as is
// one the codec refuses, and one of a previous instance too, as the section
// considers no association with one (RFC 21 section 5.2). An answer whose
// status the section does not list, the service's ErrDelay or StaleClient
// among them, is the operation's, no status answered; and a TestState
// answering other than one error per stateid is the server's fault.
func (h *Handlers) testStateid(errs *core.ErrorTable) handler[testStateidArgs, testStateidRes] {
	op := &core.Op{Code: opTestStateid}
	return func(ctx context.Context, r *core.Request, a testStateidArgs) (testStateidRes, error) {
		status := func(err error) uint32 {
			s, _, _, _ := errs.Map(err, op, r.Version)
			return uint32(s)
		}
		res := testStateidResOk{Codes: make([]uint32, len(a.Stateids))}
		refs := make([]vfs.StateRef, 0, len(a.Stateids))
		at := make([]int, 0, len(a.Stateids))
		for i, s := range a.Stateids {
			ref, err := stateRef(s, nil, false)
			if err == nil && ref.Kind == vfs.RefAnonymous {
				err = errBadStateid
			}
			if err != nil {
				res.Codes[i] = status(err)
				continue
			}
			refs, at = append(refs, ref.State), append(at, i)
		}
		if len(refs) == 0 {
			return testStateidRes{Ok: &res}, nil
		}
		answers := h.VFS.TestState(ctx, r.Call, r.Call.Client, refs)
		if len(answers) != len(refs) {
			return testStateidRes{}, errTestStateCount
		}
		for j, err := range answers {
			if err == nil {
				continue
			}
			s := status(err)
			if !slices.Contains(stateidStatuses, s) {
				return testStateidRes{}, err
			}
			res.Codes[at[j]] = s
		}
		return testStateidRes{Ok: &res}, nil
	}
}

// stateidStatuses are the statuses past NFS4_OK RFC 8881 section 18.48.3
// lets TEST_STATEID answer a stateid; NFS4ERR_EXPIRED, which it lists too,
// is answered by no row of this server's.
var stateidStatuses = []uint32{wire.NFS4ErrBadStateid, wire.NFS4ErrOldStateid, wire.NFS4ErrAdminRevoked, wire.NFS4ErrDelegRevoked}

// errTestStateCount is a TestState that answered other than one error per
// stateid it was given. It is the server's fault, so no row maps it: it is
// answered NFS4ERR_SERVERFAULT and logged at error level, as every error no
// row maps is (RFC 20 section 4.5).
var errTestStateCount = errors.New("nfs4: TestState answered other than one error per stateid")
