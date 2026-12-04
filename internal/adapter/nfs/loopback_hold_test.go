package nfs

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// RFC 21 section 13's "hold budget (1 node)", its NFSv3 step: an NFSv3 WRITE
// into a file a clone holds reaches Write carrying its remaining deadline as
// its hold, waits behind the clone with no session to refuse it, and is
// answered NFS3_OK once the clone lets it through, never NFS3ERR_JUKEBOX (RFC
// 21 section 9.3).
func TestLoopbackAnNFSv3WriteWaitsBehindACloneWithinItsDeadline(t *testing.T) {
	const (
		procWrite    = 7                // NFSPROC3_WRITE
		fileSync     = 2                // FILE_SYNC
		callDeadline = 30 * time.Second // the most core lets a call wait in the service (RFC 20 section 6.4)
		backstop     = 20 * time.Second
		noStatus     = math.MaxUint32 // the call failed, or its reply did not decode
	)

	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	faults := vfstest.Faults(mem)
	d.VFS = faults
	c := client(t, serving(t, serve(t, d, nfsSettings(allVersions))))

	file, err := mem.Create(t.Context(), mem.Admin(), mem.Store.Root, []byte("cloned"),
		vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o666)})
	if err != nil {
		t.Fatal(err)
	}

	var args resources.Buf
	if err := (&write3Args{File: file.Handle, Count: 1, Stable: fileSync, Data: []byte("x")}).EncodeWire(3, &args); err != nil {
		t.Fatal(err)
	}

	h := faults.Hold(vfs.OpWrite).Clone()
	answer := make(chan uint32, 1)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), backstop)
		defer cancel()

		rep, err := c.Do(ctx, nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procWrite, Cred: nfsclient.AuthSys(100, 100), Args: args.B})

		var r write3Reply
		if err != nil {
			r.Status = noStatus
		} else if _, err := r.DecodeWire(rep.Body, 3); err != nil {
			r.Status = noStatus
		}

		answer <- r.Status
	}()

	select {
	case <-h.Reached():
	case <-time.After(backstop):
		t.Fatalf("the WRITE never reached the service within %v", backstop)
	}

	if max, ok := h.Bound(); !ok || max <= 0 || max > callDeadline {
		t.Errorf("the NFSv3 WRITE carried the hold %v, %v; want its remaining deadline, in (0, %v]", max, ok, callDeadline)
	}

	h.Release()

	select {
	case s := <-answer:
		if s != 0 {
			t.Errorf("the NFSv3 WRITE behind the clone answered %d once let through, want NFS3_OK", s)
		}
	case <-time.After(backstop):
		t.Fatalf("the WRITE was not answered within %v of its release", backstop)
	}
}
