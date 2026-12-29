// Package install is what dfs runs over the host's own store, outside the
// API: the initialisation step, dfs init's logic, which creates an
// installation's metadata store, initialises each journal directory, writes
// the node's identity beside each, records the journals, and commits the
// bootstrap administrator with the signing key; and the break-glass reset,
// dfs reset-admin's, which resets an administrator's password.
package install

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/node/api/auth"
	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/secrets"
)

// AdminName is the bootstrap administrator's account name.
const AdminName = "admin"

// generatedLen is how many random bytes a generated first password holds.
const generatedLen = 24

// maxPasswordFile is the most bytes a first-password file may hold, its
// trailing newline counted.
const maxPasswordFile = 4 << 10

var (
	// ErrInstalled refuses a run over an installation already finished.
	ErrInstalled = errors.New("install: the installation is already initialised; to recover the administrator's password, run dfs reset-admin")
	// ErrForeignJournal refuses a journal directory of another installation.
	ErrForeignJournal = errors.New("install: journal directory belongs to another installation")
	// ErrPassword refuses a first-password reference that gives no password,
	// or a file longer than one may be.
	ErrPassword = errors.New("install: the administrator's password reference gives no password")
	// ErrConcurrentInit refuses a run whose store another run initialised
	// after this one's StorageKey call, which may have created key files:
	// they may not be the installation's.
	ErrConcurrentInit = errors.New("install: another run initialised the metadata store first; the keys this run opened may not be its keys")
	// ErrNotEmpty refuses a FreshOnly run over a store that already holds an
	// installation, finished or not.
	ErrNotEmpty = errors.New("install: the metadata store already holds an installation; a start never finishes one")
)

// Deps is what one run of the initialisation step reads and writes.
type Deps struct {
	// Bootstrap names the journal directories, at least one, and, when set,
	// the node's identity.
	Bootstrap *bootstrap.Bootstrap
	// KV is the metadata store's KV; the caller opens and closes it.
	KV kv.KV
	// StorageKey opens the storage role's wrapping key, which seals the
	// administrator's password hash and the signing key. Run calls it once,
	// after the password is read and the store's state is known, before the
	// run writes anything: fresh is true when the store is not yet initialised
	// and no journal directory holds a journal, the one state in which dfs
	// init may create the key files: its callback then creates the protocol
	// key's too. Run never closes what it returns.
	StorageKey func(ctx context.Context, fresh bool) (keyprovider.KeyProvider, error)
	// FreshOnly makes Run install over an empty store only: a store that
	// already holds an installation, even one an interrupted run left, is
	// refused with ErrNotEmpty and nothing is written, where without it Run
	// finishes that installation. dfs start sets it, since it decided on a
	// check made earlier, and a store that gained an installation since is
	// not its to finish.
	FreshOnly bool
	// Clock is the clock each journal is opened with.
	Clock journal.Clock
	// Journal are further options each journal is opened and initialised
	// with, after the clock; a test's mount probe.
	Journal []journal.Option
	// PasswordFile and PasswordEnv name where the administrator's first
	// password is read from, at most one of them; with neither, one is
	// generated and printed to Out.
	PasswordFile, PasswordEnv string
	// Out is where a generated password is printed, once, and nothing else;
	// it may be nil only when a reference gives the password.
	Out io.Writer
	// Logger records each step; nil logs nothing. It never sees a password.
	Logger *slog.Logger

	after hook
}

// hook runs once each write has committed, naming it; a test's hook, nil in
// production. An error it returns stops the run with that error.
type hook func(write string) error

// done runs h, if it is set, after write committed.
func (h hook) done(write string) error {
	if h == nil {
		return nil
	}
	return h(write)
}

