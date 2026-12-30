package smb_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// rightToDelete is DELETE (MS-SMB2 2.2.13.1.1).
const rightToDelete = vfs.Access(0x00010000)

// hearsSoon is hears for a change the service holds until its next sweep, as it does
// each one that follows a watch's first closely.
func (w *watched) hearsSoon(t *testing.T, q smbclient.Request, want ...string) {
	t.Helper()
	w.answers(t, w.swept(t), q, want...)
}

// swept is the next reply, the service's clock moved a sweep at a time until it comes.
func (w *watched) swept(t *testing.T) reply {
	t.Helper()
	type read struct {
		rs  []reply
		err error
	}
	came := make(chan read, 1)
	ctx := within(t)
	go func() {
		rs, err := w.Read(ctx)
		came <- read{rs, err}
	}()
	for {
		select {
		case r := <-came:
			if r.err != nil || len(r.rs) != 1 || !w.Signed(r.rs[0]) {
				t.Fatalf("the client was sent %+v, %v; want one signed reply", r.rs, r.err)
			}
			return r.rs[0]
		case <-time.After(5 * time.Millisecond):
			w.mem.Clock.Advance(memory.SweepEvery)
		}
	}
}

// What a caller of another protocol does in a directory is told to a client that
// waits, spelled as a listing spells it, and what a listing hides is not (RFC 22 §8,
// §12.3), nor is a change below the directory, which the client did not ask for. Catches
// a server that reports its own changes alone, a name the client can't open, one that
// shows a file no listing does, and a tree watched for every client.
func TestAChangeIsTold(t *testing.T) {
	const hidden = "a\xff" // no UTF-8
	w := watch(t)
	var sub vfs.Handle
	renames := func(from, to string) func(*testing.T) {
		return func(t *testing.T) {
			if _, err := w.mem.Rename(t.Context(), w.admin, vfs.Target{H: w.dir}, []byte(from), w.dir, []byte(to), false); err != nil {
				t.Fatal(err)
			}
		}
	}
	makes := func(names ...string) func(*testing.T) {
		return func(t *testing.T) {
			for _, n := range names {
				w.makes(t, w.dir, n, vfs.CreateRegular)
			}
		}
	}
	for name, tc := range map[string]struct {
		before, change func(t *testing.T)
		want           []string
	}{
		"a new file": {change: makes("new"), want: []string{"1 new"}},
		"a file removed": {before: makes("old"), change: func(t *testing.T) {
			if _, err := w.mem.Unlink(t.Context(), w.admin, vfs.Target{H: w.dir}, []byte("old")); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"2 old"}},
		"a file renamed":                   {before: makes("old"), change: renames("old", "new"), want: []string{"4 old", "5 new"}},
		"a name Windows reserves":          {change: makes("a:b"), want: []string{"1 a\uf022b"}},
		"a hidden name, then a shown one":  {change: makes(hidden, "shown"), want: []string{"1 shown"}},
		"a hidden name renamed to a shown": {before: makes(hidden), change: renames(hidden, "shown"), want: []string{"1 shown"}},
		"a shown name renamed to a hidden": {before: makes("shown"), change: renames("shown", hidden), want: []string{"2 shown"}},
		"a change below, then one in it": {before: func(t *testing.T) { sub = w.makes(t, w.dir, "sub", vfs.CreateDir) }, change: func(t *testing.T) {
			w.makes(t, sub, "f", vfs.CreateRegular)
			w.makes(t, w.dir, "shown", vfs.CreateRegular)
		}, want: []string{"1 shown"}},
	} {
		t.Run(name, func(t *testing.T) {
			w.dir = w.makes(t, w.mem.Store.Root, name, vfs.CreateDir)
			w.ref, w.id = w.lists(t, w.dir)
			if tc.before != nil {
				tc.before(t)
			}
			q := w.waitsFor(t, fileNames|dirNames)
			tc.change(t)
			w.hearsSoon(t, q, tc.want...)
		})
	}
}

