package journal

import (
	"log/slog"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// The journal's clock, settings and descriptor budget, declared in
// internal/core because the internal packages read them. Each one's contract
// is documented at its declaration.
type (
	Clock            = core.Clock
	Settings         = core.Settings
	DescriptorBudget = core.DescriptorBudget
)

// SyncBound is the longest a record waits to be made durable by a sync of its
// own accord, when no Sync names its file.
const SyncBound = core.SyncBound

// NewDescriptorBudget returns a budget of limit open descriptors, shared by
// every journal opened with it. A limit of zero means a quarter of the
// process's open-file limit.
func NewDescriptorBudget(limit int) *DescriptorBudget {
	return core.NewDescriptorBudget(limit)
}

// Option configures Init, Open or Restamp. A zero Option is ignored.
//
// decision: options are appended to the calls' signatures as a variadic
// parameter, so a call written with only the parameters the journal's
// contract names still compiles. Every option but the clock has a default;
// Open refuses to run without a clock. The function an option applies is
// unexported, so only code inside the journal's tree can write an option.
type Option struct {
	apply func(*core.Config)
}

// WithClock makes the journal read time from c. Open requires it: a journal
// never falls back to the system clock on its own, so a test that forgets its
// clock fails at once instead of running on real time.
func WithClock(c Clock) Option {
	return Option{func(cfg *core.Config) { cfg.Clock = c }}
}

// WithStorage makes the journal reach its directory and files through fs
// instead of the operating system's. Its parameter type is internal, so only
// code inside the journal's tree can build a value to pass: code outside it
// takes one from the journaltest kit, as the crash-simulating seam and the
// kit's HoldFS are. Without it the journal uses the operating
// system's files.
func WithStorage(fs storage.FS) Option {
	return Option{func(cfg *core.Config) { cfg.Storage = fs }}
}

// WithSettings sets the journal's settings. Without it every setting takes its
// default.
func WithSettings(s Settings) Option {
	return Option{func(cfg *core.Config) { cfg.Settings = s }}
}

// WithFormatVersion sets the installation's active journal format version,
// the version Init writes into the format file and a journal writes into its
// records, segment headers and catalogs. Zero reads as the first version.
// Init and Open refuse a version this binary does not read.
func WithFormatVersion(v uint16) Option {
	return Option{func(cfg *core.Config) { cfg.FormatVersion = v }}
}

// MaxBytesFor returns the maximum footprint a journal in dir would open with
// under opts, as Open resolves it: the MaxBytes the last WithSettings names,
// or 80% of the device holding dir when none is named and the storage reports
// the device's size, raised to the journal's first spare stock when 80%
// would not hold it. Zero leaves the journal without a maximum, as when its
// storage reports no positive device size.
func MaxBytesFor(dir string, opts ...Option) (int64, error) {
	cfg, err := resolveConfig(dir, opts)
	if err != nil {
		return 0, err
	}
	max, _, _, err := resolveMax(cfg.Storage, resolveDefaults(cfg.Settings))
	if err != nil {
		return 0, err
	}
	return max, nil
}

// SettingsOf returns the settings opts give a journal, before Open resolves
// their defaults: the Settings of the last WithSettings among them.
func SettingsOf(opts ...Option) Settings {
	var cfg core.Config
	for _, o := range opts {
		if o.apply != nil {
			o.apply(&cfg)
		}
	}
	return cfg.Settings
}

// SegmentCapOf returns the segment cap s names: the test-only override, or
// the format's constant when none is set.
func SegmentCapOf(s Settings) int64 {
	return core.SegmentCapOf(s)
}

// WithMountProbe makes Init and Open run the platform check over the inputs g
// gathers for the directory, rather than over what the platform's own probe
// reads. Without it the check runs the platform's own probe.
//
// decision: the parameter is an internal type, as WithStorage's is, so only
// code inside the journal's tree can build one and no public method joins
// Journal or its value types. It exists for the journal's own tests, which
// cannot produce a refusal the platform of the host running them can name —
// a host whose mounts the check refuses shapes the answer rather than the
// rules. Withdrawn when a caller outside the tree ever needs to name the
// platform check's inputs, by giving them a type that tree can export.
func WithMountProbe(g storage.Gather) Option {
	return Option{func(cfg *core.Config) { cfg.MountProbe = g }}
}

// WithDescriptorBudget makes the journal hold its segment descriptors under b,
// a budget shared with the other journals of the process. Without it the
// journal gets a budget of its own, at the default limit.
func WithDescriptorBudget(b *DescriptorBudget) Option {
	return Option{func(cfg *core.Config) { cfg.Budget = b }}
}

// WithTracer makes the journal trace its operations through t. Without it the
// journal traces nothing.
func WithTracer(t Tracer) Option {
	return Option{func(cfg *core.Config) { cfg.Tracer = t }}
}

// WithLogger makes the journal log through l. Without it, or with a nil l,
// the journal logs nothing.
func WithLogger(l *slog.Logger) Option {
	if l == nil {
		l = slog.New(slog.DiscardHandler)
	}
	return Option{func(cfg *core.Config) { cfg.Logger = l }}
}

// WithSparesReady makes Open call f with the opened journal's spare-pool wait
// before it returns, so the caller — a test fixture, whose journal is real
// after Open hands it over while the pool's first spares are still being made
// in the background — can block until the pool settles at the targets Open
// itself sized. The wait reaches Open's own core, whose targets are the ones
// its build sized, so the sizing has one home.
//
// decision: the parameter is a callback over an internal type, as WithStorage's
// is, so only code inside the journal's tree can write one. The journal now
// reports the settle through SparesReady, but a caller that must block until
// it still needs the wait, which a poll of that report cannot give it.
func WithSparesReady(f func(core.SparesWait)) Option {
	return Option{func(cfg *core.Config) { cfg.SparesReady = f }}
}

// WithIdlePassReady makes Open call f with the opened journal's idle-sealer
// pass wait before it returns, so a test can advance the clock and wait for
// the pass the advance releases. It is the idle sealer's counterpart of
// WithSparesReady, and off the journal's public surface for the same reason.
func WithIdlePassReady(f func(core.IdlePass)) Option {
	return Option{func(cfg *core.Config) { cfg.IdlePassReady = f }}
}

// NewOption builds an Option from a configuration function. Its parameter
// type is internal, so only code inside the journal's tree can call it: it
// is the door the test components use to add an option of their own without
// a public With* function per hook.
func NewOption(apply func(*core.Config)) Option {
	return Option{apply: apply}
}

// withAcknowledged makes the open pass over a read inside ranges that no
// bounded attempt completes as bytes that verify as nothing, so the scan
// resynchronises past a range nothing names instead of the open refusing
// it: the open AcknowledgeUnreadable runs.
func withAcknowledged(ranges []SegmentRange) Option {
	return Option{func(cfg *core.Config) { cfg.Acknowledged = ranges }}
}
