package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// queryInfoRequest is MS-SMB2 2.2.37's QUERY_INFO request. Its Input is the
// names a query for extended attributes lists.
//
// decision: an Input that lies outside the message is refused whatever the
// class asked, as Samba refuses it, where MS-SMB2 3.3.5.20 has a server look at
// its length only for the classes that take one. Overturned if a client is
// found that leaves the length of an Input it does not send.
type queryInfoRequest struct {
	_                     uint16 `smb2:"size=41,empty"`
	InfoType              uint8
	Class                 uint8
	OutputBufferLength    uint32
	_                     uint16 `smb2:"name=InputBufferOffset"`
	_                     uint16
	_                     uint32 `smb2:"name=InputBufferLength"`
	AdditionalInformation uint32
	Flags                 uint32
	Persistent            uint64
	Volatile              uint64
	Input                 []byte `smb2:"offset=InputBufferOffset,len=InputBufferLength,max=8388608"`
}

// queryInfoResponse is MS-SMB2 2.2.38's QUERY_INFO response.
type queryInfoResponse struct {
	_    uint16 `smb2:"size=9,empty"`
	_    uint16 `smb2:"name=OutputBufferOffset"`
	_    uint32 `smb2:"name=OutputBufferLength"`
	Info []byte `smb2:"offset=OutputBufferOffset,len=OutputBufferLength,max=8388608,align=8"`
}

// queryInfoLen is the length of a queryInfoResponse before its information.
const queryInfoLen = 8

// queryInfoAnswer is what a QUERY_INFO is answered: its response, or the size of
// the buffer that would take it, which its status goes out with.
type queryInfoAnswer struct {
	queryInfoResponse
	Need wire.TooSmall
}

// EncodeWire appends the one x holds.
func (x *queryInfoAnswer) EncodeWire(v uint32, out *resources.Buf) error {
	switch {
	case x == nil:
		return nil
	case x.Need != 0:
		x.Need.EncodeError(v, out)
		return nil
	}
	return x.queryInfoResponse.EncodeWire(v, out)
}

// IsZero reports whether x holds neither.
func (x *queryInfoAnswer) IsZero() bool { return x.Need == 0 && x.queryInfoResponse.IsZero() }

// codeUnit is the length of a UTF-16 code unit, which no cut parts.
const codeUnit = 2

// The InfoTypes of a QUERY_INFO (MS-SMB2 2.2.37).
const (
	infoFile     = 1
	infoVolume   = 2
	infoSecurity = 3
	infoQuota    = 4
)

// The refusals of a QUERY_INFO that are its own.
var (
	errInfoClass = errors.New("smb: no such information class")
	errInfoRoom  = errors.New("smb: a buffer shorter than the information's fixed part")
	errInfoNone  = errors.New("smb: the client's buffer takes no entry of the list") // a failure, unlike errInfoCut: its reply is an ERROR response
)

// information is what a class answers: one of wire's structures.
type information interface {
	EncodeWire(v uint32, out *resources.Buf) error
}

// infoClass is how QUERY_INFO answers one information class.
type infoClass struct {
	least int        // the length of its fixed part, the shortest buffer it takes
	most  int        // the longest it answers, which bounds what the reply reserves
	since uint32     // the first dialect that has it, 0 for every one
	right vfs.Access // what the open must have been granted (MS-SMB2 3.3.5.20.1)
	whole bool       // whether an answer the buffer does not take is refused with its size, and not cut
	run   func(query, context.Context) (information, error)
}

// bounded is one of wire's structures, which knows the most it takes there.
type bounded interface{ MaxWire(v uint32) int }

// longest is the most i takes, whatever the dialect.
func longest(i bounded) int { return i.MaxWire(wire.Dialect311) }

// fixed is a class whose information is i, always as long.
func fixed(i bounded, run func(query, context.Context) (information, error)) infoClass {
	return infoClass{least: longest(i), most: longest(i), run: run}
}

// asking is c for an open that was granted right.
func (c infoClass) asking(right vfs.Access) infoClass {
	c.right = right
	return c
}

// from is c for the dialects from v on.
func (c infoClass) from(v uint32) infoClass {
	c.since = v
	return c
}

// classes is the information classes of one InfoType: those it answers, and the
// ranges of the numbers MS-FSCC documents.
type classes struct {
	served     map[uint8]infoClass
	documented [][2]uint8
}

// infoTypes is the InfoTypes QUERY_INFO answers.
var infoTypes = map[uint8]classes{
	infoFile:   {fileClasses, [][2]uint8{{1, 29}, {31, 40}, {44, 46}, {48, 48}, {50, 50}, {54, 54}, {59, 60}, {64, 65}, {78, 81}}},
	infoVolume: {volumeClasses, [][2]uint8{{1, 11}}},
}

// classOf is how class of InfoType kind is answered at dialect v. A class
// MS-FSCC documents and this server does not answer is ErrNotSupported, and one
// it does not is errInfoClass (MS-SMB2 3.3.5.20.1, 3.3.5.20.2).
func classOf(kind, class uint8, v uint32) (infoClass, error) {
	if kind == infoSecurity {
		return securityQuery, nil
	}
	t, ok := infoTypes[kind]
	if !ok {
		if kind == infoQuota {
			return infoClass{}, fmt.Errorf("%w: QUERY_INFO of InfoType %d", core.ErrNotSupported, kind)
		}
		return infoClass{}, fmt.Errorf("%w: InfoType %d", core.ErrDecode, kind)
	}
	if c, ok := t.served[class]; ok && v >= c.since {
		return c, nil
	}
	for _, r := range t.documented {
		if r[0] <= class && class <= r[1] {
			return infoClass{}, fmt.Errorf("%w: class %d of InfoType %d", core.ErrNotSupported, class, kind)
		}
	}
	return infoClass{}, fmt.Errorf("%w: class %d of InfoType %d", errInfoClass, class, kind)
}

