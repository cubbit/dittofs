package fixture

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
	"github.com/cubbit/dittofs/test/harness/needs"
	"github.com/cubbit/dittofs/test/harness/registry"
)

// apiListening matches the record dfs start logs naming the API's and the
// metrics listener's bound addresses. The metrics address is absent from a
// stand-in for dfs that logs only the API's, and the wait it serves is then
// skipped.
var apiListening = regexp.MustCompile(`node: listening api=(\S+)(?: metrics=(\S+))?`)

// journalSpareTarget is the content spares the fixture's journal pool keeps:
// the journal's default, one spare per append stream. The fixture's config
// sets no journal settings, so its journal opens at the default 16 streams.
//
// ponytail: the target is the journal's default rather than a setting the
// fixture reads, since its config cannot name one and the spares series
// carries no target. A raised default only lets the wait return early; a
// lowered one stops it returning, which every fixture start then reports.
// Upgrade when the fixture can set journal settings or the series names its
// target.
const journalSpareTarget = 16

// passwordEnv is the variable dfs init reads the administrator's first
// password from.
const passwordEnv = "DT_ADMIN_PASSWORD"

// installedText is what dfs init answers over a finished installation.
const installedText = "the installation is already initialised"

// Start initialises an installation under out/dfs with dfs init from bin,
// starts it there with dfs start, its output in out/dfs.log, and configures
// it through the API as f asks: the users User and User2 and the fixture's
// users, the share Share with the grants RFC 29 gives on it, applied on the
// node, and, for a fixture serving NFS, the NFS adapter; then it brings up
// the fixture's namespaced clients, which reach {server} through their
// bridge, and mounts the share, for a fixture that mounts it over NFS, from
// the first client when it has them. A fixture with Kerberos gets its
// KDC, the server its keytab, and {user} a ticket. It refuses a
// fixture Unsupported names, before anything starts. It makes one attempt:
// when a step fails, or ctx ends first, it stops what it started and returns
// why. w gets dt's lines on the setup, and never a credential.
func Start(ctx context.Context, f registry.Fixture, bin, out string, w io.Writer) (*Server, error) {
	if why := Unsupported(&f, runtime.GOOS); why != "" {
		return nil, errors.New(why)
	}
	// A server only the API reaches listens on loopback, so a host with no
	// other address runs it too.
	//
	// decision: a server that serves binds its adapters to the routable
	// {server}, as knfsd does, but its share's empty client rules admit every
	// client, where knfsd exports to {server} alone. So while a cell runs,
	// any host that reaches the machine can mount the share, and on a share
	// that squashes nobody write to it as root. That is a cell's own runner
	// today; narrow the share's client rules to {server} before a fixture
	// runs on a machine others reach.
	server := "127.0.0.1"
	if f.NFS.Serves() || f.SMB.Enabled {
		var err error
		if server, err = address(); err != nil {
			return nil, err
		}
	}
	s := &Server{f: f, data: filepath.Join(out, "dfs"), server: server, shares: []string{strings.TrimPrefix(Share, "/")},
		out: w, bin: bin, password: secret(), userPassword: secret(), users: map[string]string{}, shareIDs: map[string]string{}}
	var err error
	if s.log, err = os.Create(filepath.Join(out, "dfs.log")); err != nil {
		return nil, err
	}
	if err = s.install(ctx); err == nil {
		err = s.run(ctx)
	}
	if err == nil {
		err = s.configure(ctx)
	}
	if err == nil && f.Kerberos {
		err = s.kerberos(ctx, out)
	}
	if err == nil && f.Client != "" {
		n := max(1, f.Clients)
		// On an error upClients returns what it set up, for Stop to remove.
		s.clients, err = upClients(ctx, n, s.server, s.nfsPort, out, w)
		if err == nil {
			_, _ = fmt.Fprintf(w, "[dt] fixture: %d namespaced clients at %s, the server at %s\n", n, s.clients.addr(1), s.server)
		}
	}
	if err == nil && needsWritableRoot(f) {
		err = s.writableRoot(ctx)
	}
	if err == nil && f.NFS.Mounts() {
		err = s.mountShare(ctx, s.server, f.NFS)
	}
	if err != nil {
		_ = s.Stop()
		return nil, err
	}
	return s, nil
}