// A share with the windows name rule stores a name that Windows reserves as it shows it,
// so the change of one is told by that rule. Catches a name spelled by another share's
// rule, by which no listing shows it.
func TestAChangeIsToldByItsSharesNameRule(t *testing.T) {
	d := adapter.Deps{Budgets: newBudgets()}
	adaptertest.CheckLeaks(t, d.Budgets)
	mem := memory.WithPasswordUpcase(t, password)
	d.VFS = mem
	w := watchOver(t, d, mem)
	q := w.waitsFor(t, fileNames)
	w.makes(t, w.dir, "a:b", vfs.CreateRegular)
	w.hears(t, q, "1 a\uf022b")
}

// A request that asks for the tree is told of a change below its directory, by its path
// from there. Catches a flag not passed on, and a path in the slashes of the store.
func TestAChangeBelowIsTold(t *testing.T) {
	w := watch(t)
	sub := w.makes(t, w.dir, "sub", vfs.CreateDir)
	q := w.waits(t, w.request(watchTree, oneCreditPays, fileNames))
	w.makes(t, sub, "a?", vfs.CreateRegular)
	w.hears(t, q, "1 sub\\a\uf025")
}

// A filter of files' names or of directories' alone hears of no other, and of every
// other kind of change whichever it is of. Each change has its action (RFC 22 §8,
// MS-FSCC 2.7.1). Catches a mask that can't tell the two apart, a filter of one kind
// that drops changes of attributes, and two actions swapped.
func TestWhatAFilterSelects(t *testing.T) {
	change := func(what vfs.ChangeMask, name string, dir bool) vfs.Change {
		return vfs.Change{What: what, Name: []byte(name), Dir: dir}
	}
	renamed := func(dir bool) vfs.Change {
		return vfs.Change{What: vfs.ChangeRename, Name: []byte("r"), To: []byte("s"), Dir: dir}
	}
	w := watch(t)
	all := []vfs.Change{
		change(vfs.ChangeAddEntry, "file", false), change(vfs.ChangeAddEntry, "dir", true),
		change(vfs.ChangeRemove, "file", false), change(vfs.ChangeRemove, "dir", true),
		renamed(false), renamed(true),
		change(vfs.ChangeAttrs, "file", false), change(vfs.ChangeAttrs|vfs.ChangeSecurity, "dir", true),
	}
	for name, tc := range map[string]struct {
		filter uint32
		want   []string
	}{
		"files' names":            {fileNames | attributes, []string{"1 file", "2 file", "4 r", "5 s", "3 file", "3 dir"}},
		"directories' names":      {dirNames | attributes, []string{"1 dir", "2 dir", "4 r", "5 s", "3 file", "3 dir"}},
		"the names of both kinds": {fileNames | dirNames | attributes, []string{"1 file", "1 dir", "2 file", "2 dir", "4 r", "5 s", "4 r", "5 s", "3 file", "3 dir"}},
	} {
		t.Run(name, func(t *testing.T) {
			w.ref, w.id = w.lists(t, w.dir)
			q := w.waitsFor(t, tc.filter)
			w.says(t, all...)
			w.hears(t, q, tc.want...)
		})
	}
	t.Run("nothing at first", func(t *testing.T) {
		w.ref, w.id = w.lists(t, w.dir)
		q := w.waitsFor(t, fileNames)
		w.says(t, all[1], all[3])
		w.says(t, all[0])
		w.hears(t, q, "1 file")
	})
}

// An open's first request sets what the service watches, and its later ones share that
// watch whatever they ask: the changes between two are the second's, told at once, in
// their order, past what the reply of one that waits could hold. Catches a watch that
// ends with the first reply, a second one for each request, and changes lost between
// two.
func TestRequestsShareTheirOpensWatch(t *testing.T) {
	w := watch(t)
	q := w.waits(t, w.request(watchTree, oneCreditPays, fileNames))
	want := vfs.WatchSpec{Dir: w.ref.Handle, Recursive: true, Filter: vfs.ChangeAddEntry | vfs.ChangeRemove | vfs.ChangeRename}
	if n, _, spec := w.calls.last(); n != 1 || !reflect.DeepEqual(spec, want) {
		t.Fatalf("the service set %d watches, the last %+v; want one, %+v", n, spec, want)
	}
	w.says(t, added("first"))
	w.hears(t, q, "1 first")
	var told []string
	for i := range 200 {
		name := fmt.Sprintf("%03d%s", i, strings.Repeat("x", 97))
		w.says(t, added(name))
		told = append(told, "1 "+name)
	}
	q = w.request(0, oneCreditPays, dirNames)
	w.sends(t, q)
	w.hears(t, q, told...)
	if n := w.handlers.Changes.Reserved(); n != 0 {
		t.Errorf("%d bytes are charged for changes that were told", n)
	}
	w.keeps(t, 1)
}

