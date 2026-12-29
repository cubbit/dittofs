package commands

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/spf13/cobra"
)

func newStartCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the DittoFS server",
		Long: `Start the DittoFS server in the foreground with the specified configuration.

The server runs until it receives SIGINT or SIGTERM, then stops and exits
zero once every part stopped. SIGHUP applies the provisioning file again,
as dfs start applies it, with the host as actor. A start that fails for its own reason exits
non-zero, even when a signal arrived while it failed. Run it under a
process supervisor (systemd, Docker) to keep it in the background.

With --initialise-if-empty, for development and tests only, a start over
storage holding nothing, no metadata store and every journal directory
present and empty, first runs dfs init's step, the administrator's password
flags included, then starts. Over any other storage the start answers as
without it.

Examples:
  # Start with the default configuration
  dfs start

  # Start with debug logging
  DITTOFS_LOGGING_LEVEL=debug dfs start

  # Start with a custom config file
  dfs start --config /etc/dittofs/config.yaml

  # Development only: initialise empty storage, then start
  dfs start --initialise-if-empty`,
		Args: cobra.NoArgs,
		RunE: runStart,
	}
	// decision: the option is for development and tests only, and off by
	// default, as RFC 13 §2.2 requires. It acts only on the start check's
	// "not initialised" verdict with every journal directory present and
	// empty, and answers any other storage as a start without it does: the
	// check reads a journal directory holding a stray file, or missing, as no
	// journal too, and initialising there would leave a key file and a
	// half-initialised store that the journal's own init then refuses. A
	// present store, even one an interrupted init left, is never initialised:
	// a late-mounted volume or someone else's install must not be finished by
	// a start; the install itself refuses a store that gained an installation
	// after the check (install.Deps.FreshOnly). The ceiling: a volume that is
	// not mounted yet leaves its mount point an empty directory, so while the
	// other paths are empty too the option installs on the root filesystem
	// beneath it, and the volume hides that installation once mounted; a
	// freshly formatted ext4 volume holds lost+found and is refused, other
	// filesystems have an empty root. Withdrawn if a deployment needs it in
	// production, which RFC 13 §2.2 forbids. The verdict it keys on is
	// overturned if the start check gains a verdict of its own for empty
	// journal directories: the option then keys on it alone.
	cmd.Flags().Bool("initialise-if-empty", false,
		"development and tests only: "+
			"initialise the node when its storage holds nothing, then start")
	cmd.Flags().String("admin-password-file", "",
		"with --initialise-if-empty: "+
			"file holding the administrator's first password, at most 4 KiB")
	cmd.Flags().String("admin-password-env", "",
		"with --initialise-if-empty: "+
			"environment variable holding the administrator's first password")
	cmd.MarkFlagsMutuallyExclusive("admin-password-file", "admin-password-env")

	return cmd
}

