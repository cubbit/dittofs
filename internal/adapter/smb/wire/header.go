// Package wire holds SMB2's codecs: the Direct TCP header that frames each
// message, the SMB2 header in its sync and async forms, a reply's header and
// the ERROR response's body. It is pure: it keeps no state, does no I/O and
// reads nothing but the bytes it is handed (RFC 20 §2.5, §5.1).
//
// Every multi-byte field of an SMB2 message is little-endian (MS-SMB2 2.2);
// the Direct TCP header's length alone is big-endian (MS-SMB2 2.1).
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/cubbit/dittofs/pkg/resources"
)

// The SMB2 header's fields, by offset (MS-SMB2 2.2.1.1, 2.2.1.2).
const (
	offProtocolID    = 0
	offStructureSize = 4
	offCreditCharge  = 6
	offStatus        = 8 // a 3.x request's ChannelSequence and Reserved
	offCommand       = 12
	offCredits       = 14 // CreditRequest in a request, CreditResponse in a reply
	offFlags         = 16
	offNextCommand   = 20
	offMessageID     = 24
	offAsyncID       = 32 // the async form's; the sync form's Reserved and TreeId
	offTreeID        = 36 // the sync form's
	offSessionID     = 40
	offSignature     = 48
)

// ErrUnaddressable is wrapped by every refusal of DecodeHeader that returns
// no header: nothing can be answered, and the connection closes.
var ErrUnaddressable = errors.New("smb: an SMB2 header no reply can be addressed to")

// The refusals that wrap ErrUnaddressable are built once, so a refusal
// allocates nothing.
var (
	errShort      = fmt.Errorf("%w: a message shorter than the 64-byte header", ErrUnaddressable)
	errProtocolID = fmt.Errorf("%w: a protocol ID other than SMB2's, SMB1's included", ErrUnaddressable)
	errCommand    = fmt.Errorf("%w: a command code no SMB2 request carries", ErrUnaddressable)
)

// ErrNextCommand is a NextCommand that is not a step to an 8-byte aligned
// header inside the message: the chain ends at the member carrying it, which
// the stage above tells from a structure flaw by errors.Is, since the two
// refusals need different answers (RFC 22 section 16.5).
var ErrNextCommand = errors.New("smb: a NextCommand that is not a step to an 8-byte aligned header inside the message")

var (
	errStructureSize = errors.New("smb: an SMB2 header whose StructureSize is not 64")
	errChain         = errors.New("smb: a chained reply that does not lie in the buffer")
)

// Header is an SMB2 header, read in place in the message that carries it.
type Header [HeaderLen]byte

// Command is the header's command code.
func (h *Header) Command() uint16 { return binary.LittleEndian.Uint16(h[offCommand:]) }

// Flags is the header's Flags field.
func (h *Header) Flags() uint32 { return binary.LittleEndian.Uint32(h[offFlags:]) }

// NextCommand is the offset of the next member of a chain from this header's
// start, 0 for the last.
func (h *Header) NextCommand() uint32 { return binary.LittleEndian.Uint32(h[offNextCommand:]) }

// StructureSize is the header's StructureSize, 64 in a well-formed header.
func (h *Header) StructureSize() uint16 { return binary.LittleEndian.Uint16(h[offStructureSize:]) }

// CreditCharge is the header's CreditCharge, which a reply carries from its
// request (MS-SMB2 3.3.4.1).
func (h *Header) CreditCharge() uint16 { return binary.LittleEndian.Uint16(h[offCreditCharge:]) }

// Credits is CreditRequest in a request or CreditResponse in a reply.
func (h *Header) Credits() uint16 { return binary.LittleEndian.Uint16(h[offCredits:]) }

// MessageID is the header's MessageId.
func (h *Header) MessageID() uint64 { return binary.LittleEndian.Uint64(h[offMessageID:]) }

// AsyncID is the async form's AsyncId; in the sync form its offset is
// Reserved and the tree ID's.
func (h *Header) AsyncID() uint64 { return binary.LittleEndian.Uint64(h[offAsyncID:]) }

// TreeID is the sync form's TreeId.
func (h *Header) TreeID() uint32 { return binary.LittleEndian.Uint32(h[offTreeID:]) }

