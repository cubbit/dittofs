package nfsclient

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/gss"
)

// RPCSEC_GSS's numbers (RFC 2203 section 5), written here from the RFC and
// not taken from the adapter's wire package.
const (
	AuthGSS = 6 // the RPCSEC_GSS flavour

	GSSData         = 0 // RPCSEC_GSS_DATA
	GSSInit         = 1 // RPCSEC_GSS_INIT
	GSSContinueInit = 2 // RPCSEC_GSS_CONTINUE_INIT
	GSSDestroy      = 3 // RPCSEC_GSS_DESTROY

	GSSSvcNone      = 1 // rpc_gss_svc_none
	GSSSvcIntegrity = 2 // rpc_gss_svc_integrity
	GSSSvcPrivacy   = 3 // rpc_gss_svc_privacy

	gssVersion = 1
	progNFS    = 100003
)

// GSS is one RPCSEC_GSS context as its client holds it: the handle INIT
// answered, the window, the server's reply token, and the initiator's
// context, which signs each call and checks each reply. Its next sequence
// number counts up from 1.
type GSS struct {
	Handle       []byte
	Major, Minor uint32 // rpc_gss_init_res's GSS status
	Window       uint32
	Token        []byte       // the server's reply token
	Context      *gss.Context // the initiator's, set once its exchange is done
	seq          uint32
}

// InitGSS sends an INIT carrying token, to NFS version 3's NULL, and reads
// its reply: for an accepted success, the GSS holding rpc_gss_init_res's
// fields, whose Context the caller sets once its initiator takes Token;
// for any other reply, no GSS and the reply. The reply's verifier is the
// caller's to check, under the context that Token completes.
func (c *Client) InitGSS(ctx context.Context, token []byte) (*GSS, Reply, error) {
	g := &GSS{}
	call := Call{Prog: progNFS, Vers: 3, Proc: 0, Args: appendOpaque(nil, token)}
	call.Cred = Auth{Flavour: AuthGSS, Body: g.cred(GSSInit, 0, GSSSvcNone)}
	rep, err := c.Do(ctx, call)
	if err != nil || rep.Denied || rep.Stat != success {
		return nil, rep, err
	}
	r := reader{b: rep.Body}
	g.Handle = r.opaque()
	g.Major, g.Minor, g.Window = r.word(), r.word(), r.word()
	g.Token = r.opaque()
	if r.err != nil || len(r.b) != 0 {
		return nil, rep, fmt.Errorf("nfsclient: rpc_gss_init_res: %v, %d bytes left", r.err, len(r.b))
	}
	return g, rep, nil
}

// CheckInit checks the verifier of the INIT reply rep under g's Context:
// the MIC of the window (RFC 2203 section 5.2.3.1).
func (g *GSS) CheckInit(rep Reply) error {
	var w [4]byte
	binary.BigEndian.PutUint32(w[:], g.Window)
	return g.check(rep, w[:])
}

// DoGSS sends call as a DATA call on g at the next sequence number and
// service svc, its arguments protected at svc, and reads its reply through
// Open.
func (c *Client) DoGSS(ctx context.Context, g *GSS, svc uint32, call Call) (Reply, error) {
	g.seq++
	seq := g.seq
	if call.XID == nil {
		xid := c.xid.Add(1)
		call.XID = &xid
	}
	if err := c.Send(g.Encode(call, GSSData, svc, seq)); err != nil {
		return Reply{}, err
	}
	rec, err := c.Read(ctx)
	if err != nil {
		return Reply{}, err
	}
	rep, err := Decode(rec)
	if err != nil {
		return rep, err
	}
	return g.Open(rep, svc, seq)
}

// Open checks the verifier of rep, the reply to a DATA call on g at
// sequence number seq and service svc, and removes its results' protection:
// an accepted reply's verifier must be the MIC of seq under g's context, and
// a denied reply carries none. An accepted success's body at integrity must
// be rpc_gss_integ_data whose checksum verifies, at privacy
// rpc_gss_priv_data that unseals, each holding seq and then the results,
// which become rep's Body (RFC 2203 section 5.3.3.4). Any other accepted
// reply carries no results, and is not unwrapped.
func (g *GSS) Open(rep Reply, svc, seq uint32) (Reply, error) {
	var s [4]byte
	binary.BigEndian.PutUint32(s[:], seq)
	if err := g.check(rep, s[:]); err != nil {
		return rep, err
	}
	if rep.Denied || rep.Stat != success || svc == GSSSvcNone {
		return rep, nil
	}
	r := reader{b: rep.Body}
	var body []byte
	switch svc {
	case GSSSvcIntegrity:
		body = r.opaque()
		sum := r.opaque()
		if r.err != nil || len(r.b) != 0 {
			return rep, fmt.Errorf("nfsclient: rpc_gss_integ_data: %v, %d bytes left", r.err, len(r.b))
		}
		if err := g.Context.VerifyMIC(body, sum); err != nil {
			return rep, fmt.Errorf("nfsclient: the results' checksum: %w", err)
		}
	case GSSSvcPrivacy:
		tok := r.opaque()
		if r.err != nil || len(r.b) != 0 {
			return rep, fmt.Errorf("nfsclient: rpc_gss_priv_data: %v, %d bytes left", r.err, len(r.b))
		}
		var err error
		if body, err = g.Context.Unwrap(tok); err != nil {
			return rep, fmt.Errorf("nfsclient: the results' seal: %w", err)
		}
	default:
		return rep, fmt.Errorf("nfsclient: RPCSEC_GSS service %d", svc)
	}
	if len(body) < 4 || binary.BigEndian.Uint32(body) != seq {
		return rep, fmt.Errorf("nfsclient: protected results under sequence number %x, want %d", body[:min(4, len(body))], seq)
	}
	rep.Body = body[4:]
	return rep, nil
}

