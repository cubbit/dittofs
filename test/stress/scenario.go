package stress

import (
	"context"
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
	// prepare makes what the run writes from again and again, once, before
	// the run is timed.
	prepare func(e *env)
}

// Scenarios is every scenario, in the order a run takes them.
func Scenarios() []Scenario {
	return []Scenario{
		{Name: "tree", run: tree},
		{Name: "large", run: large, prepare: (*env).makePrefill},
		{Name: "small-files", run: smallFiles},
		{Name: "overwrite", run: overwrite},
		{Name: "churn", run: churn},
		{Name: "clients", run: clients},
		{Name: "restart", run: restart, prepare: (*env).makePrefill},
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
	// prefill holds one made buffer per fill kind, which the large scenario
	// writes instead of making each write's bytes itself.
	prefill [fillKinds]prefill
	// restart restarts the first driver's server; nil when that driver is
	// no Restarter.
	restart func(context.Context) error
}

// Run runs s with seed at sc over drivers, each a client of one tree,
// applying each answered call to m, then checks the first driver's tree
// against m. The clients scenario runs every driver at once; the others run
// over the first. Every call is timed into
// rec, the check's excepted, and the run's figures are returned. An error
// names the scenario and the seed, so the run can be replayed.
func Run(ctx context.Context, s Scenario, drivers []Driver, m *Model, seed uint64, sc Scale, rec *Recorder) (Figures, error) {
	if len(drivers) == 0 {
		return Figures{}, fmt.Errorf("scenario %s, seed %d: no driver", s.Name, seed)
	}
	e := &env{model: m, rng: rand.New(rand.NewPCG(seed, 0)), scale: sc, buf: make([]byte, sc.maxWrite())}
	for _, d := range drivers {
		e.drivers = append(e.drivers, Timed(d, rec))
	}
	if r, ok := drivers[0].(Restarter); ok {
		e.restart = r.Restart
	}
	if s.prepare != nil {
		s.prepare(e)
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
	f, err := e.create(ctx, d, p)
	if err != nil {
		return err
	}
	defer e.close(ctx, f, p, &err)

	var off int64
	for range e.rng.IntN(e.scale.MaxWritesPerFile + 1) {
		if e.rng.IntN(2) == 0 {
			off += e.rng.Int64N(int64(e.scale.MaxHole) + 1)
		}
		n := 1 + e.rng.IntN(e.scale.MaxWrite)
		if err := e.write(ctx, f, p, off, n); err != nil {
			return err
		}
		off += int64(n)
	}
	if err := f.Sync(ctx); err != nil {
		return fmt.Errorf("sync %s: %w", p, err)
	}

	return nil
}