// SetTreeID writes the sync form's TreeId, into a reply's header alone: a
// request's bytes are the client's.
func (h *Header) SetTreeID(id uint32) { binary.LittleEndian.PutUint32(h[offTreeID:], id) }

// SessionID is the header's SessionId, which names the session a client looks
// a signed reply up by (MS-SMB2 3.2.5.1.3).
func (h *Header) SessionID() uint64 { return binary.LittleEndian.Uint64(h[offSessionID:]) }

// SetSessionID writes the SessionId.
func (h *Header) SetSessionID(id uint64) { binary.LittleEndian.PutUint64(h[offSessionID:], id) }

// Status is a reply's Status; in a request its offset is ChannelSequence's.
func (h *Header) Status() uint32 { return binary.LittleEndian.Uint32(h[offStatus:]) }

// ChannelSequence is a 3.x request's; an earlier dialect's request holds a reserved
// field there.
func (h *Header) ChannelSequence() uint16 { return binary.LittleEndian.Uint16(h[offStatus:]) }

// Signature is the header's Signature, in place.
func (h *Header) Signature() *[SignatureLen]byte { return (*[SignatureLen]byte)(h[offSignature:]) }

// SetSigned sets SMB2_FLAGS_SIGNED, which a signature covers, so it is set
// before one is computed (MS-SMB2 3.3.4.1.1).
func (h *Header) SetSigned() {
	binary.LittleEndian.PutUint32(h[offFlags:], h.Flags()|FlagSigned)
}

// DecodeHeader returns the SMB2 header at off in msg, as a view of msg's
// bytes. SMB2's header alone is read here: a transform header is unwrapped
// before it (RFC 22 section 4.1), and a message another protocol ID opens has
// no header, an SMB1 NEGOTIATE the server answers included, which
// IsMultiProtocolNegotiate tells (RFC 22 section 3.1). A header is a view into
// msg: it stays valid while msg does, and only SetSigned, a reply's, writes
// into it. A related member runs under the session and tree the caller
// carried from the member before it, whatever its own header holds
// (MS-SMB2 3.3.5.2.7.2), and its reply echoes what that header holds, as
// Samba's does.
// Its body ends where its NextCommand steps to, or at the record's end for a
// last member, so a body decoder stops at the next header rather than reading
// past the member.
//
// A header no reply can be addressed to comes back nil with an error wrapping
// ErrUnaddressable, and its connection closes unanswered (MS-SMB2 3.3.5.2.6,
// RFC 22 §16.5): fewer than 64 bytes at off, a protocol ID other than SMB2's,
// or a command code MS-SMB2 2.2.1.2 does not define. A header that can be
// answered but is malformed comes back with an error that does not wrap it,
// which is answered STATUS_INVALID_PARAMETER: a NextCommand other than 0 that
// is not a multiple of 8, or does not step past this header to a whole header
// inside msg (MS-SMB2 2.2.1.2's subsequent, 8-byte aligned header), and then
// a StructureSize other than 64. NextCommand is judged first: its refusal
// ends the chain, so another refusal must not hide it.
func DecodeHeader(msg []byte, off int) (*Header, error) {
	if off < 0 || len(msg)-off < HeaderLen {
		return nil, errShort
	}
	h := (*Header)(msg[off : off+HeaderLen])
	if binary.LittleEndian.Uint32(h[offProtocolID:]) != ProtocolSMB2 {
		return nil, errProtocolID
	}
	// decision: a command code MS-SMB2 2.2.1.2 does not define closes the
	// connection, though the header is answerable: MS-SMB2 3.3.5.2.6
	// disconnects for it and RFC 22 section 16.5 follows, where v1 answered
	// STATUS_INVALID_PARAMETER and kept the connection. A request carrying
	// SERVER_TO_CLIENT_NOTIFICATION (0x0013) matches no request structure
	// and closes the same way.
	if h.Command() > lastCommand {
		return nil, errCommand
	}
	next := h.NextCommand()
	if next != 0 && (next%8 != 0 || next < HeaderLen || uint64(next) > uint64(len(msg)-off-HeaderLen)) {
		return h, ErrNextCommand
	}
	if h.StructureSize() != HeaderLen {
		return h, errStructureSize
	}

	return h, nil
}