// Run runs the initialisation step: the store's Init, with a minted
// installation ID or, unless FreshOnly refuses it, the one a store already
// holds; then for each journal
// directory its Init, the node's identity beside it and RecordJournal; then
// one Write holding the administrator, its password and the signing key. Run
// again after an interruption it skips each step already done, and refuses a
// finished installation, changing nothing. A generated password is printed
// to Out only once the last Write has committed.
//
// decision: two concurrent runs over one store are kept apart by the store's
// exclusive open, Badger's directory lock, which lets only one process hold
// the KV; within the process, Init and the last Write each refuse a second
// commit. Overturned by a shared backend such as FoundationDB, where two
// hosts' runs can interleave their journal steps over one store.
func Run(ctx context.Context, d Deps) error {
	if err := d.check(); err != nil {
		return err
	}
	log := d.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	// The password is read first, so a reference that gives none refuses
	// before anything is written.
	password, generated, err := firstPassword(d.PasswordFile, d.PasswordEnv)
	if err != nil {
		return err
	}
	defer clear(password)
	if generated && d.Out == nil {
		return errors.New("install: Deps.Out is nil, and a generated password must be printed")
	}
	opts := append([]journal.Option{journal.WithClock(d.Clock)}, d.Journal...)

	st, inst, key, err := initStore(ctx, d, opts, log)
	if err != nil {
		return err
	}
	node, err := initJournals(ctx, d, opts, st, inst, log)
	if err != nil {
		return err
	}
	if err := commitAdmin(ctx, key, st, inst, password, generated); err != nil {
		return err
	}
	log.Info("install: administrator and signing key written", "account", AdminName, "node", uuid.UUID(node))
	if err := d.done("admin"); err != nil {
		return err
	}
	if !generated {
		return nil
	}
	// decision: the password is printed after the Write that stores its hash
	// commits, so a print that fails, or a crash before it, leaves a finished
	// installation whose administrator nobody can sign in as; dfs reset-admin
	// is the way back. Printing first would show a password that a failed
	// commit never stored. Overturned if the step can hand the password over
	// inside the commit, which no output stream allows.
	if err := printPassword(d.Out, AdminName, password); err != nil {
		return fmt.Errorf("install: the installation is initialised but the generated password could not be printed; reset it with dfs reset-admin: %w", err)
	}
	return nil
}

// check refuses Deps that miss what every run needs, before any write.
func (d Deps) check() error {
	switch {
	case d.Bootstrap == nil:
		return errors.New("install: Deps.Bootstrap is nil")
	case len(d.Bootstrap.Journals) == 0:
		// A run with no journal would finish an installation with no journal
		// and no node identity, which no rerun could complete.
		return errors.New("install: the bootstrap names no journal directory")
	case d.KV == nil:
		return errors.New("install: Deps.KV is nil")
	case d.StorageKey == nil:
		return errors.New("install: Deps.StorageKey is nil")
	case d.Clock == nil:
		return errors.New("install: Deps.Clock is nil")
	}
	return nil
}

func (d Deps) done(write string) error { return d.after.done(write) }

