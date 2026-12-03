package v4

import (
	"bytes"
	"context"
	"errors"
	"hash/maphash"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// exempt is the statuses RFC 21 section 4.2 and RFC 7530 section 9.1.7 leave
// an owner's sequence unmoved by: a reply answered one of them is not kept,
// so its retransmission is judged again, as the client does not count it.
var exempt = [...]core.Status{
	core.Status(wire.NFS4ErrStaleClientID),
	core.Status(wire.NFS4ErrStaleStateid),
	core.Status(wire.NFS4ErrBadStateid),
	core.Status(wire.NFS4ErrBadSeqid),
	core.Status(wire.NFS4ErrBadXDR),
	core.Status(wire.NFS4ErrResource),
	core.Status(wire.NFS4ErrNoFileHandle),
	core.Status(wire.NFS4ErrMoved),
}

// argsSeed is the per-process seed a sequenced request's arguments are hashed
// with, so a crafted request cannot aim at another's hash.
var argsSeed = maphash.MakeSeed()

// handler is an ops file's handler of arguments A and reply R, as core.Row
// takes it.
type handler[A, R any] func(ctx context.Context, r *core.Request, a A) (R, error)

// wireEncoded is a generated codec's pointer to T, which writes T on the wire.
type wireEncoded[T any] interface {
	*T
	EncodeWire(v uint32, out *resources.Buf) error
}

// answer is a sequenced member's answer as the owners' table keeps it: the
// reply and the error its handler returned, and on a success the current
// filehandle, a copy of its own, and stateid it left.
type answer[R any] struct {
	res R
	err error
	cur protocol.Current
}

// replay answers a again on r: a success leaves the current filehandle and
// stateid it left the first time, a refusal leaves them as they are, as the
// handler's own refusal does.
func (a answer[R]) replay(r *core.Request) (R, error) {
	if a.err == nil {
		protocol.SetFH(r, a.cur.FH)
		cur := &r.State.(*protocol.State).Cur
		cur.Stateid, cur.HasStateid = a.cur.Stateid, a.cur.HasStateid
	}
	return a.res, a.err
}

// sequenced is fn, the handler of the member code an NFSv4.0 owner numbers,
// answered through h's owners' table under NFSv4.0: a request whose key,
// seqid, arguments, current filehandle and sender match the reply the table
// keeps is answered that reply and calls nothing; any other runs fn and is
// kept, unless a context's end ended it or errs maps its error to a status
// RFC 21 section 4.2 exempts or to no reply. spends is a
// member whose success ends the state its key names, CLOSE. From NFSv4.1,
// whose session's slot answers a retry, and with no table, fn runs alone
// (RFC 7530 section 9.1.9, RFC 21 section 4.2).
func sequenced[A, R any, PA wireEncoded[A], PR wireEncoded[R]](
	h *Handlers, errs *core.ErrorTable, code uint32, key func(a *A) (protocol.OwnerKey, uint32), spends bool, fn handler[A, R],
) handler[A, R] {
	op := &core.Op{Code: code}
	return func(ctx context.Context, r *core.Request, a A) (R, error) {
		if h.Owners == nil || r.Version >= from41.First {
			return fn(ctx, r, a)
		}
		var buf resources.Buf
		if err := PA(&a).EncodeWire(r.Version, &buf); err != nil {
			return fn(ctx, r, a)
		}
		// The hash covers the member's code, the current filehandle, then the
		// arguments: no member is answered another's reply under a stateid
		// both present, and the same arguments on another current file or
		// directory are another request.
		fh := r.State.(*protocol.State).Cur.FH
		var args maphash.Hash
		args.SetSeed(argsSeed)
		maphash.WriteComparable(&args, code)
		maphash.WriteComparable(&args, len(fh))
		_, _ = args.Write(fh)
		_, _ = args.Write(buf.B)
		k, seqid := key(&a)
		sum, s := args.Sum64(), senderOf(r.Call.Identity)
		kept, hit, err := h.Owners.Last(ctx, k, seqid, sum, s)
		if err != nil {
			var none R
			return none, err
		}
		if hit {
			return kept.(answer[R]).replay(r)
		}
		done := false
		defer func() {
			if !done {
				h.Owners.Pass(k)
			}
		}()
		res, err := fn(ctx, r, a)
		if err != nil {
			// decision: an error a context's end gave, the connection's
			// close or the attempt's deadline, is not kept: the service
			// answers one before its sequence step, so the owner has not
			// moved and the retransmission must reach the service. The
			// call's own context does not decide it, since a refusal the
			// service judged while a close raced it moved the owner and is
			// kept. Overturned if the service is seen answering a context's
			// error after its step, then by an error that tells the two
			// apart.
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return res, err
			}
			if st, reply, _, _ := errs.Map(err, op, r.Version); !reply || slices.Contains(exempt[:], st) {
				return res, err
			}
		}
		buf.B = buf.B[:0]
		if PR(&res).EncodeWire(r.Version, &buf) != nil {
			return res, err
		}
		ans := answer[R]{res: res, err: err}
		if err == nil {
			ans.cur = r.State.(*protocol.State).Cur
			ans.cur.FH = bytes.Clone(ans.cur.FH)
		}
		h.Owners.Keep(k, seqid, sum, s, ans, len(buf.B)+len(ans.cur.FH), spends && err == nil)
		done = true
		return res, err
	}
}

// senderOf is who id names as a sequenced request's sender: its proof, its
// protection and its client's address, unmapped, with the principal a secret
// or a ticket proved or the uid a claim asserts, and nothing more for a
// caller that proves and claims nothing.
func senderOf(id vfs.Identity) protocol.Sender {
	s := protocol.Sender{Proof: id.Proof, Protection: id.Protection, Addr: id.Client.Unmap()}
	switch {
	case id.Proof >= vfs.ProofSecret:
		s.Principal = id.Evidence.Principal
	case id.Proof == vfs.ProofClaimed:
		s.UID = id.Claims.UID
	}
	return s
}

// openKey is the key an NFSv4.0 OPEN is kept under, its open owner, and its
// seqid.
func openKey(a *openArgs) (protocol.OwnerKey, uint32) {
	return protocol.OwnerKey{Client: vfs.ClientID(a.Owner.ClientID), Owner: string(a.Owner.Owner)}, a.Seqid
}

// closeKey, confirmKey and downgradeKey are the key a CLOSE, an
// OPEN_CONFIRM and an OPEN_DOWNGRADE are kept under, the other field of the
// stateid each presents, and its seqid.
func closeKey(a *closeArgs) (protocol.OwnerKey, uint32) {
	return protocol.OwnerKey{Other: a.Stateid.Other}, a.Seqid
}

func confirmKey(a *openConfirmArgs) (protocol.OwnerKey, uint32) {
	return protocol.OwnerKey{Other: a.Stateid.Other}, a.Seqid
}

func downgradeKey(a *openDowngradeArgs) (protocol.OwnerKey, uint32) {
	return protocol.OwnerKey{Other: a.Stateid.Other}, a.Seqid
}
