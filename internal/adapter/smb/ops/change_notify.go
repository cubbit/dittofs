package ops

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// flagWatchTree has a CHANGE_NOTIFY watch every directory below its own too (MS-SMB2
// 2.2.35).
const flagWatchTree = 0x0001

// The bits of a CHANGE_NOTIFY's completion filter (MS-SMB2 2.2.35).
const (
	notifyFileName    = 0x00000001
	notifyDirName     = 0x00000002
	notifyAttributes  = 0x00000004
	notifySize        = 0x00000008
	notifyLastWrite   = 0x00000010
	notifyLastAccess  = 0x00000020
	notifyCreation    = 0x00000040
	notifyEA          = 0x00000080
	notifySecurity    = 0x00000100
	notifyStreamName  = 0x00000200
	notifyStreamSize  = 0x00000400
	notifyStreamWrite = 0x00000800
)

// The actions an entry of a CHANGE_NOTIFY response names (MS-FSCC 2.7.1).
const (
	actionAdded      = 1
	actionRemoved    = 2
	actionModified   = 3
	actionRenamedOld = 4
	actionRenamedNew = 5
)

// nameChanges is the changes of an entry's name, which a filter asks of files and of
// directories apart.
const nameChanges = vfs.ChangeAddEntry | vfs.ChangeRemove | vfs.ChangeRename

// notifyMasks is the changes that each of a filter's bits selects (RFC 22 §8).
//
// decision: bits that share a ChangeMask over-report: a filter of EA alone also hears
// an attribute change. The client reads again what it is told of, so the cost is one
// more read, where a finer mask would cost every protocol a bit for what one asks.
// Overturned by a client seen to act on the change without reading.
var notifyMasks = []struct {
	bits uint32
	mask vfs.ChangeMask
}{
	{notifyFileName | notifyDirName, nameChanges},
	{notifyAttributes | notifyEA, vfs.ChangeAttrs},
	{notifySize, vfs.ChangeSize},
	{notifyLastWrite | notifyLastAccess | notifyCreation, vfs.ChangeTimes},
	{notifySecurity, vfs.ChangeSecurity},
	{notifyStreamName | notifyStreamSize | notifyStreamWrite, vfs.ChangeStreams},
}

// notifyMask is the changes filter selects. A bit that MS-SMB2 does not name selects
// none, and a filter of no other leaves the request to wait for the open's end
// (MS-SMB2 3.3.5.19).
func notifyMask(filter uint32) (mask vfs.ChangeMask) {
	for _, m := range notifyMasks {
		if filter&m.bits != 0 {
			mask |= m.mask
		}
	}
	return mask
}

// changeNotifyReply is CHANGE_NOTIFY's reply. A request that waits returns it before
// its answer is known, so it points at the response that its changes are then put in. A
// success has one at least.
//
// decision: a STATUS_NOTIFY_ENUM_DIR, which MS-SMB2 3.3.4.4 has sent as a response with
// no entries and not as an error's, writes nothing here: the ERROR body the header
// stage gives every status is the same nine bytes. Overturned if that body comes to
// differ.
type changeNotifyReply struct{ res *wire.ChangeNotifyResponse }

func (x *changeNotifyReply) EncodeWire(v core.Version, out *resources.Buf) error {
	if x == nil || len(x.res.Entries) == 0 {
		return nil
	}
	return x.res.EncodeWire(v, out)
}

func (x *changeNotifyReply) MaxWire(v core.Version) int {
	return new(wire.ChangeNotifyResponse).MaxWire(v)
}

func (x *changeNotifyReply) IsZero() bool { return x.res == nil }

// changeNotifyBound is CHANGE_NOTIFY's Bound: a response of as many bytes of entries as
// the request asks. One that asks more than it may reserves none, since the handler
// refuses it.
func changeNotifyBound(_ *core.Request, a *wire.ChangeNotifyRequest, _ int) (int, bool) {
	if a.OutputBufferLength > maxTransfer {
		return wire.NotifyFixed, true
	}
	return wire.NotifyFixed + int(a.OutputBufferLength), true
}

// changeNotify answers CHANGE_NOTIFY: the changes of the directory its FileId names
// that no earlier request was told of, or those to come, for which it waits (RFC 22
// §8). The open's first request sets what it is told of, for as long as it is open.
func (h *Handlers) changeNotify(ctx context.Context, r *core.Request, a wire.ChangeNotifyRequest) (changeNotifyReply, error) {
	s := r.State.(*protocol.State)
	o, err := openOf(s, wire.FileID{Persistent: a.FileIDPersistent, Volatile: a.FileIDVolatile})
	switch {
	case err != nil:
		return changeNotifyReply{}, err
	case a.OutputBufferLength > maxTransfer || !s.Pays(uint64(a.OutputBufferLength)):
		return changeNotifyReply{}, fmt.Errorf("%w: a CHANGE_NOTIFY that asks %d bytes, past MaxTransactSize or its CreditCharge", core.ErrDecode, a.OutputBufferLength)
	case !o.Directory:
		return changeNotifyReply{}, vfs.ErrNotDir
	case o.Access&vfs.ListDirectory == 0:
		return changeNotifyReply{}, vfs.ErrAccess
	}
	rep := changeNotifyReply{res: new(wire.ChangeNotifyResponse)}
	err = o.Watch.Ask(ctx, r, protocol.NotifyRequest{
		Watch: &watch{
			h: h, call: r.Call, open: o.Watch, filter: a.CompletionFilter, names: s.Tree.Names,
			spec: vfs.WatchSpec{Dir: o.Ref.Handle, Recursive: a.Flags&flagWatchTree != 0, Filter: notifyMask(a.CompletionFilter)},
		},
		Room:    int(a.OutputBufferLength),
		Entries: &rep.res.Entries,
	})
	if err != nil {
		afterCall(s, o, err)
	}
	return rep, err
}

