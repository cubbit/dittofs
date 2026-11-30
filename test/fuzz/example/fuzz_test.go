package example

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/fuzz"
)

// keys is how many keys the target uses: few, so steps meet on one key.
const keys = 4

// absent is the value of a key that has none.
const absent = -1

// system is the real side: the log and the filesystem under it, which a crash
// and a fault step reach.
type system struct {
	fs   *FS
	log  *Log
	opts []Option
}

// model is what the contract allows: per key its durable value and the values
// written since the last sync, which a crash may or may not keep, and the
// faults armed.
type model struct {
	durable  [keys]int
	volatile [keys][]int

	armedWrite bool
	armedFsync bool
}

func newModel() model {
	var m model
	for k := range m.durable {
		m.durable[k] = absent
	}

	return m
}

// current is the value a Get answers.
func (m model) current(key int) int {
	if n := len(m.volatile[key]); n > 0 {
		return m.volatile[key][n-1]
	}

	return m.durable[key]
}

// set records a write of key since the last sync.
func (m *model) set(key, value int) {
	m.volatile[key] = append(slices.Clone(m.volatile[key]), value)
}

// persist makes every current value durable.
func (m *model) persist() {
	for k := range keys {
		m.durable[k] = m.current(k)
		m.volatile[k] = nil
	}
}

// take returns the answer the next call must give, given the points it reaches
// in order: the first armed one fails it and is disarmed.
func take(points ...*bool) status {
	for _, armed := range points {
		if *armed {
			*armed = false

			return status{injected: true}
		}
	}

	return status{}
}

// status is the answer of a call that returns only an error.
type status struct {
	injected bool   // the call failed on an armed fault
	other    string // any other error
}

func statusOf(err error) status {
	if errors.Is(err, ErrInjected) {
		return status{injected: true}
	}

	if err != nil {
		return status{other: err.Error()}
	}

	return status{}
}

func (s status) String() string {
	switch {
	case s.other != "":
		return s.other
	case s.injected:
		return "injected fault"
	}

	return "ok"
}

// value is the answer of a Get.
type value int

func (v value) String() string {
	if v == absent {
		return "absent"
	}

	return fmt.Sprintf("0x%02x", int(v))
}

// readBack is every key's value after a crash, or why the log did not open.
type readBack struct {
	values [keys]value
	err    string
}

func (r readBack) String() string {
	if r.err != "" {
		return r.err
	}

	values := make([]string, keys)
	for k, v := range r.values {
		values[k] = v.String()
	}

	return strings.Join(values, " ")
}

func (s *system) get(key int) value {
	v, ok := s.log.Get(byte(key))
	if !ok {
		return absent
	}

	return value(v)
}

// reopen opens the log again over the same filesystem.
func (s *system) reopen() error {
	log, err := Open(s.fs, s.opts...)
	if err != nil {
		return err
	}

	s.log = log

	return nil
}

// expect checks a status answer against the one the model wants.
func expect(got fuzz.Result, want status) error {
	if got != fuzz.Result(want) {
		return fmt.Errorf("answered %s, want %s", got, want)
	}

	return nil
}

