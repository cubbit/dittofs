package ops

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

const (
	sidMost    = 8 + 4*15 // the longest SID, of 15 sub-authorities (MS-DTYP 2.4.2.2)
	quotaAlign = 8        // each entry but the first starts at a multiple of it

	noQuotaLimit = math.MaxUint64 // -1, no limit

	quotasEnforced = 0x00000002 // FILE_VC_QUOTA_ENFORCE (MS-FSCC 2.5.2)
)

// quotaHead is the bytes of an entry before its SID.
var quotaHead = longest(&wire.QuotaEntry{}) - sidMost

// The refusals of a query for quotas (MS-SMB2 3.3.5.20.4).
var (
	errNoMoreQuotas = errors.New("smb: a query for quotas that names no principal")
	errQuotaRoom    = errors.New("smb: a buffer that takes no quota whole")
)

// quotaQuery is how a QUERY_INFO for quotas is answered, whatever class it
// names, which is to be 0. The service judges which session that proved who its
// user is may read one.
var quotaQuery = infoClass{most: maxTransfer, run: query.quotas}

// quotas answers the quotas of the principals the input lists, in its order, up
// to the first whose entry the buffer does not take, which is not looked up. A
// query that lists none asks for every quota there is, which nothing here lists
// (RFC 22 Appendix E.3): the response that holds nothing MS-SMB2 answers it reads
// the same as the ERROR response its status goes out with.
func (q query) quotas(ctx context.Context) (information, error) {
	var ask wire.QueryQuotaInfo
	var list wire.FileGetQuotaInformation
	_, err := ask.DecodeWire(q.req.Input, q.v)
	if err == nil {
		_, err = list.DecodeWire(ask.SIDs, q.v)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: the principals of a query for quotas: %v", core.ErrDecode, err)
	}
	// decision: a guest's session and a null one read no quota, their own
	// included, as RFC 22 Appendix E.1 says. Overturned if a client that signs
	// in as a guest is seen to need one.
	if q.call.Identity.Proof < vfs.ProofSecret {
		return nil, vfs.ErrAccess
	}
	if len(list.SIDs) == 0 {
		return nil, errNoMoreQuotas
	}
	if ask.ReturnSingle != 0 {
		list.SIDs = list.SIDs[:1]
	}
	var out wire.FileQuotaInformation
	length := 0
	for _, named := range list.SIDs {
		start := (length + quotaAlign - 1) &^ (quotaAlign - 1)
		if length = start + quotaHead + len(named.SID); length > int(q.req.OutputBufferLength) {
			break
		}
		entry, err := q.quota(ctx, named.SID)
		if err != nil {
			return nil, err
		}
		out.Quotas = append(out.Quotas, entry)
	}
	if len(out.Quotas) == 0 {
		return nil, errQuotaRoom
	}
	return &out, nil
}

// quota is the entry of the principal sid names, all zeros where none holds it.
//
// decision: a principal that can be given no quota, as root and Everyone, is
// answered as one that has none, no limit and no use, where MS-SMB2 has a SID
// with no entry answered zeros: a limit of 0 reads as a full disk. Overturned by
// a client seen to take the entry for a quota that can be set.
func (q query) quota(ctx context.Context, sid []byte) (wire.QuotaEntry, error) {
	entry := wire.QuotaEntry{SID: sid}
	s, err := translate.SIDFromBytes(sid)
	if err != nil {
		return entry, fmt.Errorf("%w: a principal of a query for quotas: %v", core.ErrDecode, err)
	}
	lookup := q.call
	lookup.Identity = vfs.Identity{} // so it asks the store alone, and counts for no lookup of its session's (RFC 22 Appendix E.1)
	p, err := q.vfs.Find(ctx, lookup, vfs.Spelling{Scheme: vfs.SchemeSID, SID: s})
	if errors.Is(err, vfs.ErrUnknownPrincipal) {
		return entry, nil
	}
	if err != nil {
		return entry, err
	}
	usage, quota, err := q.vfs.Quota(ctx, q.call, q.open.Ref.Handle, p)
	if err != nil && !errors.Is(err, vfs.ErrInvalid) { // which it answers of one that can be given none
		return entry, err
	}
	entry.QuotaUsed = uint64(max(usage.Bytes, 0))
	entry.QuotaThreshold, entry.QuotaLimit = quotaLimit(quota.Soft.Bytes), quotaLimit(quota.Hard.Bytes)
	return entry, nil
}

// quotaLimit is limit as an entry holds it, 0 being none.
func quotaLimit(limit int64) uint64 {
	if limit <= 0 {
		return noQuotaLimit
	}
	return uint64(limit)
}

// control answers that quotas are enforced.
//
// ponytail: a share keeps no quota for whoever has none of their own, so its
// defaults are no limit. Answer them once it does.
func (q query) control(context.Context) (information, error) {
	return &wire.FileFsControlInformation{
		DefaultQuotaThreshold: noQuotaLimit, DefaultQuotaLimit: noQuotaLimit, FileSystemControlFlags: quotasEnforced,
	}, nil
}
