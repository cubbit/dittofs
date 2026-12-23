package commands

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

func newInitCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize a new installation",
		Long: `Initialize a new DittoFS installation: its metadata store, each journal
directory with the node's identity beside it, the administrator account
"admin" and the signing key, in the stores the server's configuration names.

The administrator's first password is read from a file or an environment
variable. With neither, a password is generated and printed once to standard
output, never to the log, and must be changed at the first sign-in.

The configuration must name both wrapping keys, keys.storage and
keys.protocol, and they must be two different keys. When either's local.file
names a file that does not exist and the metadata store is not yet
initialised, init creates it, a master key wrapped under
DITTOFS_ENCRYPTION_PASSPHRASE, and prints once where it is: copy it off the
host, since losing the storage key or the passphrase loses the data, and
losing the protocol key loses every secret sealed under it. An existing file
is used, never overwritten. With the passphrase unset, init refuses to
create one.

Run again after an interruption, init finishes what the interrupted run left;
over a finished installation it refuses and changes nothing.

Examples:
  # Initialize, generating the administrator's password
  dfs init

  # Initialize with the password in a file (one trailing newline is dropped)
  dfs init --admin-password-file /run/secrets/dittofs-admin

  # Initialize with the password in an environment variable
  DFS_ADMIN_PASSWORD=... dfs init --admin-password-env DFS_ADMIN_PASSWORD`,
		Args: cobra.NoArgs,
		RunE: runInit,
	}
	cmd.Flags().String("admin-password-file", "", "file holding the administrator's first password, at most 4 KiB")
	cmd.Flags().String("admin-password-env", "", "environment variable holding the administrator's first password")
	cmd.MarkFlagsMutuallyExclusive("admin-password-file", "admin-password-env")
	return cmd
}

// runInit reads the bootstrap and runs the initialisation step over the
// metadata store and the journal directories it names. Each error names the
// step that failed.
func runInit(cmd *cobra.Command, _ []string) (err error) {
	configPath, _ := cmd.Flags().GetString("config")

	file, env, err := adminPasswordFlags(cmd)
	if err != nil {
		return err
	}

	cfg, err := bootstrap.MustLoad(configPath, hostEnvWithout(env))
	if err != nil {
		return err
	}
	if err := bootstrap.InitLogger(cfg); err != nil {
		return err
	}
	if err := checkKV(cfg); err != nil {
		return err
	}
	// The node's identity is chosen before the store opens, as RFC 13 §2.2
	// has the initialisation generate it, and the store opens under it. An
	// identity read from a copy opens the store only: cfg keeps the host
	// file's, so InitNodeID adopts a copy only from a directory of this
	// installation.
	//
	// decision: the copies are read before the open, as dfs start reads them,
	// so a copy that differs from node.id is refused with start's words before
	// the store is touched. With node.id unset, a copy in a directory of
	// another installation names the identity the store opens under: the open
	// leaves only that identity's clock ceiling key, and the install step then
	// refuses the directory as another installation's. Read the directory's
	// installation before the open if that key ever matters.
	id, err := bootstrap.InitialNodeID(cfg)
	if err != nil {
		return fmt.Errorf("reading the node's identity: %w", err)
	}
	clock := newSystemClock()
	open := func(ctx context.Context) (kv.KV, error) {
		under := *cfg
		under.Node.ID = id

		store, err := openKV(ctx, &under, clock)
		if err != nil {
			return nil, fmt.Errorf("opening the metadata store: %w", err)
		}

		return store, nil
	}

	store, err := initialise(cmd.Context(), cmd.OutOrStdout(), cfg, clock, open, file, env, false)
	if store != nil {
		defer func() { err = errors.Join(err, store.Close()) }()
	}
	// decision: a store whose first key has one of v1's prefixes is refused
	// as v1's over Badger only, as the node refuses it. This format's records
	// with the format record lost, and any store over another backend, keep
	// ErrForeignStore's own wording: neither is v1's to clear. Only init maps
	// it: a start's check refuses a v1 store before it could initialise one.
	if b := cfg.Metadata.Backend; errors.Is(err, metadata.ErrV1Store) && (b == "" || b == "badger") {
		return refuseV1Found(cfg.Metadata.Badger.Path, "a metadata store")
	}
	return err
}