// The requests of one open that wait are answered in the order they came, one for each
// word of the service. Two that come at once share one watch. Catches answers out of
// order, one change told to every request, and a watch each.
func TestRequestsAreAnsweredInTheirOrder(t *testing.T) {
	w := watch(t)
	first, second := w.waitsFor(t, everyKind), w.waitsFor(t, everyKind)
	w.says(t, added("a"))
	w.hears(t, first, "1 a")
	w.says(t, added("b"))
	w.hears(t, second, "1 b")
	w.keeps(t, 1)

	w.ref, w.id = w.lists(t, w.dir)
	w.sends(t, w.request(0, oneCreditPays, everyKind), w.request(0, oneCreditPays, everyKind))
	for waiting := 0; waiting < 2; {
		for _, r := range recv(t, w.Client) {
			if r.Status != statusPending {
				t.Fatalf("a request with nothing to tell was answered %+v", r)
			}
			waiting++
		}
	}
	w.says(t, added("c"))
	w.says(t, added("d"))
	w.replies(t, 2)
	w.keeps(t, 2)
}

// A CANCEL ends its request and leaves the watch and the requests on either side of it:
// the changes after it are theirs. Catches a cancel that ends the watch, or another
// request.
func TestACancelLeavesTheWatch(t *testing.T) {
	w := watch(t)
	first, second, third := w.waitsFor(t, everyKind), w.waitsFor(t, everyKind), w.waitsFor(t, everyKind)
	send(t, w.Client, w.cancel(second))
	w.ends(t, statusCancelled, second)
	w.says(t, added("a"))
	w.hears(t, first, "1 a")
	w.says(t, added("b"))
	w.hears(t, third, "1 b")
	w.keeps(t, 1)
}

// Changes that can't all be told are told none of: the client is to list the directory
// again, and hears of what comes after. That is so where they don't fit the client's
// buffer, or the reply of a request that waits, where the service or the server has
// lost some, and whether or not a request waits for them (RFC 22 §8). Catches a list
// cut short, changes kept without bound, and a client that hears nothing more.
func TestMoreChangesThanCanBeTold(t *testing.T) {
	const long = 32767 // the characters of the longest name
	enumerate := vfs.Change{What: vfs.ChangeEnumerate}
	for name, tc := range map[string]struct {
		waits bool   // a request waits as they come
		room  uint32 // what the request answered takes
		says  []vfs.Change
		kept  bool // they are kept until that request comes
	}{
		"past the buffer of one that waits": {true, 15, []vfs.Change{added("a")}, false},
		"past the buffer of the next one":   {false, 31, []vfs.Change{added("a"), added("b")}, true},
		"past the reply of one that waits":  {true, oneCreditPays, []vfs.Change{added(strings.Repeat("a", 4000))}, false},
		"no buffer":                         {true, 0, []vfs.Change{added("a")}, false},
		"lost by the service, one waits":    {true, oneCreditPays, []vfs.Change{enumerate}, false},
		"lost by the service, none waits":   {false, oneCreditPays, []vfs.Change{enumerate}, false},
		"lost by the service among others":  {false, oneCreditPays, []vfs.Change{added("a"), enumerate}, false},
		"lost among others, one waits":      {true, oneCreditPays, []vfs.Change{added("a"), enumerate}, false},
		"more than the first request took":  {false, oneCreditPays, []vfs.Change{added(strings.Repeat("a", long)), added("b")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := watch(t)
			w.handlers.Changes = resources.NewBudget("notify", 64<<20)
			q := w.waitsFor(t, everyKind) // which sets the watch
			w.says(t, added("before"))
			w.hears(t, q, "1 before")
			q = w.request(0, tc.room, everyKind)
			if tc.waits {
				w.waits(t, q)
			}
			w.says(t, tc.says...)
			if n := w.handlers.Changes.Reserved(); (n != 0) != tc.kept {
				t.Errorf("%d bytes are charged; want the charge of changes that are kept, %t, and of no other", n, tc.kept)
			}
			if !tc.waits {
				w.says(t, added("after what was lost"))
				w.sends(t, q)
			}
			w.ends(t, statusNotifyEnumDir, q)
			w.keeps(t, 1)
		})
	}
}