// store is the metadata store's directory, under the home and not beside the
// journal under s.data.
//
// decision: the store is kept off the journal's directory tree, so a host can
// give the journal a device of its own. With no journal maximum set, the
// journal's pool makes spare segments until its device is full, and a store
// on that device then has no room for its own files: its write of a
// memory-mapped log faults and dfs dies mid-test. The home follows TMPDIR, so
// the two are on separate devices only while TMPDIR is off the journal's
// device; where both are one device nothing changes, except that a tmpfs
// TMPDIR holds the store in memory. Withdraw it once the bootstrap takes a
// journal maximum and the fixture sets one below its device's size.
func (s *Server) store() string { return filepath.Join(s.home, "store") }

// install writes the installation's bootstrap, its storage key and its
// protocol key, which seals a user's NT hash when a password is set, under
// s.data, runs dfs init over them, and seeds the namespace the share is in.
func (s *Server) install(ctx context.Context) error {
	// The home is a short directory of its own, not under s.data: dfs binds
	// a unix socket beneath it, and a socket's path is at most 107 bytes,
	// which a results directory inside a checkout passes.
	var err error
	if s.home, err = os.MkdirTemp("", "dt-home-"); err != nil {
		return err
	}
	journal := filepath.Join(s.data, "journal")
	if err := os.MkdirAll(journal, 0o700); err != nil {
		return err
	}
	if sameDevice(s.home, journal) {
		_, _ = fmt.Fprintf(s.out, "[dt] fixture: the metadata store and the journal share a device, so a journal that fills it leaves the store no room\n")
	}
	s.passphrase = secret()
	for _, name := range []string{"storage.key", "protocol.key"} {
		key, err := keyprovider.GenerateKeyFile(s.passphrase)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(s.data, name), key, 0o600); err != nil {
			return err
		}
	}
	s.node = uuid.New()
	s.config = filepath.Join(s.data, "config.yaml")
	// decision: only a fixture with rpcbind: host has the node register with
	// the host's rpcbind, which the registry keeps to one cell at a time.
	// Every other names a socket no process binds, a host with no rpcbind to
	// the node, since the bootstrap refuses an empty path.
	rpcbind := filepath.Join(s.home, "no-rpcbind.sock")
	if s.f.RPCBind == "host" {
		rpcbind = "/run/rpcbind.sock"
	}
	// decision: dfs logs to standard error, which dfs.log keeps, since the
	// API's bound address is read from that output.
	config := fmt.Sprintf(`logging: { output: stderr }
node: { id: %s }
metadata: { badger: { path: %q } }
journals: [ { path: %q } ]
keys: { storage: { kind: local, local: { file: %q } }, protocol: { kind: local, local: { file: %q } } }
api: { listen: ['127.0.0.1:0'] }
metrics: { listen: '127.0.0.1:0' }
adapters: { listen: [%q] }
sidecars: { rpcbind: { socket: %q } }
`, uuid.UUID(s.node), s.store(), journal, filepath.Join(s.data, "storage.key"), filepath.Join(s.data, "protocol.key"), s.server, rpcbind)
	if err := os.WriteFile(s.config, []byte(config), 0o600); err != nil {
		return err
	}
	if err := s.initialise(ctx); err != nil {
		return err
	}
	return s.seed(ctx)
}

// initialise runs dfs init over the installation, with the administrator's
// password in passwordEnv, its output in dfs.log.
func (s *Server) initialise(ctx context.Context) error {
	argv := []string{filepath.Join(s.bin, "dfs"), "init", "--config", s.config, "--admin-password-env", passwordEnv}
	_, _ = fmt.Fprintf(s.out, "[dt] fixture: $ %s\n", strings.Join(argv, " "))
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(s.env(), passwordEnv+"="+s.password)
	cmd.Stdout, cmd.Stderr = s.log, s.log
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("dfs init: %w; its output is %s", err, s.log.Name())
	}
	return nil
}