// newTarget is the log's target. The steps run with opts, which
// TestExampleFindsPlantedBug uses to plant the bug.
func newTarget(opts ...Option) fuzz.Target[*system, model] {
	key := fuzz.Enum("key", 0, 1, 2, 3)
	val := fuzz.Pattern("value")

	return fuzz.Target[*system, model]{
		Name: "example",
		Ops: []fuzz.Op[*system, model]{
			{
				Name:   "put",
				Covers: []string{"example.Log.Put"},
				Params: []fuzz.Param{key, val},
				Real: func(_ *fuzz.Env, s *system, a fuzz.Args) fuzz.Result {
					return statusOf(s.log.Put(byte(a.Int("key")), byte(a.Int("value"))))
				},
				Model: func(m model, a fuzz.Args, got fuzz.Result) ([]model, error) {
					want := take(&m.armedWrite)
					if !want.injected {
						m.set(a.Int("key"), a.Int("value"))
					}

					return []model{m}, expect(got, want)
				},
			},
			{
				Name:   "get",
				Covers: []string{"example.Log.Get"},
				Params: []fuzz.Param{key},
				Real: func(_ *fuzz.Env, s *system, a fuzz.Args) fuzz.Result {
					return s.get(a.Int("key"))
				},
				Model: func(m model, a fuzz.Args, got fuzz.Result) ([]model, error) {
					if want := value(m.current(a.Int("key"))); got != fuzz.Result(want) {
						return nil, fmt.Errorf("answered %s, want %s", got, want)
					}

					return []model{m}, nil
				},
			},
			{
				Name:   "delete",
				Covers: []string{"example.Log.Delete"},
				Params: []fuzz.Param{key},
				Real: func(_ *fuzz.Env, s *system, a fuzz.Args) fuzz.Result {
					return statusOf(s.log.Delete(byte(a.Int("key"))))
				},
				Model: func(m model, a fuzz.Args, got fuzz.Result) ([]model, error) {
					want := take(&m.armedWrite)
					if !want.injected {
						m.set(a.Int("key"), absent)
					}

					return []model{m}, expect(got, want)
				},
			},
			{
				Name:   "sync",
				Covers: []string{"example.Log.Sync"},
				Real: func(_ *fuzz.Env, s *system, _ fuzz.Args) fuzz.Result {
					return statusOf(s.log.Sync())
				},
				Model: func(m model, _ fuzz.Args, got fuzz.Result) ([]model, error) {
					// A failed sync makes nothing durable, and the values it
					// did not cover stay ones a crash may drop.
					want := take(&m.armedFsync)
					if !want.injected {
						m.persist()
					}

					return []model{m}, expect(got, want)
				},
			},
			{
				Name:   "compact",
				Covers: []string{"example.Log.Compact"},
				Real: func(_ *fuzz.Env, s *system, _ fuzz.Args) fuzz.Result {
					return statusOf(s.log.Compact())
				},
				Model: func(m model, _ fuzz.Args, got fuzz.Result) ([]model, error) {
					// A compaction writes, then syncs: a torn write fails it
					// before the sync can.
					want := take(&m.armedWrite, &m.armedFsync)
					if !want.injected {
						m.persist()
					}

					return []model{m}, expect(got, want)
				},
			},
			{
				// A process restart: the filesystem keeps what no sync
				// covered, so every value is still there.
				Name:   "restart",
				Covers: []string{"example.Log.Close"},
				Real: func(_ *fuzz.Env, s *system, _ fuzz.Args) fuzz.Result {
					return statusOf(errors.Join(s.log.Close(), s.reopen()))
				},
				Model: func(m model, _ fuzz.Args, got fuzz.Result) ([]model, error) {
					return []model{m}, expect(got, status{})
				},
			},
			{
				// A power loss. Which values written since the last sync
				// survive is the log's choice, so the step reads every key
				// back and the model goes on from what it finds.
				Name:   "crash",
				Covers: []string{"example.Log.Close"},
				Real: func(_ *fuzz.Env, s *system, _ fuzz.Args) fuzz.Result {
					err := errors.Join(s.log.Close(), s.fs.Crash(), s.reopen())
					if err != nil {
						return readBack{err: err.Error()}
					}

					var back readBack
					for k := range keys {
						back.values[k] = s.get(k)
					}

					return back
				},
				Model: modelCrash,
			},
			{
				Name:   "fault",
				Covers: []string{"fault:fs." + PointWrite, "fault:fs." + PointFsync},
				Params: []fuzz.Param{fuzz.Named("point", PointWrite, PointFsync)},
				Real: func(_ *fuzz.Env, s *system, a fuzz.Args) fuzz.Result {
					s.fs.Arm(a.Named("point"))

					return status{}
				},
				Model: func(m model, a fuzz.Args, got fuzz.Result) ([]model, error) {
					if a.Named("point") == PointWrite {
						m.armedWrite = true
					} else {
						m.armedFsync = true
					}

					return []model{m}, expect(got, status{})
				},
			},
		},
		NewReal: func(env *fuzz.Env) (*system, error) {
			s := &system{
				fs:   NewFS(env.TempDir),
				opts: opts,
			}
			if err := s.reopen(); err != nil {
				return nil, err
			}

			env.Cleanup(func() {
				_ = s.log.Close()
			})

			return s, nil
		},
		NewModel: newModel,
		Compare: func(_ fuzz.Step, _ fuzz.Result, s *system, m model) error {
			for k := range keys {
				if got, want := s.get(k), value(m.current(k)); got != want {
					return fmt.Errorf("key %d is %s, want %s", k, got, want)
				}
			}

			return nil
		},
		Key: func(m model) string {
			return fmt.Sprint(m)
		},
		Covers: []fuzz.Surface{
			fuzz.Interface[*Log](),
			fuzz.Faults("fs", Points()),
		},
		Uncovered: []fuzz.Omission{
			fuzz.Skipped(
				"calls_on_a_closed_log",
				"restart and crash close the log and open it in one step, "+
					"so no step calls a closed log",
			),
		},
	}
}