// initStore opens the store, first initialising it with a minted
// installation ID when it holds none, and returns it with the installation's
// ID and the storage key, refusing a finished installation, and any
// installation at all under FreshOnly. A store that
// holds none is initialised only once every journal directory is found to
// hold no journal: any journal there belongs to another installation. The
// storage key is opened before the store is written, and never over a store
// refused.
func initStore(ctx context.Context, d Deps, opts []journal.Option, log *slog.Logger) (*metadata.Store, [16]byte, keyprovider.KeyProvider, error) {
	var key keyprovider.KeyProvider
	st, err := metadata.Open(ctx, d.KV)
	if err == nil && d.FreshOnly {
		// The only commit point of a fresh run is metadata.Init below, which
		// refuses a second commit: a store found open here was initialised
		// by someone else after the caller's check.
		return nil, [16]byte{}, nil, ErrNotEmpty
	}
	if errors.Is(err, metadata.ErrNotInitialised) {
		for _, j := range d.Bootstrap.Journals {
			_, other, found, err := classify(ctx, j.Path, opts)
			if err != nil {
				return nil, [16]byte{}, nil, err
			}
			if found {
				return nil, [16]byte{}, nil, fmt.Errorf("%w: %s holds installation %s", ErrForeignJournal, j.Path, uuid.UUID(other))
			}
		}
		if key, err = d.StorageKey(ctx, true); err != nil {
			return nil, [16]byte{}, nil, err
		}
		inst := uuid.New()
		active := map[entity.Format]uint32{entity.FormatJournal: uint32(journal.FormatVersion)}
		switch err := metadata.Init(ctx, d.KV, inst, metadata.InitialActive(active)); {
		case err == nil:
			log.Info("install: metadata store initialised", "installation", inst)
			if err := d.done("store"); err != nil {
				return nil, [16]byte{}, nil, err
			}
		case errors.Is(err, metadata.ErrInitialised):
			// Another run committed first, under a key this run cannot tell
			// apart from its own: a key file created for this run would
			// otherwise seal the administrator in an installation whose
			// other host holds a different key. A rerun finds the store
			// initialised and opens the existing key.
			return nil, [16]byte{}, nil, ErrConcurrentInit
		default:
			return nil, [16]byte{}, nil, fmt.Errorf("install: initialise the metadata store: %w", err)
		}
		st, err = metadata.Open(ctx, d.KV)
	}
	if err != nil {
		return nil, [16]byte{}, nil, fmt.Errorf("install: open the metadata store: %w", err)
	}
	in, err := st.Installation(ctx)
	if err != nil {
		return nil, [16]byte{}, nil, fmt.Errorf("install: read the installation: %w", err)
	}
	// decision: an installation is finished when its signing key is set,
	// which the last Write commits with the administrator. Reading it as
	// "an account named admin exists" would let a rerun mint a second admin
	// after an operator renamed the first, or a first one after it was
	// deleted.
	if in.SigningKey != (entity.SecretRef{}) {
		return nil, [16]byte{}, nil, ErrInstalled
	}
	if key == nil {
		if key, err = d.StorageKey(ctx, false); err != nil {
			return nil, [16]byte{}, nil, err
		}
	}
	log.Info("install: metadata store open", "installation", uuid.UUID(in.ID))
	return st, in.ID, key, nil
}

// initJournals initialises each journal directory not yet initialised,
// writes the node's identity beside it and records it, one directory after
// another, and returns the node's identity. A directory holding this
// installation's journal is not initialised again; one of another
// installation is refused by name, and nothing is taken from it.
func initJournals(ctx context.Context, d Deps, opts []journal.Option, st *metadata.Store, inst [16]byte, log *slog.Logger) (entity.NodeID, error) {
	in, err := st.Installation(ctx)
	if err != nil {
		return entity.NodeID{}, fmt.Errorf("install: read the installation: %w", err)
	}
	version := in.Active[entity.FormatJournal]
	if version == 0 {
		version = entity.FormatJournal.FirstVersion()
	}
	if version > uint32(journal.FormatVersion) {
		return entity.NodeID{}, fmt.Errorf("install: the installation's active journal format version %d is above this binary's %d: %w",
			version, journal.FormatVersion, journal.ErrUnknownFormat)
	}
	opts = append(opts[:len(opts):len(opts)], journal.WithFormatVersion(uint16(version)))
	var node entity.NodeID
	for _, j := range d.Bootstrap.Journals {
		dir := j.Path
		jid, err := initJournal(ctx, d, opts, dir, inst, log)
		if err != nil {
			return entity.NodeID{}, err
		}
		// InitNodeID adopts the copy an earlier directory got, and refuses
		// copies that differ, so every directory names one node.
		if node, err = bootstrap.InitNodeID(ctx, d.Bootstrap, inst, dir); err != nil {
			return entity.NodeID{}, fmt.Errorf("install: the node's identity in %s: %w", dir, err)
		}
		if err := d.done("node-id " + dir); err != nil {
			return entity.NodeID{}, err
		}
		// ponytail: records with RecordJournal, which moves no shard: every
		// shard names the zero journal while engine.Deps.JournalPerDevice is
		// off. Call RecordJournalMovingShards once the offload flag can turn
		// it on, or a device re-initialised under placed shards leaves them
		// naming its old journal.
		if err := st.RecordJournal(ctx, [16]byte(jid), node, entity.JournalDir(dir)); err != nil {
			return entity.NodeID{}, fmt.Errorf("install: record the journal in %s: %w", dir, err)
		}
		log.Info("install: journal recorded", "dir", dir, "node", uuid.UUID(node))
		if err := d.done("record " + dir); err != nil {
			return entity.NodeID{}, err
		}
	}
	return node, nil
}

