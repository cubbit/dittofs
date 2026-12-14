package v3

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// nfstime3 is nfstime3 (RFC 1813 section 2.6).
type nfstime3 struct {
	Seconds  uint32
	Nseconds uint32
}

// specdata3 is specdata3: a device's major and minor numbers.
type specdata3 struct {
	Specdata1 uint32
	Specdata2 uint32
}

// fattr3 is fattr3 (RFC 1813 section 2.6).
type fattr3 struct {
	Type   uint32 // ftype3
	Mode   uint32
	Nlink  uint32
	UID    uint32
	GID    uint32
	Size   uint64
	Used   uint64
	Rdev   specdata3
	FSID   uint64
	FileID uint64
	Atime  nfstime3
	Mtime  nfstime3
	Ctime  nfstime3
}

// wccAttr is wcc_attr: the attributes a client compares before a change.
type wccAttr struct {
	Size  uint64
	Mtime nfstime3
	Ctime nfstime3
}

// wccData is wcc_data: pre_op_attr and post_op_attr, each optional data, nil
// where absent.
type wccData struct {
	Before *wccAttr
	After  *fattr3
}

// setUint32 is set_mode3, set_uid3 and set_gid3's arm, and setUint64
// set_size3's, each optional data: nil where the client leaves it unchanged.
type setUint32 struct{ Value uint32 }

type setUint64 struct{ Value uint64 }

// The time_how values that set a time (RFC 1813 section 2.6); DONT_CHANGE is
// 0.
const (
	setToServerTime = 1
	setToClientTime = 2
)

// setTime is set_atime and set_mtime: a time_how past SET_TO_CLIENT_TIME
// selects no arm, so it fails decoding, GARBAGE_ARGS.
type setTime struct {
	How  uint32   `xdr:"union"`
	_    struct{} `xdr:"case=0"` // DONT_CHANGE
	_    struct{} `xdr:"case=1"` // SET_TO_SERVER_TIME
	Time nfstime3 `xdr:"case=2"` // SET_TO_CLIENT_TIME
}

// sattr3 is sattr3 (RFC 1813 section 2.6).
type sattr3 struct {
	Mode  *setUint32
	UID   *setUint32
	GID   *setUint32
	Size  *setUint64
	Atime setTime
	Mtime setTime
}

// nobody is the uid and gid a principal with no NFS spelling shows as, and
// the one a client sends for the anonymous principal (RFC 18 section 4.3).
const nobody = 65534

// errFBig refuses a size past the largest file, 2^63 - 1 bytes, which the
// service's int64 sizes hold: NFS3ERR_FBIG (RFC 1813 section 3.3.2).
var errFBig = errors.New("nfs3: a size past the largest file")

// time3 is t as nfstime3, clamped to its range.
func time3(t time.Time) nfstime3 {
	s, ns := translate.Time32(t)
	return nfstime3{Seconds: s, Nseconds: ns}
}

// newFattr3 is f as fattr3 (RFC 21 section 11.3), its owner and group already
// spelled uid and gid: fileid is the file's Number, never the FileID its
// handle carries; fsid the share's ID folded; nlink a directory's 2 plus its
// subdirectories; and no field carries Version, NFSv3 clients validating by
// ctime and mtime.
func newFattr3(f vfs.File, uid, gid uint32) fattr3 {
	return fattr3{
		Type:   translate.FileType(f.Type),
		Mode:   f.Mode,
		Nlink:  uint32(min(f.LinkCount(), math.MaxUint32)),
		UID:    uid,
		GID:    gid,
		Size:   uint64(max(f.Size, 0)),
		Used:   uint64(max(f.Charged, 0)),
		Rdev:   specdata3{Specdata1: f.Device.Major, Specdata2: f.Device.Minor},
		FSID:   translate.Fold(f.Share),
		FileID: f.Number,
		Atime:  time3(f.Access),
		Mtime:  time3(f.Modify),
		Ctime:  time3(f.Change),
	}
}

// fattr is f as fattr3, its owner and group spelled by the service.
//
// ponytail: two Spell calls per file and no cache in the adapter, whose
// connection keeps nothing but the client record's bytes; the service's
// caches answer. A READDIRPLUS of n entries makes 2n calls. Upgrade with a
// batched Spell when a benchmark shows them.
func (h *Handlers) fattr(ctx context.Context, f vfs.File) (fattr3, error) {
	uid, err := h.spell(ctx, f.Owner, vfs.SchemeUID)
	if err != nil {
		return fattr3{}, err
	}
	gid, err := h.spell(ctx, f.Group, vfs.SchemeGID)
	if err != nil {
		return fattr3{}, err
	}
	return newFattr3(f, uid, gid), nil
}