// modelCrash takes the values the crash left: each key must hold its durable
// value or one written since the last sync, and what it holds is durable now.
func modelCrash(m model, _ fuzz.Args, got fuzz.Result) ([]model, error) {
	back, ok := got.(readBack)
	if !ok || back.err != "" {
		return nil, fmt.Errorf("answered %s, want every key read back", got)
	}

	for k, v := range back.values {
		if int(v) != m.durable[k] && !slices.Contains(m.volatile[k], int(v)) {
			return nil, fmt.Errorf(
				"key %d is %s after the crash, want %s or one of the unsynced %v",
				k,
				v,
				value(m.durable[k]),
				m.volatile[k],
			)
		}

		m.durable[k] = int(v)
		m.volatile[k] = nil
	}

	return []model{m}, nil
}

// seeds are the paths a change to the log most likely breaks, written as text
// so they survive a change of the table.
var seeds = []string{
	// A synced value survives a crash.
	"put(key=0, value=0x01)\nsync()\ncrash()\nget(key=0)",
	// A failed sync fails, and the value it did not cover may be lost.
	"put(key=0, value=0x01)\nfault(point=fsync)\nsync()\ncrash()",
	// A torn put fails and leaves the old value, also after a restart.
	"put(key=0, value=0x01)\nfault(point=write)\nput(key=0, value=0x02)\nrestart()\nget(key=0)",
	// A compaction keeps the live keys and drops the deleted one.
	"put(key=0, value=0x01)\nput(key=1, value=0x02)\ndelete(key=0)\ncompact()\nrestart()",
	// A torn compaction fails and leaves the old log.
	"put(key=0, value=0x01)\nfault(point=write)\ncompact()\nrestart()",
}

// FuzzExample is the template a component target copies: text seeds, then
// fuzz.Fuzz, which checks the coverage declaration first.
func FuzzExample(f *testing.F) {
	target := newTarget()
	for _, seed := range seeds {
		f.Add(fuzz.Seed(target, seed))
	}

	fuzz.Fuzz(f, target)
}

// TestExampleFindsPlantedBug runs a fixed budget of random inputs: with the
// planted bug one fails and its trace names the lost record, and without it
// every one passes.
func TestExampleFindsPlantedBug(t *testing.T) {
	const budget = 100

	random := rand.New(rand.NewPCG(6960, 1))

	inputs := make([][]byte, budget)
	for i := range inputs {
		inputs[i] = make([]byte, 64)
		for j := range inputs[i] {
			inputs[i][j] = byte(random.Uint32())
		}
	}

	t.Run("without the bug", func(t *testing.T) {
		for i, data := range inputs {
			if err := fuzz.Exec(t, newTarget(), data); err != nil {
				t.Fatalf("input %d failed on a log without the bug:\n%v", i, err)
			}
		}
	})

	t.Run("with the bug", func(t *testing.T) {
		target := newTarget(withRecoveryBug())

		for i, data := range inputs {
			err := fuzz.Exec(t, target, data)
			if err == nil {
				continue
			}

			// The seeded source makes the first failing input, and its
			// trace, the same on every run.
			if i != 0 {
				t.Fatalf("input %d is the first to fail, want input 0:\n%v", i, err)
			}

			for _, line := range []string{
				"#11 put(key=1, value=0xf4) -> ok\n",
				"#12 restart() -> ok\n",
				"closest candidate: key 1 is absent, want 0xf4\n",
			} {
				if !strings.Contains(err.Error(), line) {
					t.Errorf("the failure does not say %q:\n%v", line, err)
				}
			}

			return
		}

		t.Fatalf("no input of %d found the planted bug", budget)
	})
}
