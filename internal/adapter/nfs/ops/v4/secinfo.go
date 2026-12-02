package v4

import (
	"context"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// secinfoArgs is SECINFO4args (RFC 8881 section 18.29): a component4, bounded
// at RFC 21 section 2.3's transfer size.
type secinfoArgs struct {
	Name []byte `xdr:"max=1048576"`
}

// secinfoNoNameArgs is SECINFO_NO_NAME4args, a secinfo_style4 (RFC 8881
// section 18.45), read as the uint32 it is on the wire: a value that is no
// style is the handler's to refuse.
type secinfoNoNameArgs struct {
	Style uint32
}

// The secinfo_style4 values.
const (
	styleCurrentFH = 0 // SECINFO_STYLE4_CURRENT_FH
	styleParent    = 1 // SECINFO_STYLE4_PARENT
)

// secinfoRes is SECINFO4res past its status, and SECINFO_NO_NAME4res, the
// same type: SECINFO4resok on a success, its fail arm void.
type secinfoRes struct {
	Ok *secinfoResOk `xdr:"arm"`
}

// secinfoResOk is SECINFO4resok, the flavours in the server's order of
// preference, at most the five NFS spells: AUTH_NONE, AUTH_SYS and Kerberos
// V5 under each of RPCSEC_GSS's three services.
type secinfoResOk struct {
	Flavors []secinfo4 `xdr:"max=5"`
}

// secinfo4 is one flavour: RPCSEC_GSS with its mechanism, quality of
// protection and service, any other flavour by its number alone.
type secinfo4 struct {
	Flavor uint32        `xdr:"union"`
	GSS    rpcsecGSSInfo `xdr:"case=6"` // RPCSEC_GSS
	_      struct{}      `xdr:"default"`
}

// rpcsecGSSInfo is rpcsec_gss_info.
type rpcsecGSSInfo struct {
	OID     secOID
	QOP     uint32
	Service uint32 // rpc_gss_svc_t
}

// maxFlavors is secinfoResOk's bound.
const maxFlavors = 5

// krb5OID is the Kerberos V5 mechanism's OID, 1.2.840.113554.1.2.2 (RFC 4121
// section 1), as sec_oid4 carries a GSS-API mechanism (RFC 8881 section 3.2):
// its encoded value without the DER tag and length, as a GSS-API OID's
// elements hold it (RFC 2744) and knfsd answers it (from memory).
var krb5OID = []byte{0x2a, 0x86, 0x48, 0x86, 0xf7, 0x12, 0x01, 0x02, 0x02}

// secInfo is SecInfo of the name in the current filehandle, its flavours
// encoded in the order the service answers them. From NFSv4.1 on a success
// consumes the current filehandle, and over NFSv4.0 keeps it (RFC 8881
// section 2.6.3.1.1.8, RFC 7530 section 16.31.4).
func (h *Handlers) secInfo(ctx context.Context, r *core.Request, a secinfoArgs) (secinfoRes, error) {
	if err := checkComponent(a.Name); err != nil {
		return secinfoRes{}, err
	}
	res, err := h.flavors(ctx, r, a.Name)
	if err == nil && r.Version >= 1 {
		protocol.ClearFH(r)
	}
	return res, err
}

// secInfoNoName is SecInfo of the current filehandle with an empty name for
// SECINFO_STYLE4_CURRENT_FH and with ".." for SECINFO_STYLE4_PARENT, which
// the service answers as the directory itself and its parent; a success
// consumes the current filehandle (RFC 8881 sections 18.45.3 and
// 2.6.3.1.1.8).
//
// decision: a style that is neither is errBadStyle, NFS4ERR_INVAL, before
// any call, as knfsd answers it (from memory), rather than NFS4ERR_BADXDR
// from the decoder: the arguments are a well-formed uint32, and the value is
// what is wrong. Overturned if a client is seen relying on NFS4ERR_BADXDR.
func (h *Handlers) secInfoNoName(ctx context.Context, r *core.Request, a secinfoNoNameArgs) (secinfoRes, error) {
	var name []byte
	switch a.Style {
	case styleCurrentFH:
	case styleParent:
		name = parent
	default:
		return secinfoRes{}, errBadStyle
	}
	res, err := h.flavors(ctx, r, name)
	if err == nil {
		protocol.ClearFH(r)
	}
	return res, err
}

// flavors is the reply of SecInfo of name in the current filehandle.
func (h *Handlers) flavors(ctx context.Context, r *core.Request, name []byte) (secinfoRes, error) {
	fs, err := h.VFS.SecInfo(ctx, r.Call, r.State.(*protocol.State).Cur.FH, name)
	if err != nil {
		return secinfoRes{}, err
	}
	list, err := secinfoOf(fs)
	if err != nil {
		return secinfoRes{}, err
	}
	return secinfoRes{Ok: &secinfoResOk{Flavors: list}}, nil
}

// secinfoOf is fs as secinfo4s, in fs's order, none added: FlavorNone and
// FlavorSys AUTH_NONE and AUTH_SYS, and FlavorKrb5, FlavorKrb5i and
// FlavorKrb5p RPCSEC_GSS with Kerberos V5, the default quality of protection
// and rpc_gss_svc_none, _integrity and _privacy. A flavour with no NFS
// spelling but NTLM's, or more than maxFlavors, which only a policy naming a
// flavour twice could give, is an error, answered the fault, never an
// encoding the reply cannot hold.
func secinfoOf(fs []vfs.AuthFlavor) ([]secinfo4, error) {
	gss := func(svc uint32) secinfo4 {
		return secinfo4{Flavor: wire.AuthGSS, GSS: rpcsecGSSInfo{OID: secOID{OID: krb5OID}, Service: svc}}
	}
	out := make([]secinfo4, 0, len(fs))
	for _, f := range fs {
		switch f {
		case vfs.FlavorNone:
			out = append(out, secinfo4{Flavor: wire.AuthNone})
		case vfs.FlavorSys:
			out = append(out, secinfo4{Flavor: wire.AuthSys})
		case vfs.FlavorKrb5:
			out = append(out, gss(wire.GSSSvcNone))
		case vfs.FlavorKrb5i:
			out = append(out, gss(wire.GSSSvcIntegrity))
		case vfs.FlavorKrb5p:
			out = append(out, gss(wire.GSSSvcPrivacy))
		case vfs.FlavorNTLM:
			// decision: NTLM is SMB's flavour, with no RPC flavour or GSS-API
			// mechanism an NFS client could use, so it is left out of the
			// list rather than refused: the client is offered what it can
			// meet. Overturned if NTLM gains an NFS spelling.
		default:
			return nil, fmt.Errorf("nfs4: the service answered flavour %d, which has no secinfo4", f)
		}
	}
	if len(out) > maxFlavors {
		return nil, fmt.Errorf("nfs4: %d flavours, past the %d secinfo4 can name apart", len(out), maxFlavors)
	}
	return out, nil
}