// A path longer than a name may be is told to no client, however much its buffer takes:
// it is to list the tree again. Catches an entry no client can read.
func TestAPathTooLongToBeTold(t *testing.T) {
	const longest = 32767 // the characters of a name
	w := watch(t)
	w.handlers.Changes = resources.NewBudget("notify", 64<<20)
	asks := func() smbclient.Request {
		q := w.request(watchTree, 2*oneCreditPays, everyKind)
		q.Charge = 2
		w.NextID++ // the message ID the second credit pays for
		return q
	}
	q := w.waits(t, asks()) // which sets the watch, and what it tells at most
	w.says(t, added("before"))
	w.hears(t, q, "1 before")
	w.says(t, added(strings.Repeat("a", longest+1)))
	q = asks()
	w.sends(t, q)
	w.ends(t, statusNotifyEnumDir, q)
}

// An open's first request bounds what every later one is told, for as long as its watch
// lasts: after one with no room for a change each is answered STATUS_NOTIFY_ENUM_DIR,
// whatever its own room and whether or not it waits, and nothing is kept for it. The
// watch set after the directory's mark is bounded by its own first request (RFC 22 §8).
// Catches each request measured alone, where Windows takes the first one's buffer, and
// a bound that outlives its watch.
func TestTheFirstRequestBoundsTheLaterOnes(t *testing.T) {
	w := watch(t)
	q := w.waits(t, w.request(0, 1, everyKind))
	w.says(t, added("a"))
	w.ends(t, statusNotifyEnumDir, q)

	q = w.waitsFor(t, everyKind)
	w.says(t, added("b"))
	w.ends(t, statusNotifyEnumDir, q)

	w.says(t, added("c"))
	if n := w.handlers.Changes.Reserved(); n != 0 {
		t.Errorf("%d bytes are charged for a change no request can be told", n)
	}
	q = w.request(0, oneCreditPays, everyKind)
	w.sends(t, q)
	w.ends(t, statusNotifyEnumDir, q)

	w.says(t, vfs.Change{What: vfs.ChangeDeletePending})
	q = w.request(0, oneCreditPays, everyKind)
	w.sends(t, q)
	w.ends(t, statusDeletePending, q)
	q = w.waitsFor(t, everyKind)
	w.says(t, added("d"))
	w.hears(t, q, "1 d")
	w.keeps(t, 2)
}

// The service drops the changes of a busy directory past 64 between two sweeps, and its
// client is told to list it again, whatever its filter. Catches a word of that dropped
// as one no filter names, and changes lost in silence.
func TestABusyDirectoryIsListedAgain(t *testing.T) {
	w := watch(t)
	q := w.waitsFor(t, fileNames)
	w.makes(t, w.dir, "first", vfs.CreateRegular)
	w.hears(t, q, "1 first")
	for i := range 70 {
		w.makes(t, w.dir, fmt.Sprint(i), vfs.CreateRegular)
	}
	q = w.waitsFor(t, fileNames)
	if r := w.swept(t); r.ID != q.ID || r.Status != statusNotifyEnumDir || !slices.Equal(r.Body, errorBody) {
		t.Errorf("70 changes at once were answered %+v, want STATUS_NOTIFY_ENUM_DIR with none", r)
	}
}

// The changes kept for every open of the node share one cap. The open whose change
// would pass it loses its own, and no other's (RFC 22 §8). Catches a node filled by the
// directories nobody asks about, and one open that empties another's.
func TestTheChangesKeptShareACap(t *testing.T) {
	const each = 16 // an entry of a name of one character
	w := watch(t)
	w.handlers.Changes = resources.NewBudget("notify", 3*each)
	settle := func(t *testing.T) wire.FileID {
		t.Helper()
		_, w.id = w.lists(t, w.dir)
		q := w.waitsFor(t, everyKind)
		w.says(t, added("before"))
		w.hears(t, q, "1 before")
		return w.id
	}
	one := settle(t)
	w.says(t, added("a"), added("b"))
	settle(t)
	w.says(t, added("c"))
	w.says(t, added("d"))
	q := w.request(0, oneCreditPays, everyKind)
	w.sends(t, q)
	w.ends(t, statusNotifyEnumDir, q)
	w.id = one
	q = w.request(0, oneCreditPays, everyKind)
	w.sends(t, q)
	w.hears(t, q, "1 a", "1 b")
	if n := w.handlers.Changes.Reserved(); n != 0 {
		t.Errorf("%d bytes are charged with nothing kept", n)
	}
}