// NextSeq is the sequence number g's next DoGSS takes, which it also takes,
// so a test that encodes a call itself keeps the count.
func (g *GSS) NextSeq() uint32 {
	g.seq++
	return g.seq
}

// Encode is call's bytes as an RPCSEC_GSS call of proc, svc and seq on g,
// at call's XID, 0 when it has none: the credential naming g's handle, the
// verifier the MIC of the header from the XID through the credential (RFC
// 2203 section 5.3.1), under g's context, and a DATA call's arguments
// protected at svc.
func (g *GSS) Encode(call Call, proc, svc, seq uint32) []byte {
	if proc == GSSData {
		call.Args = g.Protect(call.Args, svc, seq)
	}
	var xid uint32
	if call.XID != nil {
		xid = *call.XID
	}
	call.Cred = Auth{Flavour: AuthGSS, Body: g.cred(proc, seq, svc)}
	call.Verf = Auth{}
	b := Encode(xid, call)
	head := b[:len(b)-8-len(call.Args)] // up to the empty verifier
	mic, err := g.Context.MIC(head)
	if err != nil {
		panic(err) // the initiator's MIC fails on nothing
	}
	out := appendAuth(append([]byte{}, head...), Auth{Flavour: AuthGSS, Body: mic})
	return append(out, call.Args...)
}

// Protect is args as a DATA call at svc and seq carries them (RFC 2203
// section 5.3.2): as they are at rpc_gss_svc_none; at integrity
// rpc_gss_integ_data, seq and args followed by their MIC; at privacy
// rpc_gss_priv_data, seq and args sealed in a Wrap token.
func (g *GSS) Protect(args []byte, svc, seq uint32) []byte {
	switch svc {
	case GSSSvcIntegrity:
		body := append(appendWord(nil, seq), args...)
		sum, err := g.Context.MIC(body)
		if err != nil {
			panic(err) // the initiator's MIC fails on nothing
		}
		return appendOpaque(appendOpaque(nil, body), sum)
	case GSSSvcPrivacy:
		msg := make([]byte, gss.WrapHeadroom, gss.WrapHeadroom+4+len(args)+gss.WrapTailroom)
		msg = append(appendWord(msg, seq), args...)
		tok, err := g.Context.Wrap(msg)
		if err != nil {
			panic(err) // the initiator's Wrap fails on nothing it is given room for
		}
		return appendOpaque(nil, tok)
	}
	return args
}

// cred is the credential's body, rpc_gss_cred_vers_1_t, naming g's handle.
func (g *GSS) cred(proc, seq, svc uint32) []byte {
	b := appendWord(appendWord(appendWord(appendWord(nil, gssVersion), proc), seq), svc)
	return appendOpaque(b, g.Handle)
}

// check checks rep's verifier as the MIC of msg under g's context: an
// accepted reply must carry one, a denied reply none.
func (g *GSS) check(rep Reply, msg []byte) error {
	if rep.Denied {
		return nil
	}
	if rep.Verf.Flavour != AuthGSS {
		return fmt.Errorf("nfsclient: an accepted reply under verifier flavour %d, want RPCSEC_GSS", rep.Verf.Flavour)
	}
	if g.Context == nil {
		return errors.New("nfsclient: no context to check the reply's verifier")
	}
	if err := g.Context.VerifyMIC(msg, rep.Verf.Body); err != nil {
		return fmt.Errorf("nfsclient: the reply's verifier: %w", err)
	}
	return nil
}

// appendOpaque appends b as an XDR opaque.
func appendOpaque(dst, b []byte) []byte {
	dst = appendWord(dst, uint32(len(b)))
	dst = append(dst, b...)
	return append(dst, make([]byte, pad(len(b)))...)
}

// opaque reads an XDR opaque, a copy.
func (r *reader) opaque() []byte {
	n := int(r.word())
	if r.err != nil || n+pad(n) > len(r.b) {
		r.err = errShort
		return nil
	}
	b := append([]byte(nil), r.b[:n]...)
	r.b = r.b[n+pad(n):]
	return b
}
