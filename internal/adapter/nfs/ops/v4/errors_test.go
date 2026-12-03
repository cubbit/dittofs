package v4

import (
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Every operation code whose ARGUMENTS XDR names CURRENT_FH reads the
// current filehandle and answers NFS4ERR_MOVED to a move, written by hand
// from the RFCs, not from movedOps: the operations' XDR tables (RFC 8881
// section 18, RFC 7530 section 16, RFC 7862 section 15 and RFC 8276
// section 8.4 for the NFSv4.2 operations served) write /* CURRENT_FH: ... */
// in the arguments of each of these, GETFH, LOOKUPP, READLINK and SAVEFH
// above a void, OPEN's and WANT_DELEGATION's claims over the file they name,
// SECINFO_NO_NAME's own style, RECLAIM_COMPLETE's one_fs, and OPEN_CONFIRM,
// RFC 7530's alone, which 4.1 keeps for 4.0 only. The setters and restorers (PUTFH,
// PUTPUBFH, PUTROOTFH, RESTOREFH, which writes SAVED_FH), the client- and
// session-keeping operations and every code the minor versions do not define
// name none and answer a move with silence.
func TestMovedOpsAreEveryOperationThatReadsTheCurrentFilehandle(t *testing.T) {
	reads := map[uint32]string{
		3: "ACCESS", 4: "CLOSE", 5: "COMMIT", 6: "CREATE", 8: "DELEGRETURN",
		9: "GETATTR", 10: "GETFH", 11: "LINK", 12: "LOCK", 13: "LOCKT",
		14: "LOCKU", 15: "LOOKUP", 16: "LOOKUPP", 17: "NVERIFY", 18: "OPEN",
		19: "OPENATTR", 20: "OPEN_CONFIRM", 21: "OPEN_DOWNGRADE",
		25: "READ", 26: "READDIR", 27: "READLINK", 28: "REMOVE",
		29: "RENAME", 32: "SAVEFH", 33: "SECINFO", 34: "SETATTR",
		37: "VERIFY", 38: "WRITE", 46: "GET_DIR_DELEGATION",
		48: "GETDEVICELIST", 49: "LAYOUTCOMMIT", 50: "LAYOUTGET",
		51: "LAYOUTRETURN", 52: "SECINFO_NO_NAME", 56: "WANT_DELEGATION",
		58: "RECLAIM_COMPLETE", 60: "COPY", 62: "DEALLOCATE", 68: "READ_PLUS",
		69: "SEEK", 71: "CLONE", 72: "GETXATTR", 73: "SETXATTR", 74: "LISTXATTRS",
		75: "REMOVEXATTR",
	}

	table := memberErrors()

	for code := uint32(0); code <= 75; code++ {
		s, reply, _, _ := table.Map(core.ErrMoved, &core.Op{Code: code}, 1)

		name, reading := reads[code]

		if reading {
			if !reply || s != core.Status(wire.NFS4ErrMoved) {
				t.Errorf(
					"op %d (%s) answered %#x, reply %v, want NFS4ERR_MOVED",
					code,
					name,
					uint32(s),
					reply,
				)
			}

			continue
		}

		if reply {
			t.Errorf(
				"op %d, whose XDR names no CURRENT_FH, answered %#x, want no reply",
				code,
				uint32(s),
			)
		}
	}
}

// The refusals the reply budget raises each answer their own status as a
// member's result: a reply past the session's grant NFS4ERR_REP_TOO_BIG, one
// past the slot's cached size NFS4ERR_REP_TOO_BIG_TO_CACHE and a COMPOUND of
// more operations than the session granted NFS4ERR_TOO_MANY_OPS (RFC 8881
// section 15.1.3).
func TestTheBudgetRefusalsHaveTheirStatus(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want uint32
	}{
		{"a reply past the grant", core.ErrReplyTooBig, 10066},
		{"a reply past the cached size", errRepTooBigToCache, 10067},
		{"more operations than granted", errTooManyOps, 10070},
	} {
		s, reply, _, _ := memberErrors().Map(c.err, &core.Op{Code: opSequence}, 1)
		if !reply || uint32(s) != c.want {
			t.Errorf("%s answers status %d, reply %v; want status %d", c.name, s, reply, c.want)
		}
	}
}

// NotYours is NFS4ERR_WRONG_CRED on RECLAIM_COMPLETE alone: RFC 21 section
// 11.5's row for it on every member (NFS4ERR_BAD_STATEID) is yet to join the
// table, and a WRONG_CRED row naming no operation would meet it at equal rank,
// which NewErrorTable refuses.
func TestNotYoursIsWrongCredOnReclaimCompleteAlone(t *testing.T) {
	notYours := &vfs.StateError{Kind: vfs.StateNotYours}
	table := memberErrors()

	s, reply, _, _ := table.Map(notYours, &core.Op{Code: opReclaimComplete}, 1)
	if !reply || s != core.Status(wire.NFS4ErrWrongCred) {
		t.Errorf("RECLAIM_COMPLETE answered %#x, reply %v, want NFS4ERR_WRONG_CRED", uint32(s), reply)
	}

	if s, _, _, _ := table.Map(notYours, &core.Op{Code: 25}, 1); s == core.Status(wire.NFS4ErrWrongCred) {
		t.Errorf("READ answered NFS4ERR_WRONG_CRED, which RFC 21 section 11.5 gives NFS4ERR_BAD_STATEID or NFS4ERR_ACCESS")
	}
}
