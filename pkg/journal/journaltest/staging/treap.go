package staging

// The interval tree holds each file's current winning content, partitioned
// into non-overlapping ranges that point at the slice files holding their
// bytes. Insertions replace the covered range and return the intervals they
// replaced, so a failed sync can put the previous view back.
type interval struct {
	start, end int64
	sl         *sliceFile
}

type inode struct {
	key         int64
	iv          interval
	prio        uint64
	left, right *inode
}

type tree struct {
	root *inode
	rng  uint64
}

func (t *tree) nextPrio() uint64 {
	t.rng += 0x9e3779b97f4a7c15
	z := t.rng
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func newNode(iv interval, prio uint64) *inode {
	iv.sl.refs++
	return &inode{key: iv.start, iv: iv, prio: prio}
}

func merge(a, b *inode) *inode {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if a.prio > b.prio {
		a.right = merge(a.right, b)
		return a
	}
	b.left = merge(a, b.left)
	return b
}

// split returns nodes with key < key in a, the rest in b.
func split(n *inode, key int64) (a, b *inode) {
	if n == nil {
		return nil, nil
	}
	if n.key < key {
		n.right, b = split(n.right, key)
		return n, b
	}
	a, n.left = split(n.left, key)
	return a, n
}

func removeMax(n *inode) (rest, max *inode) {
	if n.right == nil {
		rest = n.left
		n.left = nil
		return rest, n
	}
	n.right, max = removeMax(n.right)
	return n, max
}

func (t *tree) insertRaw(root *inode, iv interval) *inode {
	if iv.start >= iv.end {
		return root
	}
	n := newNode(iv, t.nextPrio())
	a, b := split(root, iv.start)
	return merge(merge(a, n), b)
}

// splitAt splits root so every interval in a ends at or before x and every
// interval in b starts at x or later, splitting a straddling interval.
func (t *tree) splitAt(root *inode, x int64) (a, b *inode) {
	a, b = split(root, x)
	if a == nil {
		return a, b
	}
	probe := a
	for probe.right != nil {
		probe = probe.right
	}
	if probe.iv.end <= x {
		return a, b
	}
	var max *inode
	a, max = removeMax(a)
	max.iv.sl.refs--
	if max.iv.start < x {
		a = t.insertRaw(a, interval{start: max.iv.start, end: x, sl: max.iv.sl})
	}
	b = t.insertRaw(b, interval{start: x, end: max.iv.end, sl: max.iv.sl})
	return a, b
}

func collectDropped(n *inode, out *[]interval) {
	if n == nil {
		return
	}
	collectDropped(n.left, out)
	n.iv.sl.refs--
	if out != nil {
		*out = append(*out, n.iv)
	}
	collectDropped(n.right, out)
}

// removeRange removes [start,end) from root and returns the dropped intervals
// after boundary splits, one interval per piece removed.
func (t *tree) removeRange(root *inode, start, end int64) (*inode, []interval) {
	if root == nil || start >= end {
		return root, nil
	}
	a, rest := t.splitAt(root, start)
	mid, b := t.splitAt(rest, end)
	var dropped []interval
	collectDropped(mid, &dropped)
	return merge(a, b), dropped
}

// insert replaces [iv.start,iv.end) with iv and returns the intervals removed.
func (t *tree) insert(root *inode, iv interval) (*inode, []interval) {
	root, dropped := t.removeRange(root, iv.start, iv.end)
	root = t.insertRaw(root, iv)
	return root, dropped
}

// find returns the interval holding off, or nil.
func (t *tree) find(off int64) *interval {
	n := t.root
	for n != nil {
		if off < n.iv.start {
			n = n.left
			continue
		}
		if off < n.iv.end {
			return &n.iv
		}
		n = n.right
	}
	return nil
}

// forEach calls fn for every interval in offset order.
func (t *tree) forEach(fn func(interval)) {
	var walk func(*inode)
	walk = func(n *inode) {
		if n == nil {
			return
		}
		walk(n.left)
		fn(n.iv)
		walk(n.right)
	}
	walk(t.root)
}

// maxEnd returns the highest end offset in the tree, zero for an empty tree.
func (t *tree) maxEnd() int64 {
	n := t.root
	var max int64
	for n != nil {
		if n.iv.end > max {
			max = n.iv.end
		}
		n = n.right
	}
	return max
}