// spell is p's uid or gid, nobody for a principal with no spelling in the
// scheme. Any other refusal is the call's, which a lookup error other than
// "not found" reaches the client as (RFC 18 section 4.1).
func (h *Handlers) spell(ctx context.Context, p vfs.Principal, as vfs.Scheme) (uint32, error) {
	s, err := h.VFS.Spell(ctx, p, as)
	switch {
	case errors.Is(err, vfs.ErrUnknownPrincipal):
		return nobody, nil
	case err != nil:
		return 0, err
	}
	return s.Num, nil
}

// postOpAttr is post_op_attr from the File a call answered: absent for the
// zero File the service leaves where it may not read the file after a
// committed change.
//
// ponytail: a reply's attributes come only from what its one call answered,
// so a field that would cost another call is absent, which RFC 1813 allows
// for every post_op_attr; the ceiling is a client revalidating more often.
// Fill them with another call when a capture against knfsd shows a client's
// call count rising for want of them.
func (h *Handlers) postOpAttr(ctx context.Context, f vfs.File) (*fattr3, error) {
	if f.ID.IsZero() {
		return nil, nil
	}
	a, err := h.fattr(ctx, f)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// wcc is wcc_data from w: before where the service captured it in the hold
// of the object's accept lock that made the change, a directory's as a
// file's (RFC 17 section 5.7), and after as post_op_attr.
func (h *Handlers) wcc(ctx context.Context, w vfs.WCC) (wccData, error) {
	after, err := h.postOpAttr(ctx, w.After)
	if err != nil {
		return wccData{}, err
	}
	d := wccData{After: after}
	if b := w.Before; b != nil {
		d.Before = &wccAttr{Size: uint64(max(b.Size, 0)), Mtime: time3(b.Modify), Ctime: time3(b.Change)}
	}
	return d, nil
}

// attrsOf is the change s names but its uid and gid, which only the service
// resolves: a mode, a size, and each time as given or the server's. A size
// past the largest file is errFBig, and a client time whose nanoseconds are a
// second or more ErrInvalid; nothing else is refused.
//
// decision: a size past 2^63 - 1 is refused NFS3ERR_FBIG here, before any
// call, as GARBAGE_ARGS is, and never converted to a negative int64; a caller
// the share refuses therefore learns the size was too large before it learns
// it was refused. Judge it after admission if the service comes to take an
// unsigned size.
func attrsOf(s sattr3) (vfs.Attrs, error) {
	var a vfs.Attrs
	if s.Mode != nil {
		a = a.WithMode(s.Mode.Value)
	}
	if s.Size != nil {
		if s.Size.Value > math.MaxInt64 {
			return vfs.Attrs{}, errFBig
		}
		a = a.WithSize(int64(s.Size.Value))
	}
	for _, t := range []struct {
		set    setTime
		now    func(vfs.Attrs) vfs.Attrs
		client func(vfs.Attrs, time.Time) vfs.Attrs
	}{
		{s.Atime, vfs.Attrs.WithAccessNow, vfs.Attrs.WithAccess},
		{s.Mtime, vfs.Attrs.WithModifyNow, vfs.Attrs.WithModify},
	} {
		switch t.set.How {
		case setToServerTime:
			a = t.now(a)
		case setToClientTime:
			at, ok := translate.FromTime32(t.set.Time.Seconds, t.set.Time.Nseconds)
			if !ok {
				return vfs.Attrs{}, fmt.Errorf("nfs3: a time of %d nanoseconds: %w", t.set.Time.Nseconds, vfs.ErrInvalid)
			}
			a = t.client(a, at)
		}
	}
	return a, nil
}

// attrChange is s as the service's change: attrsOf's, then its uid and gid
// resolved through Find, one no record holds being that number's own
// principal, so the file is owned by the bare number; with a directory
// configured it is ErrUnknownPrincipal, which NFSv3 answers NFS3ERR_INVAL.
//
// decision: Find runs before SetAttr admits the call, so with a directory
// configured a caller the share refuses learns whether a uid it names is
// held, INVAL against the refusal; an AUTH_SYS uid is no secret. Overturned
// when AttrChange carries a uid or gid for the service to resolve after
// admission.
func (h *Handlers) attrChange(ctx context.Context, c vfs.Call, s sattr3) (vfs.Attrs, error) {
	a, err := attrsOf(s)
	if err != nil {
		return vfs.Attrs{}, err
	}
	if s.UID != nil {
		p, err := h.VFS.Find(ctx, c, vfs.Spelling{Scheme: vfs.SchemeUID, Num: s.UID.Value})
		if err != nil {
			return vfs.Attrs{}, err
		}
		a = a.WithOwner(p)
	}
	if s.GID != nil {
		p, err := h.VFS.Find(ctx, c, vfs.Spelling{Scheme: vfs.SchemeGID, Num: s.GID.Value})
		if err != nil {
			return vfs.Attrs{}, err
		}
		a = a.WithGroup(p)
	}
	return a, nil
}
