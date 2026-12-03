package commands

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kvstore"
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

When keys.storage.local.file names a file that does not exist and the
metadata store is not yet initialised, init creates it, a master key
wrapped under DITTOFS_ENCRYPTION_PASSPHRASE, and prints once where it is:
copy it off the host, since losing it or the passphrase loses the data. An
existing file is used, never overwritten. With the passphrase unset, init
refuses.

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
	// decision: dfs init needs node.id in the bootstrap, though RFC 13 §2.2
	// has the initialisation generate the identity: it opens the store under
	// it before it adopts or makes one, which takes the installation read
	// from that store. Overturned once the identity is chosen before the open.
	if cfg.Node.ID == [16]byte{} {
		return errors.New("node.id is not set")
	}
	clock := newSystemClock()
	open := func(ctx context.Context) (kv.KV, error) {
		store, err := openKV(ctx, cfg, clock)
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
	if b := cfg.Metadata.Backend; errors.Is(err, kvstore.ErrV1Store) && (b == "" || b == "badger") {
		return refuseV1Found(cfg.Metadata.Badger.Path, "a metadata store")
	}
	return err
}
