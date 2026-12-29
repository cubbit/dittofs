package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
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

// missingKeyFile returns the path of k's local key file when no file is
// there, "" when one is or k is no local key.
func missingKeyFile(k bootstrap.WrappingKey) string {
	if k.Kind != keyprovider.KindLocal {
		return ""
	}

	if _, err := os.Lstat(k.Local.File); !errors.Is(err, fs.ErrNotExist) {
		return ""
	}

	return k.Local.File
}

// openRoleKey opens role's wrapping key; a refusal names the role.
func openRoleKey(
	ctx context.Context,
	role string,
	k bootstrap.WrappingKey,
) (keyprovider.KeyProvider, error) {
	key, err := keyprovider.NewProvider(ctx, k.Provider())
	if err != nil {
		return nil, fmt.Errorf("opening the %s key: %w", role, err)
	}

	return key, nil
}

// createKeyFile creates role's key file at path and prints where it is and
// that losing it loses what lost names. It reports whether it created the
// file, even with an error: one already there is left as it is, unannounced.
//
// decision: a file linked in place is announced even when a later step
// fails, but a run stopped between the link and this notice leaves a file no
// later run announces: the rerun finds a file it cannot tell from one the
// operator placed, and announces neither. Overturned if init records which
// key file it created, so a rerun can name it.
func createKeyFile(out io.Writer, role, path, passphrase, lost string) (bool, error) {
	created, err := keyprovider.CreateKeyFile(path, passphrase)
	if created {
		_, perr := fmt.Fprintf(out, "created the %s key file %s\n"+
			"Copy it off this host now and keep its passphrase: "+
			"losing either loses %s, and nothing recovers it.\n", role, path, lost)
		err = errors.Join(err, perr)
	}

	return created, err
}

// initialise checks the wrapping keys cfg names and opens those that exist,
// then the metadata store's KV through open, and runs the initialisation step
// over them and the journal directories cfg names, printing a generated
// password and each created key file to out. With freshOnly it refuses a
// store that already holds an installation instead of finishing it. It
// returns the KV open returned, even with an error, for the caller to close.
func initialise(
	ctx context.Context,
	out io.Writer,
	cfg *bootstrap.Bootstrap,
	clock systemClock,
	open func(context.Context) (kv.KV, error),
	file, env string,
	freshOnly bool,
) (store kv.KV, err error) {
	// The keys are checked before the metadata store opens, so a key refused
	// here leaves no store directory behind and is reported ahead of any store
	// or journal error: an existing key is opened now, and a key file still to
	// create needs its directory and the passphrase. A directory that cannot
	// be written is only found when the file is created, the store open.
	if err := cfg.ValidateKeys(true); err != nil {
		return nil, err
	}

	var key keyprovider.KeyProvider
	defer func() {
		if key != nil {
			err = errors.Join(err, key.Close())
		}
	}()

	passphrase := os.Getenv("DITTOFS_ENCRYPTION_PASSPHRASE")

	for _, k := range []bootstrap.WrappingKey{cfg.Keys.Storage, cfg.Keys.Protocol} {
		path := missingKeyFile(k)
		if path == "" {
			continue
		}

		if _, err := os.Stat(filepath.Dir(path)); err != nil {
			return nil, fmt.Errorf("the key file %s does not exist: %w", path, err)
		}

		if passphrase == "" {
			return nil, fmt.Errorf(
				"the key file %s does not exist: %w", path, keyprovider.ErrPassphraseMissing,
			)
		}
	}

	if missingKeyFile(cfg.Keys.Storage) == "" {
		if key, err = openRoleKey(ctx, "storage", cfg.Keys.Storage); err != nil {
			return nil, err
		}
	}

	// The initialisation seals nothing under the protocol key, so it is only
	// proved to open.
	if missingKeyFile(cfg.Keys.Protocol) == "" {
		protocol, err := openRoleKey(ctx, "protocol", cfg.Keys.Protocol)
		if err != nil {
			return nil, err
		}

		if err := protocol.Close(); err != nil {
			return nil, fmt.Errorf("closing the protocol key: %w", err)
		}
	}

	if store, err = open(ctx); err != nil {
		return store, err
	}

	var created []string

	storageKey := func(ctx context.Context, fresh bool) (keyprovider.KeyProvider, error) {
		if fresh {
			for _, k := range []struct {
				role, lost string
				key        bootstrap.WrappingKey
			}{
				{"storage", "the data", cfg.Keys.Storage},
				{"protocol", "every secret sealed under it", cfg.Keys.Protocol},
			} {
				path := missingKeyFile(k.key)
				if path == "" {
					continue
				}

				made, err := createKeyFile(out, k.role, path, passphrase, k.lost)
				if made {
					created = append(created, path)
				}

				if err != nil {
					return nil, err
				}
			}
		}

		if key == nil {
			k, err := openRoleKey(ctx, "storage", cfg.Keys.Storage)
			if err != nil {
				return nil, err
			}

			key = k
		}

		// decision: over a store another run already initialised, a missing
		// protocol key file is refused, never created: secrets may already be
		// sealed under the lost one, and a new key would hide the loss until
		// one of them is read.
		if path := missingKeyFile(cfg.Keys.Protocol); path != "" {
			return nil, fmt.Errorf("the metadata store is already initialised and "+
				"the protocol key file %s is missing: put the file back, or, if it "+
				"never existed, create one as the configuration guide says, "+
				"and run dfs init again: %w", path, fs.ErrNotExist)
		}

		// Two paths can reach one file, which only shows once it exists.
		if err := cfg.ValidateKeys(false); err != nil {
			return nil, err
		}

		return key, nil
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
	// decision: a key file this run created is left in place, never removed:
	// another init on this host may have found it and initialised the store
	// under it, and removing a key the store uses loses the data. The
	// operator, who knows which runs there were, removes it.
	if len(created) > 0 && errors.Is(err, install.ErrConcurrentInit) {
		return store, fmt.Errorf("%w: unless the run that initialised the store "+
			"used the key files this run created (%s), "+
			"remove those files and every copy of them, "+
			"put that run's key files in their place, and run dfs init again",
			err, strings.Join(created, ", "))
	}

	return store, err
}