// runStart reads the bootstrap, refuses v1's control-plane database, reads the
// node's identity from the journal directories' node-id copies, runs the
// start check over the store and journals it finds, opens the metadata
// store's KV, builds and starts the node, and stops it on SIGINT or SIGTERM.
// A store with no directory, FoundationDB's, is opened by the check, after
// its v1 refusal, which reads only local directories, and is read by it.
// Each error names the step that failed.
func runStart(cmd *cobra.Command, _ []string) error {
	configPath, _ := cmd.Flags().GetString("config")

	initEmpty, _ := cmd.Flags().GetBool("initialise-if-empty")
	for _, flag := range []string{"admin-password-file", "admin-password-env"} {
		if cmd.Flags().Changed(flag) && !initEmpty {
			return fmt.Errorf("--%s is read only with --initialise-if-empty", flag)
		}
	}

	file, env, err := adminPasswordFlags(cmd)
	if err != nil {
		return err
	}
	// The handler is installed first, so a signal while the store opens or
	// the node is built stops the start rather than killing the process;
	// Start then returns at once and the node is stopped.
	base := cmd.Context()
	ctx, unnotify := signal.NotifyContext(base, syscall.SIGINT, syscall.SIGTERM)
	defer unnotify()
	// Once a signal arrived, a second one ends the process at once.
	context.AfterFunc(ctx, unnotify)
	// decision: SIGHUP applies the provisioning file at once, with the host
	// as actor, outside the operation runner that drives the API's reload:
	// an operation no call started reads as the schedule, while a signal's
	// apply is the host's. So it has no operation record to follow, and a
	// crash during it resumes nothing; its one transaction leaves nothing
	// half-applied. It shares the API reload's lock. The handler is
	// installed before the node starts, since Go's default for SIGHUP ends
	// the process; a signal before Start returns is handled once it has.
	// Withdraw this, for a host-actor operation, if operators need to follow
	// a signal's reload as an operation.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	cfg, err := bootstrap.MustLoad(configPath, hostEnvWithout(env))
	if err != nil {
		return err
	}
	if configPath == "" {
		// decision: the v1 check probes beside the bootstrap MustLoad read:
		// --config's, else DITTOFS_CONFIG's, else the default. So v1's XDG
		// default database, $XDG_CONFIG_HOME/dittofs/controlplane.db, is probed
		// only when neither names a file; a bootstrap named elsewhere probes
		// beside that file and at the fixed /data paths only. Overturned by a
		// v1 deployment that kept its database at the XDG default while its
		// bootstrap moved elsewhere.
		configPath = cmp.Or(os.Getenv("DITTOFS_CONFIG"), bootstrap.GetDefaultConfigPath())
	}
	// The v1 check reads nothing of the bootstrap, so it runs before the
	// bootstrap's own checks: over a v1 directory it is the first refusal.
	//
	// decision: it still runs after MustLoad, which needs --config's path,
	// and before InitLogger, so a v1 bootstrap that this version's load
	// refuses gets that config error, not the v1 refusal, and the check's
	// permission warning goes to the default handler, as text on stderr,
	// not to the configured log. Both are safe, as nothing is opened yet.
	// Overturned if operators upgrading from v1 report the config error as
	// unhelpful: then the check moves before MustLoad, deriving the path
	// from the flag alone.
	if err := refuseV1(filepath.Join(filepath.Dir(configPath), "controlplane.db"), v1Databases()); err != nil {
		return err
	}
	if err := bootstrap.InitLogger(cfg); err != nil {
		return err
	}
	clock := newSystemClock()
	if err := checkKV(cfg); err != nil {
		return err
	}
	// The node-id copies are read before the store or any journal is opened,
	// so a refusal over them leaves both as they were. It therefore comes
	// before the start check's verdicts too: a copy that differs is reported
	// even where the check would refuse, as it does devices that name
	// different installations.
	if cfg.Node.ID, err = bootstrap.NodeID(cfg); err != nil {
		return fmt.Errorf("reading the node's identity: %w", err)
	}
	devices := make([]string, 0, len(cfg.Journals))
	for _, j := range cfg.Journals {
		devices = append(devices, j.Path)
	}
	// store is the metadata store's KV, held here until node.New takes it
	// over: every return before that closes it.
	var store kv.KV
	defer func() {
		if store != nil {
			if err := store.Close(); err != nil {
				slog.Warn("dfs: the metadata store did not close clean", "err", err)
			}
		}
	}()
	storeDir := cfg.Metadata.Badger.Path
	var open func(context.Context) (kv.KV, error)
	if cfg.Metadata.Backend == "foundationdb" {
		// A cluster has no directory to probe: the check opens the store,
		// once its local refusals have passed, so a v1 host never reaches
		// the cluster or writes this node's clock ceiling to it, and reads
		// it through the KV the node then takes.
		storeDir = ""
		open = func(ctx context.Context) (kv.KV, error) {
			stage(base, stageOpen, ctx)
			var err error
			if store, err = openStore(ctx, base, cfg, clock); err == nil {
				stage(base, stageOpened, ctx)
			}
			return store, err
		}
	}

	// Both wrapping keys are checked before anything opens. A missing key file
	// passes: on a host not initialised yet the start check says to run dfs
	// init, and on an installed one the node refuses the file by its path.
	//
	// decision: the rest of Bootstrap.Validate is left out on purpose: it would
	// refuse hosts a start runs on today, which the two required keys do not
	// ask for. The cost is that a start does not check the owner and mode of a
	// RUNTIME_DIRECTORY it is given. Overturned when a start must refuse one
	// that another user can write.
	if err := cfg.ValidateKeys(true); err != nil {
		return err
	}

	stage(base, stagePreflight, ctx)
	err = node.Preflight(ctx, storeDir, open, v1ProbeRoot(cfg.Metadata.Badger.Path, devices), devices, clock)
	stage(base, stagePreflightReturned, ctx)

	if initEmpty && errors.Is(err, node.ErrNotInitialised) && emptyDirs(devices) {
		// The store the check opened, FoundationDB's, is initialised in place;
		// a Badger store opens here, and either goes on to the node.
		openOnce := func(ctx context.Context) (kv.KV, error) {
			if store != nil {
				return store, nil
			}

			return openStore(ctx, base, cfg, clock)
		}
		// A failure before the open returns no store: the one the check
		// opened stays in store, for the return to close.
		var initialised kv.KV

		initialised, err = initialise(ctx, cmd.OutOrStdout(), cfg, clock, openOnce, file, env, true)
		if initialised != nil {
			store = initialised
		}

		if err != nil {
			return fmt.Errorf("initialising the node: %w", err)
		}
	}
	if err != nil {
		// A check the signal cancelled, its store's open included, ends the
		// start on the signal: the only thing open is a store with no
		// directory, which the return closes, so the command exits zero as
		// a stopped start does. A
		// refusal of the check's own exits non-zero under a signal too.
		if ctx.Err() != nil && base.Err() == nil && onlyCanceled(err) {
			slog.Info("dfs: the start ended on a termination signal", "err", err)
			return nil
		}
		return fmt.Errorf("the start check: %w", err)
	}
	// The tracing provider is built after the start's refusals, so a refused
	// start builds no exporter, and before a Badger store opens, so a start
	// refused on its endpoint opens no store directory; a store opened before
	// the check, as --initialise-if-empty opens one, is closed by the return.
	tracer, stopTracing, err := devTracing(shutdownBound)
	if err != nil {
		return fmt.Errorf("building the tracing provider: %w", err)
	}
	defer func() {
		if err := stopTracing(context.Background()); err != nil {
			slog.Warn("dfs: the trace provider did not shut down clean", "err", err)
		}
	}()
	// The local socket's default path is in the runtime directory, which the
	// node does not make, so the start makes it here, after every refusal
	// above and before the node starts.
	if _, err := bootstrap.MakeRuntimeDir(os.Environ()); err != nil {
		return fmt.Errorf("making the runtime directory: %w", err)
	}

	if store == nil {
		if store, err = openStore(ctx, base, cfg, clock); err != nil {
			return err
		}
	}
	nodeCfg := node.Config{
		Bootstrap: *cfg,
		KV:        store,
		Clock:     clock,
		Metrics:   metrics.New(Version, Commit),
		Logger:    slog.Default(),
		Tracer:    tracer,
	}
	if f, ok := base.Value(journalKey{}).(func(any)); ok {
		f(&nodeCfg.Journal)
	}
	n, err := node.New(nodeCfg)
	// node.New owns the KV from here on: a New that fails closes it.
	store = nil
	if err != nil {
		return fmt.Errorf("building the node: %w", err)
	}

	stage(base, stageStart, ctx)
	startErr := n.Start(ctx)
	if startErr == nil {
		reloadOnHangup(ctx, n, cfg.Provisioning.File, hup)
	}
	stage(base, stageStartReturned, ctx)
	signalled := ctx.Err() != nil && base.Err() == nil
	// ended decides both the record below and the exit code, so the tests
	// that read the record read the value the exit code is answered from.
	ended := endedBySignal(startErr, signalled)
	if signalled {
		if ended {
			slog.Info("dfs: the start ended on a termination signal", "err", startErr)
		}
		slog.Info("dfs: stopping on a termination signal")
	}
	stopErr := n.Stop(base)
	if stopErr == nil {
		slog.Info("dfs: stopped")
	}
	return answer(startErr, ended, stopErr)
}