// query is one QUERY_INFO as its class sees it.
type query struct {
	vfs  vfs.Service
	call vfs.Call
	s    *protocol.State
	open protocol.Open
	req  *queryInfoRequest
	v    uint32

	h      *Handlers // whose reply budget charge charges
	beside *besideReply
}

// besideReply is what a class's answer holds beside the reply that carries it.
type besideReply struct {
	length int // the answer's as encoded, 0 where its class does not say
	cost   resources.Reservation
}

// smallAnswer is the longest answer whose values and encoding the overhead
// charged with every reply covers (RFC 24 §3.1).
const smallAnswer = 4 << 10

// charge charges the reply budget for an answer of n bytes beside its reply:
// its values as read and the answer as encoded, before either is there. A
// second charge takes the first's place.
func (q query) charge(ctx context.Context, n int) error {
	q.beside.cost.Release()
	q.beside.length = n
	if n <= smallAnswer {
		return nil
	}
	cost, err := q.h.chargeBeside(ctx, q.call, 2*int64(n))
	q.beside.cost = cost
	return err
}

// queryInfoBound is the most a QUERY_INFO's reply takes: what its class answers,
// up to what the client takes, or the ERROR response that says what it would
// have to take. A request the handler refuses reserves no information.
func queryInfoBound(r *core.Request, a *queryInfoRequest, _ int) (int, bool) {
	c, err := classOf(a.InfoType, a.Class, r.Version)
	if err != nil || a.OutputBufferLength > maxTransfer {
		return queryInfoLen, true
	}
	return max(queryInfoLen+int(min(int64(c.most), int64(a.OutputBufferLength))), wire.TooSmallLen), true
}

// queryInfo answers QUERY_INFO (MS-SMB2 3.3.5.20): the information of one class
// about an open's file or the volume that holds it, cut to the client's buffer
// where that takes the fixed part and not the name after it. A security
// descriptor is never cut (MS-SMB2 3.3.5.20.3).
//
// ponytail: a buffer too short for the fixed part is answered with no error
// data, where SMB 3.1.1 has an empty error context say so. Add it with the
// first error whose client reads one.
//
// ponytail: an answer is encoded beside the reply that carries it, which its
// class charges where it can pass smallAnswer. Encode into the reply's own buffer
// once a profile shows the copy.
func (h *Handlers) queryInfo(ctx context.Context, r *core.Request, a queryInfoRequest) (queryInfoAnswer, error) {
	s := r.State.(*protocol.State)
	o, err := openOf(s, wire.FileID{Persistent: a.Persistent, Volatile: a.Volatile})
	if err != nil {
		return queryInfoAnswer{}, err
	}
	if o.Pipe != nil {
		return queryInfoAnswer{}, fmt.Errorf("%w: a QUERY_INFO on a named pipe", core.ErrNotSupported)
	}
	if a.OutputBufferLength > maxTransfer || !s.Pays(max(uint64(len(a.Input)), uint64(a.OutputBufferLength))) {
		return queryInfoAnswer{}, fmt.Errorf("%w: a QUERY_INFO of %d bytes, past MaxTransactSize or its CreditCharge", core.ErrDecode, a.OutputBufferLength)
	}
	c, err := classOf(a.InfoType, a.Class, r.Version)
	if err != nil {
		return queryInfoAnswer{}, err
	}
	if o.Access&c.right != c.right {
		return queryInfoAnswer{}, fmt.Errorf("%w: class %d through an open granted %#x", vfs.ErrAccess, a.Class, o.Access)
	}
	room := int(a.OutputBufferLength)
	if room < c.least {
		return queryInfoAnswer{}, fmt.Errorf("%w: %d bytes for class %d", errInfoRoom, room, a.Class)
	}
	var beside besideReply
	defer beside.cost.Release()
	info, err := c.run(query{vfs: h.VFS, call: r.Call, s: s, open: o, req: &a, v: r.Version, h: h, beside: &beside}, ctx)
	if err != nil && !errors.Is(err, errInfoCut) {
		return queryInfoAnswer{}, afterCall(s, o, err)
	}
	out := resources.Buf{B: make([]byte, 0, beside.length)}
	if bad := info.EncodeWire(r.Version, &out); bad != nil {
		return queryInfoAnswer{}, bad
	}
	need := len(out.B)
	if need > room && c.whole {
		s.OwnBody = true
		return queryInfoAnswer{Need: wire.TooSmall(need)}, fmt.Errorf("%w: %d bytes for %d", errDescriptorRoom, room, need) //nolint:gosec // at most MaxDescriptor
	}
	if need > room {
		out.B, err = out.B[:room-room%codeUnit], errInfoCut
	}
	s.OwnBody = err != nil && len(out.B) > 0 // cut, and with something to show
	return queryInfoAnswer{queryInfoResponse: queryInfoResponse{Info: out.B}}, err
}