// AppendReply appends to out the header of the reply to req, with status and
// a grant of credits, and returns it. out must not alias req's bytes: the
// copy would write the reply over the request, and a pooled buffer reused
// under a held request changes the header being answered underneath the
// reply.
//
// The reply is req's header with MS-SMB2 3.3.4.4's changes: the status
// written, NextCommand 0 until Chain sets it, SERVER_TO_REDIR set, and the
// grant written as handed. The choice of grant is the answering stage's,
// which knows what the request was put off with - 3.3.4.4 grants no credits
// for a request the server put off with an interim's AsyncId - and this
// codec writes what it is handed.
// Of the request's flags it carries the bits replyFlags'
// decision names - RELATED_OPERATIONS, the priority mask, DFS_OPERATION and
// REPLAY_OPERATION - and not ASYNC_COMMAND, whose reply form belongs to the
// stage that puts a request off with the AsyncId it chose. So it carries
// req's command, credit charge (MS-SMB2 3.3.4.1), bits of its flags, message
// ID and session, and a sync-form request's Reserved and tree ID, which ride
// through as copied, where v1 zeroed the Reserved: the capture's replies back
// the echo. An async-form request's reply has Reserved and TreeId 0, and a
// NEGOTIATE's has TreeId and SessionId 0 whatever its request's, since it runs
// under neither (MS-SMB2 2.2.1.2). SIGNED is cleared and the signature is zero:
// a reply is signed, when it is, after it is encoded. Its StructureSize is 64,
// whatever req's.
func AppendReply(out []byte, req *Header, status uint32, credits uint16) []byte {
	// Read the flags before the append: the append copies the header and the
	// writes below go over those bytes, so the flags are read from the
	// request while it is still the request - out must not alias req's
	// bytes, the caller's contract above.
	flags := req.Flags()
	at := len(out)
	out = append(out, req[:]...)
	r := (*Header)(out[at : at+HeaderLen])
	binary.LittleEndian.PutUint16(r[offStructureSize:], HeaderLen)
	binary.LittleEndian.PutUint32(r[offStatus:], status)
	binary.LittleEndian.PutUint16(r[offCredits:], credits)
	binary.LittleEndian.PutUint32(r[offFlags:], FlagServerToRedir|flags&replyFlags)
	binary.LittleEndian.PutUint32(r[offNextCommand:], 0)
	clear(r[offSignature:])
	// An async-form request's reply is in the sync form, and its Reserved
	// and TreeId are 0: the request has neither, its 8 bytes there being an
	// AsyncId, a value the server creates (MS-SMB2 2.2.1.1), while the sync
	// form's TreeId names the tree connect the command runs under (MS-SMB2
	// 2.2.1.2). Only a nonconforming request gets here: a client sends the
	// async form for a CANCEL alone (MS-SMB2 2.2.1), and a CANCEL is
	// answered nothing (MS-SMB2 3.3.5.16).
	if flags&FlagAsyncCommand != 0 {
		clear(r[offAsyncID:offSessionID])
	}
	if r.Command() == CommandNegotiate {
		clear(r[offTreeID:offSignature])
	}

	return out
}

// AppendAsyncReply is AppendReply for a request put off under asyncID, its
// interim reply and its final one: in the async form, whose AsyncId lies where
// the sync form has its Reserved and TreeId (MS-SMB2 2.2.1.1, 3.3.4.2).
func AppendAsyncReply(out []byte, req *Header, status uint32, credits uint16, asyncID uint64) []byte {
	at := len(out)
	out = AppendReply(out, req, status, credits)
	r := (*Header)(out[at : at+HeaderLen])
	binary.LittleEndian.PutUint32(r[offFlags:], r.Flags()|FlagAsyncCommand)
	binary.LittleEndian.PutUint64(r[offAsyncID:], asyncID)

	return out
}

