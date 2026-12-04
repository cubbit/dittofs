package stress

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
)

// churn makes ChurnDirs directories, then takes ChurnOps seeded steps over
// them and the root: files created, moved within and across directories,
// moved over one another and removed, names just freed created again, and
// directories moved with everything in them.
func churn(ctx context.Context, e *env) error { return e.churn(ctx, "") }

// churn is the churn scenario over the first driver, every name it makes
// starting with prefix.
func (e *env) churn(ctx context.Context, prefix string) error {
	c := &churner{e: e, d: e.drivers[0], prefix: prefix, dirs: []string{"."}}
	for range e.scale.ChurnDirs {
		if err := c.mkdir(ctx, "."); err != nil {
			return err
		}
	}

	return c.run(ctx, e.scale.ChurnOps)
}

// The kinds of a churn step. A step whose kind finds nothing to act on
// creates a file instead.
const (
	churnCreate   = iota // a file under a fresh name
	churnMove            // a file to a fresh name, in its directory or another
	churnReplace         // a file moved over another
	churnRemove          // a file removed
	churnRecreate        // a file created under a name a step freed
	churnMoveDir         // a directory, and all below it, to a fresh name
	churnKinds
)

// churner is one client's churn. Every name it makes starts with prefix, so
// clients churning in one directory never touch each other's names.
type churner struct {
	e      *env
	d      Driver
	prefix string
	dirs   []string // the directories files are made in and moved between
	live   []string // the files that exist
	freed  []string // the names a remove or a move freed
	next   int      // the number of the next fresh name
}

// fresh is a name in dir no step has used, starting with kind.
func (c *churner) fresh(dir, kind string) string {
	c.next++
	return path.Join(dir, fmt.Sprintf("%s%s%d", c.prefix, kind, c.next))
}

// mkdir makes a directory under a fresh name in parent, and churns in it.
func (c *churner) mkdir(ctx context.Context, parent string) error {
	p := c.fresh(parent, "d")
	if err := c.d.Mkdir(ctx, p); err != nil {
		return fmt.Errorf("mkdir %s: %w", p, err)
	}
	c.e.model.Mkdir(p)
	c.dirs = append(c.dirs, p)

	return nil
}

// pick removes and returns a seeded element of *from.
func (c *churner) pick(from *[]string) string {
	i := c.e.rng.IntN(len(*from))
	p := (*from)[i]
	*from = slices.Delete(*from, i, i+1)

	return p
}

func (c *churner) run(ctx context.Context, steps int) error {
	for range steps {
		if err := c.step(ctx, c.e.rng.IntN(churnKinds)); err != nil {
			return err
		}
	}

	return nil
}

func (c *churner) step(ctx context.Context, kind int) error {
	switch {
	case kind == churnMove && len(c.live) > 0:
		from := c.pick(&c.live)
		to := c.fresh(c.dirs[c.e.rng.IntN(len(c.dirs))], "f")
		if err := c.rename(ctx, from, to); err != nil {
			return err
		}
		c.live = append(c.live, to)
		c.freed = append(c.freed, from)
	case kind == churnReplace && len(c.live) > 1:
		from := c.pick(&c.live)
		to := c.live[c.e.rng.IntN(len(c.live))]
		if err := c.rename(ctx, from, to); err != nil {
			return err
		}
		c.freed = append(c.freed, from)
	case kind == churnRemove && len(c.live) > 0:
		p := c.pick(&c.live)
		if err := c.d.Remove(ctx, p); err != nil {
			return fmt.Errorf("remove %s: %w", p, err)
		}
		c.e.model.Remove(p)
		c.freed = append(c.freed, p)
	case kind == churnRecreate && len(c.freed) > 0:
		return c.create(ctx, c.pick(&c.freed))
	case kind == churnMoveDir && len(c.dirs) > 1:
		return c.moveDir(ctx)
	default:
		return c.create(ctx, c.fresh(c.dirs[c.e.rng.IntN(len(c.dirs))], "f"))
	}

	return nil
}

func (c *churner) create(ctx context.Context, p string) error {
	if err := c.e.writeFile(ctx, c.d, p); err != nil {
		return err
	}
	c.live = append(c.live, p)

	return nil
}

func (c *churner) rename(ctx context.Context, from, to string) error {
	if err := c.d.Rename(ctx, from, to); err != nil {
		return fmt.Errorf("rename %s to %s: %w", from, to, err)
	}
	c.e.model.Rename(from, to)

	return nil
}

// moveDir moves a directory other than the first, the root of the churn,
// to a fresh name beside it; the files and freed names below it move too,
// and its old name is freed.
func (c *churner) moveDir(ctx context.Context) error {
	i := 1 + c.e.rng.IntN(len(c.dirs)-1)
	from := c.dirs[i]
	to := c.fresh(path.Dir(from), "d")
	if err := c.rename(ctx, from, to); err != nil {
		return err
	}
	below := from + "/"
	for _, names := range []*[]string{&c.dirs, &c.live, &c.freed} {
		for j, p := range *names {
			if p == from {
				(*names)[j] = to
			} else if strings.HasPrefix(p, below) {
				(*names)[j] = to + "/" + p[len(below):]
			}
		}
	}
	c.freed = append(c.freed, from)

	return nil
}
