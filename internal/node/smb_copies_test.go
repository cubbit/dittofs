package node_test

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The control codes of a copy and a clone (MS-FSCC 2.3.7, MS-SMB2 2.2.31).
const (
	smbResumeKey        = 0x00140078
	smbCopyChunk        = 0x001440F2
	smbDuplicateExtents = 0x00098344
)

// smbControlBody is the body of an IOCTL that sends the file system control code on the
// open id, with input (MS-SMB2 2.2.31).
func smbControlBody(id []byte, code uint32, input []byte) []byte {
	const (
		fixed     = 56
		output    = 64 // the most the client takes, past every answer here
		isControl = 1  // SMB2_0_IOCTL_IS_FSCTL
	)
	b := make([]byte, fixed, fixed+len(input))
	le := binary.LittleEndian
	b[0] = fixed + 1
	le.PutUint32(b[4:], code)
	copy(b[8:], id)
	le.PutUint32(b[24:], 64+fixed) // InputOffset
	le.PutUint32(b[28:], uint32(len(input)))
	le.PutUint32(b[44:], output)
	le.PutUint32(b[48:], isControl)
	return append(b, input...)
}

// smbOutput is what an IOCTL's reply gives out (MS-SMB2 2.2.32).
func smbOutput(body []byte) []byte {
	le := binary.LittleEndian
	return body[le.Uint32(body[32:])-64:][:le.Uint32(body[36:])]
}

// clones asks that the first size bytes of from's file be cloned into o's, by an open of
// the same session (MS-FSCC 2.3.7.2).
func (o *smbOpen) clones(t *testing.T, from *smbOpen, size int64) *smbSent {
	t.Helper()
	in := bytes.Clone(from.id)
	for _, v := range []int64{0, 0, size} { // SourceFileOffset, TargetFileOffset, ByteCount
		in = binary.LittleEndian.AppendUint64(in, uint64(v))
	}
	return o.sends(t, smbIoctl, 1, smbControlBody(o.id, smbDuplicateExtents, in))
}

// running returns once s, a copy or a clone, is stopped at its first write to the journal,
// where hold has it.
func (s *smbSent) running(t *testing.T, hold *kit.Hold) {
	t.Helper()
	select {
	case <-hold.Reached():
	case f := <-s.final:
		t.Fatalf("an %s was answered %v, want it stopped at its first write to the journal", s.name, f)
	case <-time.After(durBackstop):
		t.Fatalf("an %s wrote nothing to the journal in %v", s.name, durBackstop)
	}
}

// unanswered has s with no final reply yet.
func (s *smbSent) unanswered(t *testing.T, when string) {
	t.Helper()
	select {
	case f := <-s.final:
		t.Fatalf("%s, the %s is answered %v, want nothing yet", when, s.name, f)
	default:
	}
}