// AppendBreak appends to out the header of an oplock or a lease break, which no
// request asked for, and returns it: a response whose message ID is all ones, that
// grants no credits and names no tree, under session, 0 for a lease's (MS-SMB2
// 3.3.4.6, 3.3.4.7).
func AppendBreak(out []byte, session uint64) []byte {
	var h Header
	binary.LittleEndian.PutUint32(h[offProtocolID:], ProtocolSMB2)
	binary.LittleEndian.PutUint16(h[offStructureSize:], HeaderLen)
	binary.LittleEndian.PutUint16(h[offCommand:], CommandOplockBreak)
	binary.LittleEndian.PutUint32(h[offFlags:], FlagServerToRedir)
	binary.LittleEndian.PutUint64(h[offMessageID:], math.MaxUint64)
	h.SetSessionID(session)

	return append(out, h[:]...)
}

// AppendError appends to out the SMB2 ERROR response's body with no error
// data, and returns it: its StructureSize of 9, which counts one byte of
// ErrorData whatever ErrorData's length, an ErrorContextCount and a ByteCount
// of 0, and that byte, 0 (MS-SMB2 2.2.2, 3.3.4.4).
func AppendError(out []byte) []byte {
	return append(out,
		9, 0, // StructureSize
		0,          // ErrorContextCount
		0,          // Reserved
		0, 0, 0, 0, // ByteCount
		0, // ErrorData
	)
}

// AppendErrorData appends to out the SMB2 ERROR response's body with data as its
// error data, and returns it: on 3.1.1 inside the one SMB2 ERROR Context that
// says what a dialect before it says bare (MS-SMB2 2.2.2, 2.2.2.1, 3.3.4.4).
func AppendErrorData(out []byte, v uint32, data []byte) []byte {
	n := uint32(len(data)) //nolint:gosec // an error's data is a size or a link, whose own lengths are 16 bits
	e := Encoder{B: out}
	e.Uint16(errorSize)
	if v >= Dialect311 {
		e.Uint8(1) // ErrorContextCount
		e.Zero(1)  // Reserved
		e.Uint32(errorCountLen + errorIDLen + n)
		e.Uint32(n) // ErrorDataLength
		e.Uint32(errorIDDefault)
	} else {
		e.Zero(2) // ErrorContextCount, Reserved
		e.Uint32(n)
	}
	e.Bytes(data)
	return e.B
}

// TooSmall is the error data of STATUS_BUFFER_TOO_SMALL: the least buffer the
// request has to give (MS-SMB2 2.2.2.2).
type TooSmall uint32

// TooSmallLen is the most a TooSmall's ERROR response takes: on 3.1.1, whose
// error context comes before the size.
const TooSmallLen = errorHeadLen + errorCountLen + errorIDLen + tooSmallSize

const tooSmallSize = 4 // the buffer's size

// EncodeError appends the ERROR response's body that says x.
func (x TooSmall) EncodeError(v uint32, out *resources.Buf) {
	out.B = AppendErrorData(out.B, v, binary.LittleEndian.AppendUint32(nil, uint32(x)))
}

// Chain pads the reply at prev in out to a multiple of 8 and, when more is
// true, points it at the member appended after it: its NextCommand becomes
// that step. The pad is a chain's, not the reply's: the record that joins
// replies pads every one of them (RFC 20 section 4.7 joins the members'
// replies into it, and their summed bounds count Chain's padding), while a
// reply sent alone is not padded - the capture's standalone reply, frame
// 127, is its 73 bytes. A chain's last member, which MS-SMB2 2.2.1.2 has end
// with 0, is padded with more false, so the field stays as AppendReply left
// it (MS-SMB2 3.3.4.1.3). The two are separate calls on purpose: core's
// Chain runs between members, the more here, and the last member's pad -
// which nothing between members calls - is the SMB stage's own when its
// record is complete. It returns out.
func Chain(out []byte, prev int, more bool) ([]byte, error) {
	if prev < 0 || len(out)-prev < HeaderLen {
		return out, errChain
	}
	step := (len(out) - prev + 7) &^ 7
	out = append(out, make([]byte, prev+step-len(out))...)
	if more {
		binary.LittleEndian.PutUint32(out[prev+offNextCommand:], uint32(step))
	}

	return out, nil
}