// watches is the watches the adapter holds at the service, by their IDs. Its zero value
// holds none. It is safe for concurrent use.
type watches struct {
	// setting is held to read by each Watch call until its ID is in of. A word of a
	// watch that is not there takes it whole once, and so waits for those calls:
	// the service may tell of a watch before the call that set it has returned.
	setting sync.RWMutex
	of      sync.Map // of *watch, by vfs.WatchID
}

// find is id's watch, nil for one that has ended.
func (ws *watches) find(id vfs.WatchID) *watch {
	w, ok := ws.of.Load(id)
	if !ok {
		ws.setting.Lock()
		w, ok = ws.of.Load(id)
		ws.setting.Unlock()
	}
	if !ok {
		return nil
	}
	return w.(*watch)
}

// client is every watch of client's, one that a Watch call is setting included.
//
// ponytail: it walks every watch the server holds, for a client whose state was
// released. Index them by client if a profile shows the walk.
func (ws *watches) client(client vfs.ClientID) []*watch {
	ws.setting.Lock()
	defer ws.setting.Unlock()
	var of []*watch
	for _, w := range ws.of.Range {
		if w := w.(*watch); w.call.Client == client {
			of = append(of, w)
		}
	}
	return of
}

// watch is an open's watch of its directory, a protocol.Watch.
type watch struct {
	h      *Handlers
	call   vfs.Call // its request's
	spec   vfs.WatchSpec
	open   *protocol.OpenWatch
	filter uint32       // its request's completion filter
	names  vfs.NameRule // how its share spells file names

	id vfs.WatchID // set by Start
}

func (w *watch) Start(ctx context.Context) (err error) {
	ws := &w.h.watches
	ws.setting.RLock()
	defer ws.setting.RUnlock()
	if w.id, err = w.h.VFS.Watch(ctx, w.call, w.spec); err == nil {
		ws.of.Store(w.id, w)
	}
	return err
}

// Stop succeeds whatever the service answers but an error that waiting may clear: a
// watch it does not have ended with its directory, or its client.
func (w *watch) Stop(ctx context.Context) {
	repeat(ctx, func() bool { return !held(w.h.VFS.Unwatch(ctx, w.call, w.id)) })
}

func (w *watch) Forget() { w.h.watches.of.Delete(w.id) }

// Notify passes the service's changes of the watch id on to its open, as SMB reports
// them.
func (h *Handlers) Notify(id vfs.WatchID, changes []vfs.Change) {
	w := h.watches.find(id)
	if w == nil {
		return
	}
	var entries []wire.FileNotifyInformation
	var why error
	for _, c := range changes {
		switch {
		case c.What&vfs.ChangeDeletePending != 0:
			why = vfs.ErrDeletePending
		case c.What&vfs.ChangeEnumerate != 0:
			why = protocol.ErrNotifyEnumDir
		default:
			entries = append(entries, w.entries(c)...)
		}
	}
	for i := range entries {
		if entries[i].Size() > entries[i].MaxWire(0) { // a path too long to be told
			why = protocol.ErrNotifyEnumDir
		}
	}
	if why != nil {
		entries = nil
	}
	w.open.Tell(w, entries, why, h.Changes)
}

// entries is c as the watch's client is told of it: nothing for a name a listing hides,
// nor for the name of a file where it asked for directories' alone, or the other way
// round (RFC 22 §8).
func (w *watch) entries(c vfs.Change) []wire.FileNotifyInformation {
	name, shown := w.spelled(c.Name)
	action := uint32(actionModified)
	if c.What&nameChanges != 0 {
		bit := uint32(notifyFileName)
		if c.Dir {
			bit = notifyDirName
		}
		if w.filter&bit == 0 {
			return nil
		}
	}
	switch {
	case c.What&vfs.ChangeAddEntry != 0:
		action = actionAdded
	case c.What&vfs.ChangeRemove != 0:
		action = actionRemoved
	case c.What&vfs.ChangeRename != 0:
		to, toShown := w.spelled(c.To)
		switch {
		case shown && toShown:
			return []wire.FileNotifyInformation{{Action: actionRenamedOld, FileName: name}, {Action: actionRenamedNew, FileName: to}}
		case toShown:
			name, shown, action = to, true, actionAdded
		default:
			action = actionRemoved
		}
	}
	if !shown {
		return nil
	}
	return []wire.FileNotifyInformation{{Action: action, FileName: name}}
}

// spelled is path, one from the directory watched, as SMB spells it, and false where a
// listing hides a name in it (RFC 22 §12.3).
func (w *watch) spelled(path []byte) (string, bool) {
	var names []string
	for part := range bytes.SplitSeq(path, []byte("/")) {
		name, shown := translate.NameToSMB(part, w.names)
		if !shown {
			return "", false
		}
		names = append(names, name)
	}
	return strings.Join(names, `\`), true
}
