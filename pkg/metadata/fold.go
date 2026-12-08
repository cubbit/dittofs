package metadata

import (
	"context"
	"errors"
	"math"
	"sync"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// foldDirsPerCall bounds the directories one FoldDeltas call folds a batch
// of, so a call is at most that many transactions for the directories.
const foldDirsPerCall = 64

// dirRef names one directory of one share.
type dirRef struct {
	share entity.ShareID
	dir   entity.FileID
}

// unfolded is the directories a create, link, unlink or rename may have
// written a time delta under and no fold has yet found empty, each with the
// sequence number of its last remember, so a fold drops only a directory
// that no transaction remembered again while it folded.
//
// ponytail: held in memory only, so a directory whose deltas were written
// before the store opened is not here until it is written to again; one
// never written again keeps its few old deltas, which its Get applies
// correctly. Find them at open with a share-wide index of directories
// holding deltas, or a scan of the version index (one key per file, the
// delta entries longer by their unique suffix), once a restart shows them.
type unfolded struct {
	mu   sync.Mutex
	seq  uint64
	dirs map[dirRef]uint64
}

// remember records that a transaction on each directory of hs may have
// written a time delta under it. It is called once the transaction
// returned, committed, refused or of unknown outcome alike, so a fold whose
// transaction starts after it reads every delta that transaction committed;
// a directory that holds none is dropped by the next fold.
func (s *Store) remember(hs ...entity.Handle) {
	u := &s.unfolded
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, h := range hs {
		share, dir, err := h.Parse()
		if err != nil {
			continue
		}
		if u.dirs == nil {
			u.dirs = map[dirRef]uint64{}
		}
		u.seq++
		u.dirs[dirRef{share, dir}] = u.seq
	}
}

// Folded is what one FoldDeltas call did.
type Folded struct {
	// Dirs is the directories it folded a batch of time deltas of, and
	// Shards the share shards it folded a batch of usage deltas of.
	Dirs, Shards int
	// Recounted is the directories whose Subdirs a fold took below zero,
	// each repaired from its entries by RecountSubdirs.
	Recounted int
	// UnfoldedTimes and UnfoldedUsage are the deltas left when the call
	// ended: the time deltas under the directories still remembered, and
	// every share's usage deltas. They are counted only when More is false.
	UnfoldedTimes, UnfoldedUsage int
	// More reports deltas left that another call folds.
	More bool
	// Failed is the directories whose fold or recount failed, each still
	// remembered for the next call.
	Failed []FoldFailure
}

// FoldFailure is one directory whose fold failed, and why.
type FoldFailure struct {
	Share entity.ShareID
	Dir   entity.FileID
	Err   error
}

// FoldDeltas is the shard primary's background fold of the deltas creates,
// renames and removes write, so a directory's Get and a share's Usage read
// few of them: one call folds a batch of each remembered directory's time
// deltas, up to foldDirsPerCall directories, and a batch of each share
// shard's usage deltas, and reports More while deltas are left. A caller
// runs it periodically and again at once while More.
//
// decision: on one node the node is every shard's primary, so it folds
// every share's deltas; with several nodes each folds only its shards', which
// this call does not yet tell apart.
func (n Nodes) FoldDeltas(ctx context.Context) (Folded, error) {
	var fd Folded
	u := &n.s.unfolded
	u.mu.Lock()
	batch := make(map[dirRef]uint64, min(len(u.dirs), foldDirsPerCall))
	for d, seq := range u.dirs {
		if len(batch) == foldDirsPerCall {
			fd.More = true
			break
		}
		batch[d] = seq
	}
	u.mu.Unlock()

	ns := n.s.Namespace()
	for d, seq := range batch {
		tok := n.s.dirStates.token(d.share, d.dir)
		more, done, err := foldDirectory(ctx, ns, d, &fd)
		if errors.Is(err, entity.ErrStale) {
			more, done, err = false, true, nil // the directory is gone, its deltas with it
		}
		if err != nil {
			if ctx.Err() != nil {
				return fd, ctx.Err()
			}
			// decision: a directory whose fold fails is reported and stays
			// remembered, and the fold goes on to the next and to usage, so
			// one directory that keeps failing stops no other fold. Its
			// deltas are read correctly meanwhile, only more slowly.
			fd.Failed = append(fd.Failed, FoldFailure{Share: d.share, Dir: d.dir, Err: err})
			continue
		}
		fd.Dirs++
		if more {
			fd.More = true
			continue
		}
		if !done {
			continue
		}
		// The fold's snapshot was taken after tok and left no delta; a
		// recount writes none.
		n.s.dirStates.markClean(tok)
		u.mu.Lock()
		if u.dirs[d] == seq {
			delete(u.dirs, d)
		}
		u.mu.Unlock()
	}

	// ponytail: the usage pass lists every share and seeks each one's usage
	// deltas on every call, O(shares) transactions a turn on an idle node.
	// Remember the shares a usage delta was committed on, as directories are,
	// after each of the transactions that charge usage, with one full pass at
	// open for deltas from before it, once a node with many shares shows the
	// pass in its fold turn's time.
	var shares []entity.ShareID
	for sh, err := range n.s.ControlPlane().Shares(ctx) {
		if err != nil {
			return fd, err
		}
		shares = append(shares, sh.ID)
	}
	c := n.s.Capacity()
	for _, share := range shares {
		shards, err := n.s.usageShards(ctx, share)
		if err != nil {
			return fd, err
		}
		for _, shard := range shards {
			more, err := c.FoldUsage(ctx, share, shard)
			if err != nil {
				return fd, err
			}
			fd.Shards++
			fd.More = fd.More || more
		}
	}
	if fd.More {
		return fd, nil
	}
	var err error
	fd.UnfoldedTimes, fd.UnfoldedUsage, err = n.s.countUnfolded(ctx, shares)
	return fd, err
}

// foldDirectory folds a batch of d's time deltas and, when that leaves its
// Subdirs below zero, recounts it, reporting done unless the recount ran out
// of tries, which leaves d for the next call.
//
// decision: a directory the fold took below zero is recounted at once, the
// repair FoldDirectory asks for, rather than raised as a health condition:
// the breach is the store's to mend and nothing waits on an operator. Raise
// one if recounts recur.
func foldDirectory(ctx context.Context, ns Namespace, d dirRef, fd *Folded) (more, done bool, err error) {
	more, recount, err := ns.FoldDirectory(ctx, d.share, d.dir)
	if err != nil || !recount {
		return more, true, err
	}
	if done, err = ns.RecountSubdirs(ctx, d.share, d.dir); done {
		fd.Recounted++
	}
	return more, done, err
}

// usageShards is the shards of share holding usage deltas, one seek each.
func (s *Store) usageShards(ctx context.Context, share entity.ShareID) ([]uint64, error) {
	var shards []uint64
	pre := shareKey(share, keys.SUd)
	err := s.kv.View(ctx, func(r kv.Reader) error {
		shards = shards[:0]
		var after []byte
		for {
			row, ok, err := first(r, pre, after)
			if err != nil || !ok {
				return err
			}
			shard, _, err := keys.ReadUint64(row.Key[len(pre):])
			if err != nil {
				return err
			}
			shards = append(shards, shard)
			if shard == math.MaxUint64 {
				return nil
			}
			// Every key of shard sorts below the bare prefix of the next.
			after = usageDeltasPrefix(share, shard+1)
		}
	})
	return shards, err
}

// first is the first row under prefix after after.
func first(r kv.Reader, prefix, after []byte) (kv.KeyValue, bool, error) {
	for row, err := range r.Scan(prefix, after) {
		return row, err == nil, err
	}
	return kv.KeyValue{}, false, nil
}

// countUnfolded counts the time deltas under the remembered directories and
// the usage deltas of shares, in one snapshot.
func (s *Store) countUnfolded(ctx context.Context, shares []entity.ShareID) (times, usage int, err error) {
	s.unfolded.mu.Lock()
	var dirs [][]byte
	for d := range s.unfolded.dirs {
		dirs = append(dirs, deltasPrefix(d.share, d.dir))
	}
	s.unfolded.mu.Unlock()
	var usages [][]byte
	for _, share := range shares {
		usages = append(usages, shareKey(share, keys.SUd))
	}
	err = s.kv.View(ctx, func(r kv.Reader) error {
		count := func(prefixes [][]byte) (n int, err error) {
			for _, pre := range prefixes {
				for _, err := range r.Scan(pre, nil) {
					if err != nil {
						return 0, err
					}
					n++
				}
			}
			return n, nil
		}
		if times, err = count(dirs); err != nil {
			return err
		}
		usage, err = count(usages)
		return err
	})
	return times, usage, err
}