// seed writes the namespace the share is in through the metadata store,
// before the node opens it, with one setting at its remote store's scope.
//
// decision: the namespace is written through the store, not the API, which
// refuses a namespace's create and a remote store's while the node's settings
// table declares neither the namespace's section nor the remote store's;
// each is declared by the component that reads it. A namespace
// must name a remote store, and the node's reconcile refuses a share whose
// namespace's store holds no setting at its scope, so the store gets an
// endpoint that nothing dials, as a memory profile reads no block from it.
// Move both onto the API, with a real store for an S3 profile, once those
// writes are accepted.
func (s *Server) seed(ctx context.Context) (err error) {
	db, err := badgerkv.Open(badgerkv.Options{Dir: s.store(), NodeID: entity.NodeID(s.node)})
	if err != nil {
		return fmt.Errorf("opening the metadata store to seed it: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	st, err := metadata.Open(ctx, db)
	if err != nil {
		return fmt.Errorf("opening the metadata store to seed it: %w", err)
	}
	cp := st.ControlPlane()
	store := uuid.New()
	endpoint := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: store}, Key: "endpoint", Value: []byte("https://store.invalid")}
	if _, err := cp.PutSetting(ctx, endpoint, 0); err != nil {
		return fmt.Errorf("seeding the remote store: %w", err)
	}
	id := entity.NewNamespaceID()
	if _, err := cp.PutNamespace(ctx, entity.Namespace{ID: id, Store: store}, 0); err != nil {
		return fmt.Errorf("seeding the namespace: %w", err)
	}
	s.namespace = uuid.UUID(id).String()
	return nil
}

// env is a child's environment: a cell's, without the server's own variables,
// with its home, XDG and Windows profile directories under s.home, and the
// storage key's passphrase.
func (s *Server) env() []string {
	// decision: the fixture's server is configured by dt's file alone, so a
	// DITTOFS_ variable set for a developer's own server can't move its
	// ports or its stores, and no child reads or writes the user's own
	// configuration.
	env := slices.DeleteFunc(needs.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "DITTOFS_") || strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "XDG_") ||
			strings.HasPrefix(kv, "LOCALAPPDATA=") || strings.HasPrefix(kv, "APPDATA=") || strings.HasPrefix(kv, "USERPROFILE=")
	})
	return append(env, "HOME="+s.home, "USERPROFILE="+s.home, "LOCALAPPDATA="+filepath.Join(s.home, "local"),
		"APPDATA="+filepath.Join(s.home, "roaming"), "XDG_CONFIG_HOME="+filepath.Join(s.home, "config"),
		"XDG_STATE_HOME="+filepath.Join(s.home, "state"), "XDG_DATA_HOME="+filepath.Join(s.home, "data"),
		"XDG_CACHE_HOME="+filepath.Join(s.home, "cache"), "DITTOFS_ENCRYPTION_PASSPHRASE="+s.passphrase)
}

