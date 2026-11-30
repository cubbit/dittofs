package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cubbit/dittofs/internal/install"
	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// adminPasswordFlags returns the values of the administrator's password
// flags. A flag given an empty value, as "$UNSET" expands to, names no
// reference; it is refused rather than read as no flag, which would generate
// a password.
func adminPasswordFlags(cmd *cobra.Command) (file, env string, err error) {
	for _, flag := range []string{"admin-password-file", "admin-password-env"} {
		if v, _ := cmd.Flags().GetString(flag); cmd.Flags().Changed(flag) && v == "" {
			return "", "", fmt.Errorf("%w: --%s is empty", install.ErrPassword, flag)
		}
	}

	file, _ = cmd.Flags().GetString("admin-password-file")
	env, _ = cmd.Flags().GetString("admin-password-env")

	return file, env, nil
}

// hostEnvWithout is the process's environment without the variable env, when
// set: the variable --admin-password-env names holds the password, not a
// setting, so the bootstrap's scan of DITTOFS_ names must not see it.
func hostEnvWithout(env string) []string {
	hostEnv := os.Environ()
	if env != "" {
		hostEnv = slices.DeleteFunc(
			hostEnv,
			func(kv string) bool { return strings.HasPrefix(kv, env+"=") },
		)
	}

	return hostEnv
}

// initialise opens the storage role's key, then the metadata store's KV
// through open, and runs the initialisation step over them and the journal
// directories cfg names, printing a generated password and a created key
// file to out. With freshOnly it refuses a store that already holds an
// installation instead of finishing it. It returns the KV open returned,
// even with an error, for the caller to close.
func initialise(
	ctx context.Context,
	out io.Writer,
	cfg *bootstrap.Bootstrap,
	clock systemClock,
	open func(context.Context) (kv.KV, error),
	file, env string,
	freshOnly bool,
) (store kv.KV, err error) {
	if cfg.Keys.Storage.Kind == "" {
		return nil, errors.New("keys.storage is not set: " +
			"the administrator's password and the signing key are sealed under it")
	}
	// The storage key is checked before the metadata store opens, so a
	// refused key leaves no store directory behind and is reported ahead of
	// any store or journal error: an existing key is opened now, and a key
	// file still to create needs the passphrase.
	var key keyprovider.KeyProvider
	defer func() {
		if key != nil {
			err = errors.Join(err, key.Close())
		}
	}()

	keyFile, passphrase := "", os.Getenv("DITTOFS_ENCRYPTION_PASSPHRASE")
	if cfg.Keys.Storage.Kind == keyprovider.KindLocal {
		keyFile = cfg.Keys.Storage.Local.File
	}

	if _, serr := os.Lstat(keyFile); keyFile == "" || !errors.Is(serr, fs.ErrNotExist) {
		k, err := keyprovider.NewProvider(ctx, cfg.Keys.Storage.Provider())
		if err != nil {
			return nil, fmt.Errorf("opening the storage key: %w", err)
		}

		key = k
	} else if passphrase == "" {
		return nil, fmt.Errorf(
			"creating the key file %s: %w", keyFile, keyprovider.ErrPassphraseMissing,
		)
	}

	if store, err = open(ctx); err != nil {
		return store, err
	}

	created := false
	storageKey := func(ctx context.Context, fresh bool) (keyprovider.KeyProvider, error) {
		if key != nil {
			return key, nil
		}

		if fresh {
			var err error

			created, err = keyprovider.CreateKeyFile(keyFile, passphrase)
			// decision: a file linked in place is announced even when a
			// later step fails, but a run stopped between the link and this
			// notice leaves a file no later run announces: the rerun finds
			// a file it cannot tell from one the operator placed, and
			// announces neither. Overturned if init records which key file
			// it created, so a rerun can name it.
			if created {
				_, perr := fmt.Fprintf(out, "created the storage key file %s\n"+
					"Copy it off this host now and keep its passphrase: "+
					"losing either loses the data, and nothing recovers it.\n", keyFile)
				err = errors.Join(err, perr)
			}

			if err != nil {
				return nil, err
			}
		}

		k, err := keyprovider.NewProvider(ctx, cfg.Keys.Storage.Provider())
		if err != nil {
			return nil, fmt.Errorf("opening the storage key: %w", err)
		}

		key = k

		return k, nil
	}
	err = install.Run(ctx, install.Deps{
		Bootstrap:    cfg,
		KV:           store,
		StorageKey:   storageKey,
		FreshOnly:    freshOnly,
		Clock:        clock,
		PasswordFile: file,
		PasswordEnv:  env,
		Out:          out,
		Logger:       slog.Default(),
	})
	// decision: the key file this run created is left in place, never
	// removed: another init on this host may have found it and initialised
	// the store under it, and removing a key the store uses loses the data.
	// The operator, who knows which runs there were, removes it.
	if created && errors.Is(err, install.ErrConcurrentInit) {
		return store, fmt.Errorf("%w: unless the run that initialised the store "+
			"used the key file %s this run created, "+
			"remove that file and every copy of it, "+
			"put that run's key file in its place, and run dfs init again",
			err, keyFile)
	}

	return store, err
}
