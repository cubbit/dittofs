package stress

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path"
	"time"
)

// Scenario is one seeded sequence of client calls. The seed fixes every call
// and every byte written, so a failing seed replays the same run.
type Scenario struct {
	Name string
	run  func(ctx context.Context, e *env) error
}

// Scenarios is every scenario, in the order a run takes them.
func Scenarios() []Scenario {
	return []Scenario{
		{Name: "tree", run: tree},
	}
}

// env is what a scenario's calls draw on: its drivers, each timed, the model
// it applies their answers to, its seeded source and its scale.
type env struct {
	drivers []Driver
	model   *Model
	rng     *rand.Rand
	scale   Scale
	buf     []byte
}

// Run runs s with seed at sc over drivers, applying each answered call to m,
// then checks the first driver's tree against m. Every call is timed into
// rec, the check's excepted, and the run's figures are returned. An error
// names the scenario and the seed, so the run can be replayed.
func Run(ctx context.Context, s Scenario, drivers []Driver, m *Model, seed uint64, sc Scale, rec *Recorder) (Figures, error) {
	if len(drivers) == 0 {
		return Figures{}, fmt.Errorf("scenario %s, seed %d: no driver", s.Name, seed)
	}
	e := &env{model: m, rng: rand.New(rand.NewPCG(seed, 0)), scale: sc, buf: make([]byte, sc.MaxWrite)}
	for _, d := range drivers {
		e.drivers = append(e.drivers, Timed(d, rec))
	}

	start := time.Now()
	err := s.run(ctx, e)
	elapsed := time.Since(start)
	if err == nil {
		err = Check(ctx, drivers[0], m)
	}
	if err != nil {
		return Figures{}, fmt.Errorf("scenario %s, seed %d: %w", s.Name, seed, err)
	}

	return rec.Figures(elapsed), nil
}

// tree makes directories TreeDepth levels deep, TreeFanout in each, and
// writes files in each one, the root included.
func tree(ctx context.Context, e *env) error {
	return e.fillDir(ctx, e.drivers[0], ".", e.scale.TreeDepth)
}

func (e *env) fillDir(ctx context.Context, d Driver, dir string, depth int) error {
	for i := range e.rng.IntN(e.scale.MaxFilesPerDir + 1) {
		if err := e.writeFile(ctx, d, path.Join(dir, fmt.Sprintf("f%d", i))); err != nil {
			return err
		}
	}
	if depth == 0 {
		return nil
	}
	for i := range e.scale.TreeFanout {
		p := path.Join(dir, fmt.Sprintf("d%d", i))
		if err := d.Mkdir(ctx, p); err != nil {
			return fmt.Errorf("mkdir %s: %w", p, err)
		}
		e.model.Mkdir(p)
		if err := e.fillDir(ctx, d, p, depth-1); err != nil {
			return err
		}
	}

	return nil
}

// writeFile creates p and writes it front to back in seeded writes, leaving
// a seeded hole before some of them, then syncs and closes it.
func (e *env) writeFile(ctx context.Context, d Driver, p string) (err error) {
	f, err := d.Create(ctx, p)
	if err != nil {
		return fmt.Errorf("create %s: %w", p, err)
	}
	e.model.Create(p)
	defer func() {
		if cerr := f.Close(ctx); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", p, cerr))
		}
	}()

	var off int64
	for range e.rng.IntN(e.scale.MaxWritesPerFile + 1) {
		if e.rng.IntN(2) == 0 {
			off += e.rng.Int64N(int64(e.scale.MaxHole) + 1)
		}
		n := 1 + e.rng.IntN(e.scale.MaxWrite)
		fill := Fill{Kind: FillKind(e.rng.IntN(int(fillKinds))), Seed: e.rng.Uint64()}
		buf := e.buf[:n]
		fill.Bytes(buf, 0)
		if err := f.WriteAt(ctx, buf, off); err != nil {
			return fmt.Errorf("write %s, %d bytes at offset %d: %w", p, n, off, err)
		}
		e.model.Write(p, off, int64(n), fill)
		off += int64(n)
	}
	if err := f.Sync(ctx); err != nil {
		return fmt.Errorf("sync %s: %w", p, err)
	}

	return nil
}