// run starts dfs start in a process group of its own, reads the API's
// address from its log, waits until the API answers ready, signs in as the
// administrator, and reads what this start decided.
func (s *Server) run(ctx context.Context) error {
	argv := []string{filepath.Join(s.bin, "dfs"), "start", "--config", s.config}
	_, _ = fmt.Fprintf(s.out, "[dt] fixture: $ %s\n", strings.Join(argv, " "))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = s.env()
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	ownGroup(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	s.cmd, s.exited, s.killed, s.api = cmd, make(chan struct{}), false, ""
	addr := make(chan string, 1)
	go func() {
		s.err = s.copyLog(pipe, addr)
		close(s.exited)
	}()
	select {
	case a := <-addr:
		s.api = "http://" + a
	case <-s.exited:
		return fmt.Errorf("dfs exited before it logged its API's address (%v); its output is %s", s.err, s.log.Name())
	case <-ctx.Done():
		return ctx.Err()
	}
	_, _ = fmt.Fprintf(s.out, "[dt] fixture: dfs started, pid %d, API at %s, output in %s\n", cmd.Process.Pid, s.api, s.log.Name())
	if err := s.waitReady(ctx); err != nil {
		return err
	}
	if s.metrics != "" {
		if err := s.waitSpares(ctx); err != nil {
			return err
		}
	}
	if err := s.signIn(ctx); err != nil {
		return err
	}
	return s.discover(ctx)
}

// copyLog copies dfs's output into dfs.log until it ends, sending the API's
// address on addr once it is logged, and returns what cmd's Wait returns. A
// line of any length is read whole, and the output is drained to its end,
// past a write to dfs.log that fails, as on a full device, so dfs never
// blocks writing its log. The first such failure is kept for Stop to say,
// since this runs beside the caller, whose writer it must not share.
func (s *Server) copyLog(pipe io.Reader, addr chan<- string) error {
	r, d := bufio.NewReader(pipe), &drain{w: s.log}
	// The first failure is kept across a restart, so a later run that
	// writes cleanly does not hide it.
	defer func() {
		if s.logErr == nil {
			s.logErr = d.err
		}
	}()
	for {
		line, err := r.ReadString('\n')
		_, _ = io.WriteString(d, line)
		if m := apiListening.FindStringSubmatch(line); m != nil {
			s.metrics = m[2]
			addr <- m[1]
			break
		}
		if err != nil {
			break
		}
	}
	_, _ = io.Copy(d, r)
	return s.cmd.Wait()
}

// drain is w taking every write as written, so a copy into it reads its
// source to the end whatever w answers; err is the first failure of w.
type drain struct {
	w   io.Writer
	err error
}

func (d *drain) Write(p []byte) (int, error) {
	if _, err := d.w.Write(p); err != nil && d.err == nil {
		d.err = err
	}
	return len(p), nil
}

// waitReady polls /health/ready until it answers ready, or dfs exits, or
// ctx ends.
func (s *Server) waitReady(ctx context.Context) error {
	for {
		got, err := ready(ctx, s.api)
		if got == "ready" {
			return nil
		}
		select {
		case <-s.exited:
			return fmt.Errorf("dfs exited before its API answered ready (%v, last %q, %v); its output is %s", s.err, got, err, s.log.Name())
		case <-ctx.Done():
			return fmt.Errorf("the API never answered ready (last %q, %v): %w", got, err, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// ready asks the API's readiness probe once, and returns its word.
func ready(ctx context.Context, api string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/health/ready", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return strings.TrimSpace(string(b)), err
}

// waitSpares polls the node's metrics until its journal holds every content
// spare its pool keeps, or dfs exits, or ctx ends.
//
// decision: a node answers ready while its journal's pool is still making its
// first spares, and a write that needs one is refused retry-later, which a
// suite's first write meets and does not retry. Until readiness covers the
// spares, a fixture waits here before it lets a suite start. Withdraw this
// wait once readiness covers them.
func (s *Server) waitSpares(ctx context.Context) error {
	for {
		got, err := s.spares(ctx)
		if got >= journalSpareTarget {
			return nil
		}
		select {
		case <-s.exited:
			return fmt.Errorf("dfs exited before its journal held its %d spares (last %d, %v); its output is %s",
				journalSpareTarget, got, err, s.log.Name())
		case <-ctx.Done():
			return fmt.Errorf("the journal never held its %d spares (last %d, %v): %w",
				journalSpareTarget, got, err, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// spares reads the content spares the node's journal holds from the metrics
// endpoint's dittofs_journal_spares series, taking the least sample when the
// node runs more than one journal, and zero when no sample is reported.
func (s *Server) spares(ctx context.Context) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+s.metrics+"/metrics", nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	const series = "dittofs_journal_spares"
	least := -1
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, series) {
			continue
		}
		// The series' name, its labels, a space, then the sample's value.
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(line[i+1:]), 64)
		if err != nil {
			return 0, fmt.Errorf("reading %s: %w", series, err)
		}
		if least < 0 || int(v) < least {
			least = int(v)
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return max(least, 0), nil
}

// signIn signs the administrator in and keeps a client carrying its token.
func (s *Server) signIn(ctx context.Context) error {
	bare, err := client.New(s.api)
	if err != nil {
		return err
	}
	s.session = &session{c: bare, password: s.password}
	if _, err := s.session.Refresh(ctx, ""); err != nil {
		return err
	}
	s.client, err = client.New(s.api, client.WithTokenSource(s.session))
	return err
}

// discover reads what a start decides that the placeholders carry: the NFS
// adapter's bound port, which a restart can move. While the adapter is
// enabled it waits until the node reports it serving, its port with it, or
// dfs exits, or ctx ends; an adapter not enabled, as before configure enables
// it, leaves the port unset.
func (s *Server) discover(ctx context.Context) error {
	s.nfsPort, s.smbPort = 0, 0
	var last apiv1.AdapterStatus // the status the last answered read held
	for {
		a, err := s.client.Adapters().Get(ctx, "nfs")
		if err == nil && !a.Spec.Enabled {
			return nil
		}
		if err == nil {
			last = a.Status
			for _, n := range a.Status.Nodes {
				if n.State == apiv1.AdapterServing && n.Port > 0 {
					s.nfsPort = int(n.Port)
					return nil
				}
			}
		}
		select {
		case <-s.exited:
			return fmt.Errorf("dfs exited before its NFS adapter served (%v); its output is %s", s.err, s.log.Name())
		case <-ctx.Done():
			return fmt.Errorf("the NFS adapter never served (last status %+v, last read %v): %w", last, err, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// session is the administrator's token, signed in again when the server
// refuses it.
type session struct {
	c        *client.Client
	password string
	mu       sync.Mutex
	access   string
	signIns  int
}

func (t *session) Token(context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.access, nil
}

func (t *session) Refresh(ctx context.Context, _ string) (string, error) {
	tk, err := t.c.SignIn(ctx, "admin", []byte(t.password))
	if err != nil {
		return "", fmt.Errorf("signing in as admin: %w", err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.access = tk.Access
	t.signIns++
	return tk.Access, nil
}

// configure creates the users User and User2, with their UIDs, and the
// fixture's users, each with its UID, all with the password {password}
// names; each of the fixture's shares with its grants; and, for a fixture
// serving NFS, enables the NFS adapter on a port the system picks, and reads
// that port.
func (s *Server) configure(ctx context.Context) error {
	users := []apiv1.UserSpec{{Name: User, UID: new(UserUID)}, {Name: User2, UID: new(User2UID)}}
	for _, u := range s.f.Users {
		uid := uint32(os.Getuid())
		if u != "self" {
			var err error
			if uid, err = registry.UserUID(u); err != nil {
				return fmt.Errorf("the fixture user %s: %w", u, err)
			}
		} else if uid == 0 {
			// The API refuses UID 0 as root's, and root is what squash decides.
			return errors.New("the fixture user self needs an ordinary user's UID, and dt runs as root")
		}
		users = append(users, apiv1.UserSpec{Name: fixtureUser(u), UID: &uid})
	}
	for _, u := range users {
		res, err := s.client.Users().Create(ctx, u)
		if err != nil {
			return fmt.Errorf("creating the user %s: %w", u.Name, err)
		}
		if res.Resource == nil {
			return fmt.Errorf("creating the user %s started an operation", u.Name)
		}
		s.users[u.Name] = res.Resource.ID
		if err := s.client.Users().SetPassword(ctx, res.Resource.ID, []byte(s.userPassword)); err != nil {
			return fmt.Errorf("setting the password of %s: %w", u.Name, err)
		}
	}
	for _, name := range s.shares {
		if err := s.addShare(ctx, name); err != nil {
			return err
		}
	}
	if !s.f.NFS.Serves() {
		return nil
	}
	a, err := s.client.Adapters().Get(ctx, "nfs")
	if err != nil {
		return fmt.Errorf("reading the NFS adapter: %w", err)
	}
	// Port 0 lets the system pick, so cells run beside each other and beside
	// a server already on the default port.
	//
	// decision: the fixture's lease is not set, since the node has no lease
	// setting. Set it once the node takes one.
	spec := apiv1.AdapterSpec{Enabled: true, Settings: map[string]json.RawMessage{"port": json.RawMessage("0")}}
	if _, err := s.client.Adapters().Put(ctx, "nfs", spec, a.ETag); err != nil {
		return fmt.Errorf("enabling the NFS adapter: %w", err)
	}
	if err := s.discover(ctx); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(s.out, "[dt] fixture: NFS serves %s at %s:%d\n", Share, s.server, s.nfsPort)
	return nil
}

// everyone is the name grants gives the everyone group, which no user record
// holds.
const everyone = "everyone"

// fixtureUser is the name of the fixture user u, a UID or self, names.
func fixtureUser(u string) string { return "dt-uid-" + u }

// grants is the access each fixture user holds on every share of fixture f,
// by the user's name, as RFC 29 §4.2 gives it: each of the fixture's users
// holds read-write; on a shares file's shares, {user} holds admin; on the
// default share, {user} holds read-write when the fixture mounts it over SMB,
// since the mount is {user}'s; otherwise {user} and {user2} hold none of
// their own. Beside them, everyone holds read-write on a share that squashes
// nobody and read on one with any other squash (root, all or unset), for the
// reason addShare gives.
func grants(f registry.Fixture) map[string]string {
	g := map[string]string{}
	for _, u := range f.Users {
		g[fixtureUser(u)] = "read-write"
	}
	switch {
	case f.Shares != "":
		g[User] = "admin"
	case f.SMB.Mount:
		g[User] = "read-write"
	}
	g[everyone] = "read"
	if f.Squash == "none" {
		g[everyone] = "read-write"
	}
	return g
}

// addShare creates the share name, admitting every client with the
// fixture's squash and offering AUTH_SYS, and Kerberos too in a fixture with
// Kerberos, puts its grants, and waits until the node applied it.
func (s *Server) addShare(ctx context.Context, name string) error {
	flavors := []string{"sys"}
	if s.f.Kerberos {
		flavors = append(flavors, "kerberos")
	}
	sh, err := s.client.CreateShare(ctx, apiv1.NewShare{
		Spec:         apiv1.ShareSpec{Name: name, Path: "/" + name, Namespace: s.namespace},
		ExportPolicy: apiv1.ExportPolicySpec{Flavors: flavors, Squash: s.f.Squash, Clients: []apiv1.ClientRule{}},
	})
	if err != nil {
		return fmt.Errorf("creating the share %s: %w", name, err)
	}
	s.shareIDs[name] = sh.ID
	for user, access := range grants(s.f) {
		id := s.users[user]
		// decision: everyone holds read-write on a share that squashes
		// nobody, and read on one with any other squash: root, all, or
		// unset, which squashes root. A suite on a share that squashes
		// nobody runs as root, and may act as anonymous; on any other,
		// root is mapped to anonymous, and the kernel mounts the share as
		// root. No record a grant could name
		// holds root's or anonymous's number, so the group is the one grant
		// that admits them. Root's privileges come from the squash, not
		// from the grant. Its ceiling: every caller no record names, on any
		// client the share's rules admit, reads such a share, and writes the
		// first kind, so no cell can see a read refused to an unnamed caller
		// there. Narrow it to root's or anonymous's own grant once a grant
		// can name them.
		if user == everyone {
			id = entity.Everyone.ID.String()
		}
		if _, err := s.client.Grants(sh.ID).Put(ctx, id, apiv1.GrantSpec{Access: access}, "*"); err != nil {
			return fmt.Errorf("granting %s %s on the share %s: %w", user, access, name, err)
		}
	}
	return s.WaitApplied(ctx, sh.ID)
}

// kerberos starts the fixture's KDC, its output in out/kdc.log, with the
// server's principals for {server}, sets the keytab it wrote as the server's
// and waits until the node applied it, then gets {user}'s ticket.
//
// decision: the keytab is set through the API, as an operator sets it, since
// the bootstrap takes none: identity reads it as a secret of the
// installation.
func (s *Server) kerberos(ctx context.Context, out string) error {
	port, err := freePort()
	if err != nil {
		return err
	}
	if s.kdc, err = startKDC(ctx, filepath.Join(s.home, "kdc"), s.server, s.userPassword, port, out); err != nil {
		return fmt.Errorf("the KDC: %w", err)
	}
	keytab, err := os.ReadFile(filepath.Join(s.kdc.dir, keytabFile))
	if err != nil {
		return fmt.Errorf("the KDC's keytab: %w", err)
	}
	if _, _, err := s.client.SetKeytab(ctx, keytab, "*"); err != nil {
		return fmt.Errorf("setting the server's keytab: %w", err)
	}
	if err := s.waitSettingApplied(ctx, keytabSetting); err != nil {
		return err
	}
	if err := s.kdc.ticket(ctx, s.userPassword); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(s.out, "[dt] fixture: KDC for %s on port %d, %s's ticket in %s\n", strings.Join(principals(s.server), " "), port, User, ccacheFile)
	return nil
}

// keytabSetting is the installation's setting that names the keytab's
// secret, which setting the keytab writes.
const keytabSetting = "identity.keytab"

// waitSettingApplied polls the installation's setting key until every node
// reporting it applied it, at least one, or ctx ends.
func (s *Server) waitSettingApplied(ctx context.Context, key string) error {
	for {
		st, err := s.client.Settings(client.ScopeInstallation, "").Get(ctx, key)
		if err == nil && st.Status.Applied != nil && st.Status.Applied.Of > 0 && st.Status.Applied.Nodes == st.Status.Applied.Of {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the setting %s was not applied (status %+v, %v): %w", key, st.Status, err, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// freePort is a TCP port on loopback that was free when asked.
//
// ponytail: another process may take the port before the KDC binds it,
// which fails the KDC's start. Have the KDC bind port 0 and report its
// port if that shows up.
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// WaitApplied polls the share whose ID is id until every node reporting it
// applied it and none refused it, or ctx ends.
func (s *Server) WaitApplied(ctx context.Context, id string) error {
	for {
		sh, err := s.client.Shares().Get(ctx, id)
		if err == nil && applied(sh.Status) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the share %s was not applied (status %+v, %v): %w", id, sh.Status, err, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// applied reports whether a share's status has it applied on every node
// reporting it, at least one, and refused by none.
func applied(st apiv1.ShareStatus) bool {
	return st.Applied != nil && st.Applied.Of > 0 && st.Applied.Nodes == st.Applied.Of && st.Refused == 0
}

// Reset deletes the share a test runs on, its {share}, and creates it again
// with its grants.
//
// decision: Reset waits for the delete's answer, not for the deletion's
// operation to end, since a share deletion's last step waits for the journal
// to forget the share's tag, which it cannot yet, so the operation never
// ends. The share leaves the list and frees its name once the delete is
// answered, but the old share stays removing, with its grants, and the new
// one is created on the same namespace, which races that deletion once the
// share holds files. A fixture must therefore serve no files through a reset
// share until a share's deletion ends, and each reset then gets a namespace
// of its own, through the API once the table declares a namespace's section.
func (s *Server) Reset(ctx context.Context, name string) error {
	id, ok := s.shareIDs[name]
	if !ok {
		return fmt.Errorf("the fixture has no share %s", name)
	}
	// A share already removing, by an earlier Reset whose recreate failed or
	// by the test itself, is not deleted again: the store refuses that as
	// stale, which would fail every later reset of the cell.
	if id != "" {
		tagged, err := s.client.Shares().Get(ctx, id)
		if err == nil && tagged.Status.State != "removing" {
			_, err = s.client.Shares().Delete(ctx, id, tagged.ETag)
		}
		if err != nil {
			return fmt.Errorf("deleting the share %s: %w", name, err)
		}
		s.shareIDs[name] = ""
	}
	if err := s.addShare(ctx, name); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(s.out, "[dt] fixture: share %s recreated\n", name)
	return nil
}

// Placeholders returns what the server gives a cell's commands, by name, as
// its current start decided them.
func (s *Server) Placeholders() map[string]string {
	vals := map[string]string{"server": s.server, "share": s.shares[0], "user": User, "user2": User2, "password": s.userPassword}
	if s.nfsPort > 0 {
		vals["nfs-port"] = strconv.Itoa(s.nfsPort)
	}
	if s.smbPort > 0 {
		vals["smb-port"] = strconv.Itoa(s.smbPort)
	}
	if s.mount != "" {
		vals["mount"] = s.mount
	}
	if s.kdc != nil {
		maps.Copy(vals, kerberosPlaceholders(s.kdc.dir))
	}
	if s.clients != nil && s.clients.n == 2 {
		vals["client2"] = s.clients.addr(2)
	}
	return vals
}

// Kill ends dfs's group with SIGKILL, leaving its installation for Restart.
// It returns an error, and leaves dfs not restartable, when dfs had already
// exited on its own: a crash it would otherwise hide.
func (s *Server) Kill() error {
	select {
	case <-s.exited:
		return fmt.Errorf("dfs exited on its own before Kill (%v); its output is %s", s.err, s.log.Name())
	default:
	}
	stopGroup(s.cmd, true)
	<-s.exited
	s.killed = true
	return nil
}

// Halt stops dfs's group as Stop does, SIGTERM and stopGrace to exit before
// SIGKILL, but leaves its installation for Restart: a clean stop, where
// Kill's is a crash. It returns an error, and leaves dfs not restartable,
// when dfs had already exited on its own, as Kill does; and an error when
// dfs did not exit zero on the signal, after which Restart may still start
// it.
func (s *Server) Halt() error {
	select {
	case <-s.exited:
		return fmt.Errorf("dfs exited on its own before Halt (%v); its output is %s", s.err, s.log.Name())
	default:
	}
	stopGroup(s.cmd, false)
	select {
	case <-s.exited:
	case <-time.After(cmp.Or(s.grace, stopGrace)):
		stopGroup(s.cmd, true)
		<-s.exited
	}
	s.killed = true
	return stopResult(false, s.err, s.log.Name())
}

// Restart starts dfs again over the installation a Kill or a Halt left, and
// signs in again.
//
// ponytail: a mounted share is left as it was. The node binds a new NFS
// port, so the mount still names the old one, as it does a dead server after
// Kill, and Reset's new share has new handles. No cell mounts and then kills
// or resets; remount in each once one does. It refuses a dfs that neither Kill nor Halt ended, or a server Stop ended, so it
// never leaves a dfs that nothing stops.
func (s *Server) Restart(ctx context.Context) error {
	if !s.killed || s.stopDone {
		return errors.New("Restart follows a Kill or a Halt, before Stop")
	}
	return s.run(ctx)
}

// Stop unmounts the share, stops the process group dt started dfs in, and
// nothing outside it, removes the namespaced clients, and removes the
// server's data; its output stays. dfs gets SIGTERM and
// stopGrace to exit before SIGKILL. Its error is stopResult's.
func (s *Server) Stop() error {
	s.stop.Do(func() {
		s.stopDone = true
		if s.mount != "" {
			s.unmount() // first, since an unmount waits on a server that is gone
		}
		defer func() {
			if s.kdc != nil {
				s.kdc.stop()
			}
			if s.clients != nil {
				s.clients.down() // after the unmount, which runs in the first client
			}
			_ = s.log.Close()
			_ = os.RemoveAll(s.data)
			_ = os.RemoveAll(s.home)
		}()
		if s.cmd == nil {
			return
		}
		// Deferred after the cleanup, so it runs first, once dfs has exited.
		defer func() {
			if s.logErr != nil {
				_, _ = fmt.Fprintf(s.out, "[dt] fixture: dfs.log is cut short, a write to it failed: %v\n", s.logErr)
			}
		}()
		early := false
		select {
		case <-s.exited:
			early = !s.killed
		default:
			stopGroup(s.cmd, false)
			select {
			case <-s.exited:
			case <-time.After(cmp.Or(s.grace, stopGrace)):
				stopGroup(s.cmd, true)
				<-s.exited
			}
		}
		if s.killed {
			return
		}
		s.stopErr = stopResult(early, s.err, s.log.Name())
	})
	return s.stopErr
}

// stopResult is Stop's answer for a dfs that exited before Stop, early, or
// on Stop's SIGTERM with Wait's error waitErr: an error when dfs ended before
// its cell did, the server crashing under it, or didn't exit zero on the
// signal; nil otherwise. log names dfs's output.
func stopResult(early bool, waitErr error, log string) error {
	switch {
	case early:
		return fmt.Errorf("dfs exited before its cell ended (%v); its output is %s", waitErr, log)
	case waitErr != nil:
		return fmt.Errorf("dfs did not stop cleanly on SIGTERM (%v); its output is %s", waitErr, log)
	}
	return nil
}