// reloadOnHangup applies n's provisioning file, file, at each SIGHUP hup
// delivers, until ctx ends.
func reloadOnHangup(ctx context.Context, n *node.Node, file string, hup <-chan os.Signal) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			if file == "" {
				slog.Info("dfs: SIGHUP: the bootstrap names no provisioning file to apply")
				continue
			}
			if err := n.ReloadProvisioning(ctx); err != nil {
				slog.Warn("dfs: SIGHUP: the provisioning file was not applied", "err", err)
				continue
			}
			slog.Info("dfs: SIGHUP: the provisioning file applied")
		}
	}
}

// emptyDirs reports whether every directory in dirs exists and holds nothing.
func emptyDirs(dirs []string) bool {
	for _, dir := range dirs {
		if ents, err := os.ReadDir(dir); err != nil || len(ents) != 0 {
			return false
		}
	}

	return true
}

// openStore opens the metadata store's KV, answering ctx's error for an open
// ctx ended, and wraps it in base's kvKey hook, if any, so every reader of
// the store, the start check included, sees the wrapped KV.
func openStore(ctx, base context.Context, cfg *bootstrap.Bootstrap, clock systemClock) (kv.KV, error) {
	store, err := openKV(ctx, cfg, clock)
	if err != nil {
		// A backend may report an open its caller canceled as an error of
		// its own, FoundationDB's as a deadline: the context's error is the
		// answer instead, as it is for the start check's store read, and
		// the backend's own stays in the message.
		if ctx.Err() != nil {
			err = fmt.Errorf("%w (the backend answered: %v)", ctx.Err(), err)
		}
		return nil, fmt.Errorf("opening the metadata store: %w", err)
	}
	if wrap, ok := base.Value(kvKey{}).(func(kv.KV) kv.KV); ok {
		store = wrap(store)
	}
	return store, nil
}