// retried is s's final reply, with the node's clock going on until it comes: a commit the
// store held for longer than the engine gives one is tried again at the engine's backoff.
func (n *smbNode) retried(t *testing.T, s *smbSent) smbFinal {
	t.Helper()
	for end := time.Now().Add(durBackstop); time.Now().Before(end); n.h.Clock().Advance(time.Second) {
		select {
		case f := <-s.final:
			return f
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("a %s got no final reply in %v", s.name, durBackstop)
	return smbFinal{}
}

// follows clones a file of size bytes over SMB, stops the clone at its commit and writes
// into the source meanwhile, once while it copies and once while it commits.
func (n *smbNode) follows(t *testing.T, size int64) {
	t.Helper()
	const (
		seed = 'L'
		what = "a running clone of its file"
	)
	files := &cloneNode{h: n.h, sh: n.sh, root: n.root}
	src, dst := n.file(t, "src"), n.file(t, "dst")
	files.fill(t, src.Handle, 0, size, seed)
	if err := n.h.Node().Engine().CommitExistence(t.Context(), n.sh.ID, src.File.ID); err != nil {
		t.Fatalf("commit the source's existence: %v", err)
	}
	from, writer := n.open(t, n.sh, "src"), n.open(t, n.sh, "src")
	to := from.also(t, smbOpenBody("dst"))

	hold := n.h.Seam().HoldFirst(t, kit.OpWrite, "*.seg")
	clone := to.clones(t, from, size)
	clone.running(t, hold)
	store := n.holdCommits(t)
	late, at := []byte("behind the copies, behind the commit"), uint64(size/2)
	const second = len("behind the copies, ")
	write := writer.writes(t, at, late[:second], false)
	write.waits(t, what)
	hold.Release()
	select {
	case <-store.reached:
	case <-time.After(durBackstop):
		t.Fatalf("the clone asked the store for nothing in %v", durBackstop)
	}
	behind := writer.writes(t, at+uint64(second), late[second:], false)
	behind.waits(t, what)
	write.outlives(t, what, time.Since(write.at)+time.Second)
	behind.unanswered(t, "with the store committing nothing")
	clone.unanswered(t, "with the store committing nothing")
	store.release()

	if f := n.retried(t, clone); f.err != nil || f.status != smbOK {
		t.Fatalf("the clone of %d bytes was answered %v, want STATUS_SUCCESS", size, f)
	}
	write.ends(t, what+", now done", smbOK, 0)
	behind.ends(t, what+", now done", smbOK, 0)
	files.wantServicePattern(t, dst.Handle, 0, size, seed, "the clone")
	n.has(t, src.Handle, at, late, "the WRITEs that met "+what)
}

// copies copies a file of size bytes over SMB, as many chunks of chunk bytes at a time as a
// request may ask, stops the request at the middle of the file inside its first chunk and
// writes meanwhile into that chunk of the source and into a later one.
func (n *smbNode) copies(t *testing.T, size, chunk int64) {
	t.Helper()
	const (
		seed   = 'C'
		chunks = 16 // of a request, 16 MiB of 1 MiB each (RFC 22 Appendix F)
		what   = "the chunk of a copy that is running"
	)
	le := binary.LittleEndian
	files := &cloneNode{h: n.h, sh: n.sh, root: n.root}
	src, dst := n.file(t, "src"), n.file(t, "dst")
	files.fill(t, src.Handle, 0, size, seed)
	from, writer := n.open(t, n.sh, "src"), n.open(t, n.sh, "src")
	to := from.also(t, smbOpenBody("dst"))
	key := smbOutput(from.does(t, smbIoctl, smbControlBody(from.id, smbResumeKey, nil)).Body)[:24]

	// ask copies the source from off to end, which wrote answers the bytes copied of: fewer
	// where the journal had no more room, and the client goes on from there.
	ask := func(off, end int64) *smbSent {
		in := append(bytes.Clone(key), byte((end-off)/chunk), 0, 0, 0, 0, 0, 0, 0) // MS-SMB2 2.2.31.1
		for at := off; at < end; at += chunk {
			in = le.AppendUint64(le.AppendUint64(in, uint64(at)), uint64(at))
			in = le.AppendUint32(le.AppendUint32(in, uint32(chunk)), 0)
		}
		return to.sends(t, smbIoctl, 1, smbControlBody(to.id, smbCopyChunk, in))
	}
	wrote := func(s *smbSent, off int64) int64 {
		t.Helper()
		f := s.answered(t)
		if f.err != nil || f.status != smbOK {
			t.Fatalf("the copy at %d was answered %v, want STATUS_SUCCESS", off, f)
		}
		n := int64(le.Uint32(smbOutput(f.body)[8:])) // TotalBytesWritten (2.2.32.1)
		if n == 0 {
			t.Fatalf("the copy at %d wrote nothing", off)
		}
		return n
	}

	late, early := []byte("written behind the chunk"), []byte("written before its chunk")
	middle, later := size/2, size/2+3*chunk
	for start := int64(0); start < size; start += chunks * chunk {
		off, end := start, start+chunks*chunk
		if start == middle {
			hold := n.h.Seam().HoldFirst(t, kit.OpWrite, "*.seg")
			copying := ask(off, end)
			copying.running(t, hold)
			behind := writer.writes(t, uint64(middle), late, false)
			behind.waits(t, what)
			if f := writer.writes(t, uint64(later), early, false).answered(t); f.err != nil || f.status != smbOK {
				t.Fatalf("the WRITE into a chunk still to be copied was answered %v, want STATUS_SUCCESS", f)
			}
			copying.unanswered(t, "inside its first chunk")
			hold.Release()
			behind.ends(t, what+", now done", smbOK, 0)
			off += wrote(copying, off)
		}
		for off < end {
			off += wrote(ask(off, end), off)
		}
	}

	if got := files.sizeOf(t, dst.Handle); got != size {
		t.Errorf("the copy is %d bytes, want %d", got, size)
	}
	files.wantServicePattern(t, dst.Handle, 0, later, seed, "the copy up to the later WRITE")
	n.has(t, dst.Handle, uint64(later), early, "the copy at the later WRITE")
	files.wantServicePattern(t, dst.Handle, later+chunk, size-later-chunk, seed, "the copy past the later WRITE")
	n.has(t, src.Handle, uint64(middle), late, "the WRITE that met "+what)
}

// RFC 22 section 18's "§10 FSCTLs", its running clone: a WRITE into the source of a clone
// that has yet to commit gets STATUS_PENDING, and a success only once the clone is done,
// which equals the source as it was before. Catches a clone that reads a source changed
// under it. TestSMBCloneLarge takes the row's 512 MiB.
func TestAnSMBWriteFollowsARunningCloneOfItsFile(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	buildSMBNode(t, nil, nil).follows(t, cloneSize)
}

// "§10 FSCTLs", its running copy: while a request copies its first chunk, a WRITE into that
// chunk of the source waits for it and one into a later chunk does not, and is copied with
// it. Catches a copy that freezes its source past the chunk it is at. TestSMBCloneLarge
// takes the row's 4 GiB.
func TestAnSMBWriteWaitsForOneChunkOfACopy(t *testing.T) {
	adaptertest.CheckLeaks(t, nil)
	buildSMBNode(t, nil, nil).copies(t, 2*cloneSize, 64<<10)
}

// "§10 FSCTLs", its longest clone: one of clone_max_len is a success and one a byte longer
// is STATUS_INVALID_PARAMETER at once and changes nothing. Catches a node that gives the
// engine no limit, or another.
func TestTheLongestSMBClone(t *testing.T) {
	const longest = 1 << 30 // clone_max_len (RFC 13 Appendix B)
	adaptertest.CheckLeaks(t, nil)
	n := buildSMBNode(t, nil, nil)
	files := &cloneNode{h: n.h, sh: n.sh, root: n.root}
	src, dst := n.file(t, "src"), n.file(t, "dst")
	if _, err := n.h.Node().Service().SetAttr(t.Context(), rootCall(), vfs.Target{H: src.Handle}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(longest + 1)}); err != nil {
		t.Fatalf("grow the source: %v", err)
	}
	from := n.open(t, n.sh, "src")
	to := from.also(t, smbOpenBody("dst"))
	to.clones(t, from, longest+1).atOnce(t, "a clone a byte past clone_max_len", smbInvalidParameter)
	if got := files.sizeOf(t, dst.Handle); got != 0 {
		t.Errorf("the refused clone left its destination %d bytes long, want 0", got)
	}
	if f := to.clones(t, from, longest).answered(t); f.err != nil || f.status != smbOK {
		t.Errorf("a clone of clone_max_len was answered %v, want STATUS_SUCCESS", f)
	}
	if got := files.sizeOf(t, dst.Handle); got != longest {
		t.Errorf("the clone left its destination %d bytes long, want %d", got, longest)
	}
}

// The two rows above at RFC 22 section 18's sizes, nightly, in NFS's cell for the same
// steps: a clone of 512 MiB, and a copy of 4 GiB in requests of 16 MiB, the most of one.
func TestSMBCloneLarge(t *testing.T) {
	if testing.Short() || raceEnabled || testing.CoverMode() != "" {
		t.Skip("large clone rows skip under -short, -race and coverage")
	}
	for name, row := range map[string]func(t *testing.T, n *smbNode){
		"a clone": func(t *testing.T, n *smbNode) { n.follows(t, cloneLargeSize) },
		"a copy":  func(t *testing.T, n *smbNode) { n.copies(t, copyLargeSize, 1<<20) },
	} {
		t.Run(name, func(t *testing.T) {
			requireLarge(t)
			prof.Watch(t, prof.Options{HeapSlack: 256 << 20})
			row(t, buildSMBNode(t, nil, nil))
		})
	}
}