// A request that waits keeps a reply of 4 KiB, which holds the changes said to fit it
// whole, signed, encrypted or after another reply, and not one byte more. Catches a
// reply the changes don't fit, which is answered as a fault, and one cut short.
func TestWhatFitsTheReplyOfARequestThatWaits(t *testing.T) {
	// The longest name of one entry that fits: 12 bytes, then two for each character, to
	// a multiple of 4.
	const longest = (protocol.ParkedNotifyRoom&^3 - 12) / 2
	for name, tc := range map[string]struct{ seal, chained bool }{
		"signed":                {},
		"encrypted":             {seal: true},
		"signed, in a chain":    {chained: true},
		"encrypted, in a chain": {seal: true, chained: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := watch(t)
			w.Seal = tc.seal
			waits := func(t *testing.T) smbclient.Request {
				t.Helper()
				if !tc.chained {
					return w.waitsFor(t, everyKind)
				}
				q := w.on(cmdUnserved, empty...)
				last := w.request(0, oneCreditPays, everyKind)
				send(t, w.Client, w.Encode(q, last))
				if rs := recv(t, w.Client); len(rs) != 2 || rs[1].ID != last.ID || rs[1].Status != statusPending {
					t.Fatalf("a chain whose last request waits was answered %+v", rs)
				}
				return last
			}
			q := waits(t)
			w.says(t, added(strings.Repeat("a", longest)))
			w.hears(t, q, "1 "+strings.Repeat("a", longest))
			q = waits(t)
			w.says(t, added(strings.Repeat("a", longest+1)))
			w.ends(t, statusNotifyEnumDir, q)
		})
	}
}

// What the service says of a watch before the server knows it is not lost: the client's
// first request is answered it. Catches a change dropped, or the word that a directory
// is gone, whose client then waits for ever.
func TestAWordBeforeItsWatchIsKnown(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, w *watched)
		status uint32
	}{
		"a change": {func(t *testing.T, w *watched) { w.makes(t, w.dir, "a", vfs.CreateRegular) }, 0},
		"its end":  {func(t *testing.T, w *watched) { w.removes(t) }, statusDeletePending},
	} {
		t.Run(name, func(t *testing.T) {
			w := watch(t)
			w.calls.set = func() {
				tc.change(t, w)
				select {
				case <-w.words.taken: // too soon, and so dropped
				case <-time.After(soon):
				}
			}
			q := w.request(0, oneCreditPays, everyKind)
			w.sends(t, q)
			if r := w.last(t); tc.status == 0 {
				w.answers(t, r, q, "1 a")
			} else if r.ID != q.ID || r.Status != tc.status {
				t.Errorf("the request was answered %+v, want %#x", r, tc.status)
			}
		})
	}
}

// A change that comes as the server learns of its watch, or puts the request off, is
// that request's. Catches one kept for the next request while this one waits.
func TestAChangeAsTheWatchIsSet(t *testing.T) {
	const spread = 300 // of the moments tried, 200 ns apart
	w := watch(t)
	for i := range spread {
		w.ref, w.id = w.lists(t, w.dir)
		w.calls.set = func() {
			_, id, _ := w.calls.last()
			go func() {
				for at := time.Now().Add(time.Duration(i) * 200 * time.Nanosecond); time.Now().Before(at); {
				}
				if err := w.words.Notify(context.Background(), id, []vfs.Change{added("a")}); err != nil {
					t.Error(err)
				}
			}()
		}
		q := w.request(0, oneCreditPays, everyKind)
		w.sends(t, q)
		w.answers(t, w.last(t), q, "1 a")
		w.closes(t)
		w.closed(t)
	}
}