// initJournal returns the identity of dir's journal, initialising it when
// dir holds none, and refuses one of another installation than inst.
func initJournal(ctx context.Context, d Deps, opts []journal.Option, dir string, inst [16]byte, log *slog.Logger) (journal.JournalID, error) {
	jid, other, found, err := classify(ctx, dir, opts)
	switch {
	case err != nil:
		return journal.JournalID{}, err
	case found && [16]byte(other) != inst:
		return journal.JournalID{}, fmt.Errorf("%w: %s holds installation %s", ErrForeignJournal, dir, uuid.UUID(other))
	case found:
		log.Info("install: journal already initialised", "dir", dir)
		return jid, nil
	}
	jid, err = journal.Init(ctx, dir, journal.InstallationID(inst), opts...)
	if err != nil {
		return journal.JournalID{}, fmt.Errorf("install: initialise the journal in %s: %w", dir, err)
	}
	log.Info("install: journal initialised", "dir", dir)
	return jid, d.done("journal " + dir)
}

// classify names the journal in dir, its identity and installation, found
// false when dir holds none. An open with no expected identity never opens:
// it names the journal it finds, or finds none.
func classify(ctx context.Context, dir string, opts []journal.Option) (journal.JournalID, journal.InstallationID, bool, error) {
	j, err := journal.Open(ctx, dir, journal.Version{}, journal.JournalID{}, nil, opts...)
	var idErr *journal.IdentityError
	switch {
	case err == nil:
		// Unreachable with a zero expect; closed so nothing is left open.
		_ = j.Close()
		return journal.JournalID{}, journal.InstallationID{}, false, fmt.Errorf("install: journal directory %s opened with no expected identity", dir)
	case errors.As(err, &idErr):
		return idErr.Found, idErr.Installation, true, nil
	case errors.Is(err, journal.ErrNoJournal):
		return journal.JournalID{}, journal.InstallationID{}, false, nil
	default:
		return journal.JournalID{}, journal.InstallationID{}, false, fmt.Errorf("install: journal directory %s: %w", dir, err)
	}
}

// commitAdmin seals the administrator's password hash and a fresh signing
// key, then commits both with the account in one Write, refused if another
// run finished the installation first.
func commitAdmin(ctx context.Context, storage keyprovider.KeyProvider, st *metadata.Store, inst [16]byte, password []byte, generated bool) error {
	cp := st.ControlPlane()
	p, err := secrets.New(cp, map[secrets.Role]keyprovider.KeyProvider{secrets.Storage: storage})
	if err != nil {
		return err
	}
	s := sealer{p}
	// The account holds no uid, gid, SID or Kerberos name, so NewHashes
	// derives no NT hash whatever NTLM's setting.
	admin := entity.User{
		Principal:  entity.NewUser(),
		Name:       AdminName,
		Role:       entity.RoleAdmin,
		MustChange: generated,
		Password:   entity.SecretRef(uuid.New()),
	}
	h, err := identity.NewHashes(admin, password, identity.NTLMSetting{})
	if err != nil {
		return fmt.Errorf("install: the administrator's password: %w", err)
	}
	pw, err := s.Seal(ctx, entity.SecretPassword, entity.UserSecretOwner(admin.Principal.ID, entity.UserPasswordKey), admin.Password, h.Password)
	if err != nil {
		return fmt.Errorf("install: seal the administrator's password: %w", err)
	}
	keyRef := entity.SecretRef(uuid.New())
	key, err := auth.SealSigningKey(ctx, s, inst, keyRef)
	if err != nil {
		return fmt.Errorf("install: seal the signing key: %w", err)
	}
	err = cp.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		in, err := tx.Installation()
		if err != nil {
			return err
		}
		if in.SigningKey != (entity.SecretRef{}) {
			return ErrInstalled
		}
		if _, err := tx.PutUser(admin, 0, entity.Alloc{}); err != nil {
			return err
		}
		if err := tx.PutSecret(pw, 0); err != nil {
			return err
		}
		if err := tx.PutSecret(key, 0); err != nil {
			return err
		}
		return tx.SetSigningKey(keyRef)
	})
	if err != nil && !errors.Is(err, ErrInstalled) {
		return fmt.Errorf("install: write the administrator: %w", err)
	}
	return err
}