// stageKey keys a hook in the command's context that runs at each stage of
// runStart, given the stage and the signal context: a test delivers a signal
// there, so it lands at a known stage rather than at a timing. Production
// sets none.
type stageKey struct{}

// kvKey keys a hook in the command's context that wraps the metadata
// store's KV right after it opens, before the start check or the node reads
// it: a test holds one store call there, so the process is killed at a known
// call rather than at a timing, or records the store's Close. Production
// sets none.
type kvKey struct{}

// journalKey keys a hook in the command's context that is handed the address
// of the node Config's Journal options before node.New: a test gives the
// node's journals a small pool there, a few spares of a small segment, so a
// node that waits for its spares before it answers ready does not hold a
// full-size pool on a test host's disk. Production sets none.
//
// decision: the hook takes the field's address as any, so neither this file
// nor the test names a type the import rules keep from it: dfs start does not
// import the journal, and the test does not import the node. Overturned if
// the hook ever needs a field typed by a package this file may import.
type journalKey struct{}

// The stages a stageKey hook is called at: before the start check, as it
// opens a store with no directory and once that open succeeded, and once the
// check returned, and before Start and once it returned, each "returned"
// stage before the command reads whether a signal arrived.
const (
	stageOpen              = "open"
	stageOpened            = "opened"
	stagePreflight         = "preflight"
	stagePreflightReturned = "preflight-returned"
	stageStart             = "start"
	stageStartReturned     = "start-returned"
)

// stage runs base's stageKey hook, if any, at name.
func stage(base context.Context, name string, signal context.Context) {
	if f, ok := base.Value(stageKey{}).(func(string, context.Context)); ok {
		f(name, signal)
	}
}

// endedBySignal reports whether a termination signal, not a failure of its
// own, ended a start that failed: a signal arrived and every error Start
// returned is the signal's cancellation. A start that failed for its own
// reason while a signal arrived did not end on it, even when another of its
// errors is a cancellation.
func endedBySignal(startErr error, signalled bool) bool {
	return signalled && onlyCanceled(startErr)
}

// onlyCanceled reports whether err is non-nil and every leaf of its tree,
// through both forms of Unwrap, is context.Canceled.
func onlyCanceled(err error) bool {
	switch u := err.(type) {
	case interface{ Unwrap() []error }:
		errs := u.Unwrap()
		for _, e := range errs {
			if !onlyCanceled(e) {
				return false
			}
		}
		return len(errs) > 0
	case interface{ Unwrap() error }:
		if inner := u.Unwrap(); inner != nil {
			return onlyCanceled(inner)
		}
	}
	return errors.Is(err, context.Canceled)
}

// answer is the command's error once the node stopped: a Start that failed
// but did not end on a termination signal, naming its step, joined with
// Stop's; otherwise Stop's alone, so a signal exits zero once every part
// stopped.
func answer(startErr error, ended bool, stopErr error) error {
	if startErr != nil && !ended {
		return errors.Join(fmt.Errorf("starting the node: %w", startErr), stopped(stopErr))
	}
	return stopped(stopErr)
}

// stopped is the command's answer to Stop's error: nil when every part
// stopped, else the error naming the stop step that failed or missed its
// bound, which exits non-zero.
func stopped(err error) error {
	if err != nil {
		return fmt.Errorf("stopping the node: %w", err)
	}
	return nil
}

// v1ProbeRoot is the one extra root the start check reads for a pre-journal
// (v1) layout, beside the devices: `blocks` in the store directory's parent.
//
// decision: v1 kept its data under `<state dir>/blocks` unless its
// blockstore.journal.path said otherwise. That key is gone, so the root is
// derived from the store's path, which the file or
// `DITTOFS_METADATA_BADGER_PATH` sets, or the loader defaulting it to
// `<state dir>/metadata`: `blocks` beside it. It is v1's default root when
// the store sits at `<state dir>/metadata`; with the store anywhere else the
// probe can miss a default v1 layout. A layout found there refuses a start
// before anything opens. The check takes one extra root, so the store
// directory's parent itself and a custom v1 root stay unprobed until the
// start check takes more than one.
// Without an absolute store path with a parent below the root (a store at
// /x would probe /blocks), the first device stands in, probed twice with no
// effect, and "" is left for no device at all, which the check refuses
// before it probes: an empty root would be read as the working directory.
func v1ProbeRoot(store string, devices []string) string {
	if store != "" {
		p := filepath.Clean(store)
		parent := filepath.Dir(p)

		if filepath.IsAbs(p) && filepath.Dir(parent) != parent {
			return filepath.Join(parent, "blocks")
		}
	}

	if len(devices) > 0 {
		return devices[0]
	}

	return ""
}