// Once a watched directory is removed, or marked to be, every request that waits is
// answered so, or else the next one, and the one after sets a new watch by its own
// filter, which the service refuses while the directory is to go (RFC 22 §8), each time
// it is asked. The watch that ended is not taken back. Catches a client left waiting on
// a directory that can change no more, one told of its end twice for one mark, and one
// told of lost changes in its place.
func TestADirectoryThatGoesEndsItsRequests(t *testing.T) {
	removes := func(t *testing.T, w *watched) { w.removes(t) }
	marks := func(as ...bool) func(t *testing.T, w *watched) {
		return func(t *testing.T, w *watched) {
			other := elsewhere(t, w.mem)
			res, err := w.mem.Open(t.Context(), other, vfs.OpenRequest{
				Dir: w.mem.Store.Root, Name: []byte("d"), Disposition: vfs.OpenExisting, Access: vfs.ReadData | rightToDelete, Backup: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, mark := range as {
				if _, err := w.mem.SetAttr(t.Context(), other, vfs.Target{H: res.Ref.Handle, Open: &res.Ref}, vfs.AttrChange{DeleteOnClose: &mark}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for name, tc := range map[string]struct {
		goes  func(t *testing.T, w *watched)
		waits int
		last  vfs.Change // the service's word before it, where none waits
		stays bool       // the directory is not to go after all
	}{
		"removed, two wait":                {removes, 2, vfs.Change{}, false},
		"removed, none waits":              {removes, 0, added("lost with the directory"), false},
		"removed after changes, none told": {removes, 0, vfs.Change{What: vfs.ChangeEnumerate}, false},
		"marked, one waits":                {marks(true), 1, vfs.Change{}, false},
		"marked, none waits":               {marks(true), 0, added("lost with the directory"), false},
		"marked for a while, one waits":    {marks(true, false), 1, vfs.Change{}, true},
	} {
		t.Run(name, func(t *testing.T) {
			w := watch(t)
			var qs []smbclient.Request
			for range tc.waits {
				qs = append(qs, w.waitsFor(t, everyKind))
			}
			if tc.waits == 0 {
				q := w.waitsFor(t, everyKind)
				w.says(t, added("before"))
				w.hears(t, q, "1 before")
				w.says(t, tc.last)
				<-w.words.taken
				<-w.words.taken
			}
			tc.goes(t, w)
			<-w.words.taken
			if tc.waits == 0 {
				q := w.request(0, oneCreditPays, everyKind)
				w.sends(t, q)
				qs = append(qs, q)
			}
			w.ends(t, statusDeletePending, qs...)
			if n := w.handlers.Changes.Reserved(); n != 0 {
				t.Errorf("%d bytes are charged for the changes of a directory that is gone", n)
			}
			q := w.request(watchTree, oneCreditPays, attributes)
			if tc.stays {
				w.waits(t, q)
				if n, _, spec := w.calls.last(); n != 2 || !spec.Recursive || spec.Filter != vfs.ChangeAttrs {
					t.Errorf("the service set %d watches, the last %+v; want a second, by its own request's filter", n, spec)
				}
				return
			}
			w.sends(t, q)
			w.ends(t, statusDeletePending, q)
			q = w.request(0, oneCreditPays, everyKind) // which finds no watch of the refused one's
			w.sends(t, q)
			w.ends(t, statusDeletePending, q)
			w.closes(t)
			w.closed(t)
			if n := len(w.calls.ended); n != 0 {
				t.Errorf("%d watches were taken back that had ended", n)
			}
		})
	}
}

// Whatever ends an open answers its requests that wait STATUS_NOTIFY_CLEANUP, in their
// order, and gives its watch back to the service, but where the service has ended both
// (RFC 22 §8). Catches a client that waits for ever, and a watch left behind for each
// directory a client ever looked at.
func TestAnOpensEndAnswersItsRequests(t *testing.T) {
	asks := func(cmd uint16) func(t *testing.T, w *watched) {
		return func(t *testing.T, w *watched) { w.sends(t, w.on(cmd, empty...)) }
	}
	for name, tc := range map[string]struct {
		end      func(t *testing.T, w *watched)
		answered bool // the client asked for it
		told     bool // the service has ended the watch itself
	}{
		"its CLOSE":           {end: func(t *testing.T, w *watched) { w.closes(t) }, answered: true},
		"the end of its tree": {end: asks(cmdTreeDisconnect), answered: true},
		"a LOGOFF":            {end: asks(cmdLogoff), answered: true},
		"the end of its share": {end: func(t *testing.T, w *watched) {
			w.mem.RemoveShare(t, w.mem.Store.Share.ID)
		}, told: true},
		"an administrator's word": {end: func(t *testing.T, w *watched) {
			w.mem.Revoke(t, w.call.Client)
		}, told: true},
		"the end of its client's lease": {end: func(t *testing.T, w *watched) {
			w.words.Revoked(t.Context(), vfs.Revocation{Client: w.call.Client, Reason: vfs.RevokedLeaseExpired})
		}, told: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := watch(t)
			qs := []smbclient.Request{w.waitsFor(t, everyKind), w.waitsFor(t, everyKind)}
			_, id, _ := w.calls.last()
			o, _ := w.state.Files.Get(w.tree, w.id)
			tc.end(t, w)
			w.ends(t, statusNotifyCleanup, qs...)
			o.Close(t.Context()) // a second one, which waits for the first
			if tc.answered {
				if r := w.replies(t, 1)[0]; r.Status != 0 {
					t.Errorf("what ended the open was answered %#x, want a success", r.Status)
				}
			}
			if tc.told {
				if n := len(w.calls.ended); n != 0 {
					t.Errorf("%d watches were taken back that had ended", n)
				}
				return
			}
			select {
			case got := <-w.calls.ended:
				if got != id {
					t.Errorf("watch %v was taken back, want %v", got, id)
				}
			case <-time.After(patience):
				t.Error("the open's watch was left at the service")
			}
		})
	}
}

// Another client's end leaves the client's request as it is. Catches every request of
// the server ended with one client's state.
func TestAnotherClientsEndLeavesAWatch(t *testing.T) {
	w := watch(t)
	q := w.waitsFor(t, everyKind)
	other := elsewhere(t, w.mem)
	w.words.Revoked(t.Context(), vfs.Revocation{Client: other.Client, Reason: vfs.RevokedByAdmin})
	w.says(t, added("a"))
	w.hears(t, q, "1 a")
	w.keeps(t, 1)
}

// An open that ends, or whose client does, while the service sets its watch answers the
// request it was set for, and leaves no watch. Catches a close that finds no watch yet,
// and a request then recorded that nothing ends.
func TestAnEndWhileTheWatchIsSet(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(t *testing.T, w *watched)
		left int // the watches the server is to take back
	}{
		"its close": {func(t *testing.T, w *watched) {
			o, _ := w.state.Files.Get(w.tree, w.id)
			o.Close(t.Context())
		}, 1},
		"an administrator's word": {func(t *testing.T, w *watched) {
			w.mem.Revoke(t, w.call.Client)
			<-w.words.revoked
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			w := watch(t)
			ended := make(chan struct{})
			w.calls.set = func() {
				go func() {
					tc.end(t, w)
					close(ended)
				}()
				select {
				case <-ended: // too soon: it can't have ended a watch nobody knows
				case <-time.After(soon):
				}
			}
			q := w.request(0, oneCreditPays, everyKind)
			w.sends(t, q)
			if r := w.last(t); r.ID != q.ID || r.Status != statusNotifyCleanup {
				t.Errorf("the request was answered %+v, want STATUS_NOTIFY_CLEANUP", r)
			}
			<-ended
			if n := len(w.calls.ended); n != tc.left {
				t.Errorf("%d watches were taken back, want %d", n, tc.left)
			}
		})
	}
}

// A CHANGE_NOTIFY with nothing to tell before the last member of a chain can't be put
// off: it is STATUS_INTERNAL_ERROR and the member after it runs (RFC 22 §16.5). It takes
// back the watch it set, and the open's next request sets its own; one that shares an
// earlier request's watch leaves it. Catches a watch left behind, whose filter then
// stands for the open's every request, and one dropped with the changes to come.
func TestARequestThatCannotWait(t *testing.T) {
	refused := func(t *testing.T, w *watched) {
		t.Helper()
		q := w.request(0, oneCreditPays, dirNames)
		last := w.on(cmdUnserved, empty...)
		send(t, w.Client, w.Encode(q, last))
		rs := w.replies(t, 2)
		if rs[0].ID != q.ID || rs[0].Status != statusInternalError || rs[1].ID != last.ID || rs[1].Status != statusNotSupported {
			t.Fatalf("the chain was answered %+v, want STATUS_INTERNAL_ERROR, then the last member's own answer", rs)
		}
	}
	t.Run("the open's first", func(t *testing.T) {
		w := watch(t)
		refused(t, w)
		if _, id, _ := w.calls.last(); len(w.calls.ended) != 1 || <-w.calls.ended != id {
			t.Fatal("the watch of a request that was refused was not taken back")
		}
		w.waitsFor(t, attributes)
		if n, _, spec := w.calls.last(); n != 2 || spec.Filter != vfs.ChangeAttrs {
			t.Errorf("the service set %d watches, the last %+v; want a second, by its own request's filter", n, spec)
		}
	})
	t.Run("a later one", func(t *testing.T) {
		w := watch(t)
		q := w.waitsFor(t, everyKind)
		w.says(t, added("a"))
		w.hears(t, q, "1 a")
		refused(t, w)
		w.keeps(t, 1)
	})
}

// Every request is checked, and not the one that sets the watch alone: a later one that
// asks more than it may is refused, and leaves the watch. Catches a check made only as
// the watch is set.
func TestALaterRequestIsCheckedToo(t *testing.T) {
	w := watch(t)
	q := w.waitsFor(t, everyKind)
	w.says(t, added("a"))
	w.hears(t, q, "1 a")
	for _, room := range []uint32{oneCreditPays + 1, 8<<20 + 1} {
		q := w.request(0, room, everyKind)
		w.sends(t, q)
		w.ends(t, statusInvalidParameter, q)
	}
	w.keeps(t, 1)
}

// A connection that ends takes its requests with it, and a drain does: none is answered,
// and no watch outlives its client (RFC 22 §16.5). Catches a last reply sent to a
// client that is told to go, and a watch left at the service.
func TestARequestEndsWithItsConnection(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, w *watched) error{
		"closed": func(_ *testing.T, w *watched) error { return w.Client.Close() },
		"drained": func(_ *testing.T, w *watched) error {
			stopped := make(chan error, 1)
			go func() { stopped <- w.srv.Stop(context.Background()) }()
			if err := closed(w.Client); err != nil {
				return err
			}
			return <-stopped
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := watch(t)
			w.waitsFor(t, everyKind)
			if err := end(t, w); err != nil {
				t.Fatal(err)
			}
			select {
			case <-w.calls.ended:
			case <-time.After(patience):
				t.Error("the watch was left at the service")
			}
		})
	}
}

// A change, a CANCEL and a close that meet are each heard once: a request has one
// answer, a change its CANCEL came before is the next request's, and a close leaves no
// watch, or the service would refuse the client's 1,025th. Catches a request answered
// twice or never, a change lost to a cancelled one, and a watch left behind in the
// race of two ends.
func TestTheEndsOfARequestMeet(t *testing.T) {
	const rounds = 1100 // past the watches a client may have
	w := watch(t)
	for i := range rounds {
		q := w.waitsFor(t, everyKind)
		said := make(chan struct{})
		go func() {
			defer close(said)
			w.says(t, added("a"))
		}()
		if i%2 == 0 {
			send(t, w.Client, w.cancel(q))
		} else {
			w.closes(t)
		}
		r := w.replies(t, 1)[0]
		<-said
		switch {
		case r.Status == 0:
			w.answers(t, r, q, "1 a")
		case i%2 == 0 && r.Status == statusCancelled:
			next := w.request(0, oneCreditPays, everyKind)
			w.sends(t, next)
			w.hears(t, next, "1 a")
		case i%2 == 0 || r.Status != statusNotifyCleanup || r.ID != q.ID:
			t.Fatalf("round %d: the request was answered %+v", i, r)
		}
		if i%2 == 0 {
			w.closes(t)
		}
		w.closed(t)
		w.ref, w.id = w.lists(t, w.dir)
	}
	if n := len(w.calls.ended); n != rounds {
		t.Errorf("%d watches were taken back, want one for each of %d opens", n, rounds)
	}
}