// sealer seals under the storage role, the one the password hash and the
// signing key are sealed under.
//
// ponytail: the role is fixed to storage, as both secrets sealed here are
// storage-role kinds; the reset, which also seals an NT hash, names each
// role at its call instead. A kind-to-role lookup exported by pkg/secrets
// would remove this adapter and the three like it.
type sealer struct{ p *secrets.Provider }

func (s sealer) Seal(ctx context.Context, kind entity.SecretKind, owner entity.SecretOwner, ref entity.SecretRef, value []byte) (entity.Secret, error) {
	return s.p.Seal(ctx, secrets.Storage, kind, owner, ref, value, secrets.Meta{})
}

// firstPassword reads the administrator's first password from the file or
// the environment variable named, at most one of them, or generates one when
// neither is. A file is read whole, one trailing LF or CRLF dropped, and one
// longer than maxPasswordFile bytes refuses, read no further than one byte
// past it. A reference that gives no password, missing or empty, refuses,
// naming it, and never falls back to a generated one.
func firstPassword(file, env string) (password []byte, generated bool, err error) {
	switch {
	case file != "" && env != "":
		return nil, false, fmt.Errorf("%w: both a file and an environment variable are named; name one", ErrPassword)
	case file != "":
		f, err := os.Open(file)
		if err != nil {
			return nil, false, fmt.Errorf("%w: file %s: %w", ErrPassword, file, err)
		}
		defer func() { _ = f.Close() }() // read only, so a close loses nothing
		// One buffer, sized once, holds every byte read, so clearing it on
		// a refusal clears all of them.
		buf := make([]byte, maxPasswordFile+1)
		n, err := io.ReadFull(f, buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			clear(buf)
			return nil, false, fmt.Errorf("%w: file %s: %w", ErrPassword, file, err)
		}
		if n > maxPasswordFile {
			clear(buf)
			return nil, false, fmt.Errorf("%w: file %s is longer than %d bytes", ErrPassword, file, maxPasswordFile)
		}
		b := buf[:n]
		if t, ok := bytes.CutSuffix(b, []byte("\r\n")); ok {
			b = t
		} else {
			b = bytes.TrimSuffix(b, []byte("\n"))
		}
		if len(b) == 0 {
			return nil, false, fmt.Errorf("%w: file %s is empty", ErrPassword, file)
		}
		if !utf8.Valid(b) {
			return nil, false, fmt.Errorf("%w: file %s is not UTF-8 text", ErrPassword, file)
		}
		return b, false, nil
	case env != "":
		v := os.Getenv(env)
		if v == "" {
			return nil, false, fmt.Errorf("%w: environment variable %s is unset or empty", ErrPassword, env)
		}
		if !utf8.Valid([]byte(v)) {
			return nil, false, fmt.Errorf("%w: environment variable %s is not UTF-8 text", ErrPassword, env)
		}
		return []byte(v), false, nil
	}
	return generatePassword(), true, nil
}

// generatePassword is generatedLen random bytes, base64url-encoded.
func generatePassword() []byte {
	raw := make([]byte, generatedLen)
	_, _ = rand.Read(raw) // crypto/rand.Read never fails
	defer clear(raw)
	return []byte(base64.RawURLEncoding.EncodeToString(raw))
}

// printPassword prints the generated password of the account name to w, the
// one thing a run prints.
func printPassword(w io.Writer, name string, password []byte) error {
	_, err := fmt.Fprintf(w, "The administrator %q's generated password, shown once; it must be changed at the first sign-in:\n%s\n", name, password)
	return err
}
