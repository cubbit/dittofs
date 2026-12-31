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
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
	"github.com/cubbit/dittofs/test/harness/needs"
	"github.com/cubbit/dittofs/test/harness/registry"
)

// apiListening matches the record dfs start logs naming the API's and the
// metrics listener's bound addresses; the metrics address is absent from a
// stand-in for dfs that logs only the API's.
var apiListening = regexp.MustCompile(`node: listening api=(\S+)(?: metrics=(\S+))?`)

// passwordEnv is the variable dfs init reads the administrator's first
// password from.
const passwordEnv = "DT_ADMIN_PASSWORD"

// The fixture journal's stock. The defaults are 16 streams and one spare
// per stream, with a headroom spare per stream, a repack reserve and a
// reconcile spare: 34 segments of the format's 256 MiB, about 8.5 GiB, made
// and conditioned before the node is ready, and a refill of the same size
// after a suite's first test. On the fixture's 12 GiB image that leaves
// little room for the suite's own files, and on a slow runner the first
// stock outlasts the setup budget and the refill outlasts a test's. Two
// streams, and the one spare per stream the journal defaults to, keep the
// whole stock at six segments (about 1.5 GiB), enough for two concurrent
// first rolls, and leave the image to the suite.
const fixtureJournalStreams = 2

// installedText is what dfs init answers over a finished installation.
const installedText = "the installation is already initialised"

// Start initialises an installation under out/dfs with dfs init from bin,
// starts it there with dfs start, its output in out/dfs.log, and configures
// it through the API as f asks: the users User and User2 and the fixture's
// users, a remote store and the namespace on it, the fixture's shares in
// that namespace, each with its flags and the grants RFC 29 gives on it,
// applied on the node, and the adapter of each protocol f serves; then it brings up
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
	shares, smbFlags, err := loadShares(f.Shares)
	if err != nil {
		return nil, err
	}
	s := &Server{f: f, data: filepath.Join(out, "dfs"), server: server, host: server, shares: shares, smbFlags: smbFlags,
		out: w, cell: filepath.Base(out), bin: bin, password: secret(), userPassword: secret(), users: map[string]string{}, shareIDs: map[string]string{}}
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
	if err == nil && f.NFS.Mounts() {
		err = s.mountShare(ctx, s.server, f.NFS)
	}
	if err == nil && f.SMB.Mount {
		err = s.mountSMB(ctx, s.server, s.userPassword)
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
// s.data, and runs dfs init over them.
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
journals: [ { path: %q, streams: %d } ]
keys: { storage: { kind: local, local: { file: %q } }, protocol: { kind: local, local: { file: %q } } }
api: { listen: ['127.0.0.1:0'] }
metrics: { listen: '127.0.0.1:0' }
adapters: { listen: [%q] }
sidecars: { rpcbind: { socket: %q } }
`, uuid.UUID(s.node), s.store(), journal, fixtureJournalStreams,
		filepath.Join(s.data, "storage.key"), filepath.Join(s.data, "protocol.key"), s.server, rpcbind)
	if err := os.WriteFile(s.config, []byte(config), 0o600); err != nil {
		return err
	}
	return s.initialise(ctx)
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
	return append(env, s.own()...)
}

// own are the variables of a child's environment that the fixture sets.
func (s *Server) own() []string {
	return []string{"HOME=" + s.home, "USERPROFILE=" + s.home, "LOCALAPPDATA=" + filepath.Join(s.home, "local"),
		"APPDATA=" + filepath.Join(s.home, "roaming"), "XDG_CONFIG_HOME=" + filepath.Join(s.home, "config"),
		"XDG_STATE_HOME=" + filepath.Join(s.home, "state"), "XDG_DATA_HOME=" + filepath.Join(s.home, "data"),
		"XDG_CACHE_HOME=" + filepath.Join(s.home, "cache"), "DITTOFS_ENCRYPTION_PASSPHRASE=" + s.passphrase}
}

// run starts dfs start in a process group of its own, reads the API's
// address from its log, waits until the API answers ready, signs in as the
// administrator, and reads what this start decided.
func (s *Server) run(ctx context.Context) error {
	_ = os.Remove(s.pidFile()) // an earlier start's
	argv := s.startCommand()
	_, _ = fmt.Fprintf(s.out, "[dt] fixture: $ %s\n", strings.Join(argv, " "))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = s.env()
	coverDir, cover := "", false
	for _, kv := range cmd.Env {
		if kv == CoverageEnv+"=1" {
			cover = true
		}
		if dir, ok := strings.CutPrefix(kv, "GOCOVERDIR="); ok {
			coverDir = dir
		}
	}
	s.coverDir = ""
	if cover {
		s.coverDir = coverDir
	}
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
	s.pid = s.readPID()
	if s.coverDir != "" {
		marker := filepath.Join(s.coverDir, StartMarkerPrefix+strconv.Itoa(s.pid))
		if err := os.WriteFile(marker, nil, 0o644); err != nil {
			s.end(true)
			<-s.exited
			return fmt.Errorf("writing coverage start marker: %w", err)
		}
	}
	select {
	case a := <-addr:
		s.api = "http://" + a
	case <-s.exited:
		return fmt.Errorf("dfs exited before it logged its API's address (%v); its output is %s", s.err, s.log.Name())
	case <-ctx.Done():
		return ctx.Err()
	}
	_, _ = fmt.Fprintf(s.out, "[dt] fixture: dfs started, pid %d, API at %s, output in %s\n", s.pid, s.api, s.log.Name())
	s.publishMetrics()
	if err := s.waitReady(ctx); err != nil {
		return err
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
			if s.metrics == "off" { // no listener, so no address
				s.metrics = ""
			}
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

// discover reads what a start decides that the placeholders carry: the port
// each adapter bound.
func (s *Server) discover(ctx context.Context) error {
	s.nfsPort, s.smbPort = 0, 0
	var err error
	if s.smbPort, err = s.boundPort(ctx, "smb"); err != nil {
		return err
	}
	s.nfsPort, err = s.boundPort(ctx, "nfs")
	return err
}

// boundPort is the port the adapter protocol serves on. While the adapter is
// enabled it waits until the node reports it serving, its port with it, or
// dfs exits, or ctx ends; the port of an adapter not enabled, as before
// configure enables it, is 0.
func (s *Server) boundPort(ctx context.Context, protocol string) (int, error) {
	name := strings.ToUpper(protocol)
	var last apiv1.AdapterStatus // the status the last answered read held
	for {
		a, err := s.client.Adapters().Get(ctx, protocol)
		if err == nil && !a.Spec.Enabled {
			return 0, nil
		}
		if err == nil {
			last = a.Status
			for _, n := range a.Status.Nodes {
				if n.State == apiv1.AdapterServing && n.Port > 0 {
					return int(n.Port), nil
				}
			}
		}
		select {
		case <-s.exited:
			return 0, fmt.Errorf("dfs exited before its %s adapter served (%v); its output is %s", name, s.err, s.log.Name())
		case <-ctx.Done():
			return 0, fmt.Errorf("the %s adapter never served (last status %+v, last read %v): %w", name, last, err, ctx.Err())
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
// names; for the fixture user self, a group holding dt's own gid, and a
// group holding each of the fixture's groups' gids; the
// remote store and namespace the shares are in; each of the fixture's
// shares with its flags and grants; the fixture's lease and per-source proposal cap,
// as the node's open_state.lease and open_state.proposals_per_source, which
// the node reads only as it starts, so dfs is halted and started again once
// and each setting waited on until applied; and enables the adapter of each
// protocol the fixture serves.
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
	// A claimed gid no group holds is dropped, and a create then stamps the
	// owner's principal, shown as 65534, where the suite expects its own
	// gid. Gid 0 needs no record: it maps to root by rule.
	//
	// A numeric fixture user names a uid alone and so no gid: the gids a
	// suite's callers claim are the fixture's groups, each a record of its
	// own. A record needs no members, since a claimed gid is the caller's
	// group whenever a record holds it.
	var groups []apiv1.GroupSpec
	if gid := uint32(os.Getgid()); slices.Contains(s.f.Users, "self") && gid != 0 {
		groups = append(groups, apiv1.GroupSpec{Name: "dt-gid-self", GID: &gid})
	}
	for _, g := range s.f.Groups {
		gid, err := registry.GroupGID(g)
		if err != nil {
			return fmt.Errorf("the fixture group %s: %w", g, err)
		}
		groups = append(groups, apiv1.GroupSpec{Name: "dt-gid-" + g, GID: &gid})
	}
	for _, g := range groups {
		if _, err := s.client.Groups().Create(ctx, g); err != nil {
			return fmt.Errorf("creating the group of gid %d: %w", *g.GID, err)
		}
	}
	if err := s.addNamespace(ctx); err != nil {
		return err
	}
	for _, name := range s.shares {
		if err := s.addShare(ctx, name); err != nil {
			return err
		}
	}
	// open state's settings, which the node reads only as it starts.
	restart := map[string]json.RawMessage{}
	if s.f.Lease != "" {
		restart[leaseSetting] = json.RawMessage(strconv.Quote(s.f.Lease))
	}
	if s.f.ProposalsPerSource != 0 {
		restart[proposalsSetting] = json.RawMessage(strconv.Itoa(s.f.ProposalsPerSource))
	}
	if len(restart) > 0 {
		for key, v := range restart {
			if _, err := s.client.Settings(client.ScopeInstallation, "").Put(ctx, key, apiv1.SettingSpec{Value: v}, "*"); err != nil {
				return fmt.Errorf("setting %s to %s: %w", key, v, err)
			}
		}
		if err := s.Halt(); err != nil {
			return fmt.Errorf("halting dfs to take open state's settings: %w", err)
		}
		if err := s.Restart(ctx); err != nil {
			return fmt.Errorf("starting dfs again with open state's settings: %w", err)
		}
		for key := range restart {
			if err := s.waitSettingApplied(ctx, key); err != nil {
				return err
			}
		}
	}
	// SMB comes first, for the port a fixture names for it: NFS then finds
	// that port held.
	var err error
	if s.f.SMB.Enabled {
		if s.smbPort, err = s.enable(ctx, "smb", s.f.SMB.Port); err != nil {
			return err
		}
	}
	if s.f.NFS.Serves() {
		s.nfsPort, err = s.enable(ctx, "nfs", 0)
	}
	return err
}

// enable enables the adapter protocol on port, or on a free one when port is
// 0, waits until it serves, and returns the port it bound.
func (s *Server) enable(ctx context.Context, protocol string, port int) (int, error) {
	name := strings.ToUpper(protocol)
	a, err := s.client.Adapters().Get(ctx, protocol)
	if err != nil {
		return 0, fmt.Errorf("reading the %s adapter: %w", name, err)
	}
	// A port found free lets cells run beside each other and
	// beside a server already on the default port. It is set as the
	// adapter's own, not left 0, so a Restart binds it again and a client
	// mounted before the restart reaches the server after it.
	if port == 0 {
		if port, err = freePort(); err != nil {
			return 0, err
		}
	}
	spec := apiv1.AdapterSpec{Enabled: true, Settings: map[string]json.RawMessage{"port": json.RawMessage(strconv.Itoa(port))}}
	if _, err := s.client.Adapters().Put(ctx, protocol, spec, a.ETag); err != nil {
		return 0, fmt.Errorf("enabling the %s adapter: %w", name, err)
	}
	if port, err = s.boundPort(ctx, protocol); err != nil {
		return 0, err
	}
	_, _ = fmt.Fprintf(s.out, "[dt] fixture: %s serves /%s at %s:%d\n", name, strings.Join(s.shares, ", /"), s.server, port)
	return port, nil
}

// addNamespace creates, through the API, the remote store and the
// namespace on it that the fixture's shares are in.
//
// decision: the API checks and seals the credential, but nothing dials the
// store's endpoint, since no node composes a remote store yet and a memory
// or badger profile reads no block from it. Give the fixture a real store
// once the store's capability check is built, since that check dials the
// endpoint and would fail every start here, and an S3 profile with it.
func (s *Server) addNamespace(ctx context.Context) error {
	cred, err := json.Marshal(map[string]string{"access_key_id": "dt", "secret_access_key": secret()})
	if err != nil {
		return err
	}
	store, err := s.client.Stores().Create(ctx, apiv1.StoreSpec{
		Settings: map[string]json.RawMessage{
			"remote.endpoint": json.RawMessage(`"https://store.invalid"`),
			"remote.bucket":   json.RawMessage(`"dt-fixture"`),
			// A key file no node reads: no material provider is composed yet.
			"remote.materials": json.RawMessage(`{"key_file":"/etc/dittofs/master.key"}`),
		},
		Credential: &apiv1.StoreCredential{Value: cred},
	})
	if err != nil {
		return fmt.Errorf("creating the remote store: %w", err)
	}
	ns, err := s.client.Namespaces().Create(ctx, apiv1.NamespaceSpec{
		Store:    store.ID,
		Settings: map[string]json.RawMessage{"remote.prefix": json.RawMessage(`"dt/"`), "encrypts": json.RawMessage(`false`)},
	})
	if err != nil {
		return fmt.Errorf("creating the namespace: %w", err)
	}
	s.namespace = ns.ID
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
// reason addShare gives; but on a shares file's shares only when the fixture
// serves NFS, whose callers are that reason, since everyone's grant admits
// {user2}, whom such a share refuses.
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
	if f.Shares == "" || f.NFS.Serves() {
		g[everyone] = "read"
		if f.Squash == "none" {
			g[everyone] = "read-write"
		}
	}
	return g
}

// writableRoot is the mode of a share root every caller may write to, as
// knfsd's export directory is.
const writableRoot = "0777"

// shareRoot is the root a share of fixture f is created with: world-writable
// when a suite runs as the ordinary user dt runs as, whether dt or the suite
// mounts the share, or reaches over Kerberos a share dt does not mount, since
// a new share's root is otherwise owned by nobody at 0755 and those callers
// could create nothing at it; and owned by user, the ID of {user}, on a shares
// file's shares and on one dt mounts over SMB, as {user}, so {user} writes at
// its root. The default root otherwise.
//
// ponytail: makes it world-writable as knfsd's export directory is, since the
// suites' callers are several users; give it an owner instead once a suite
// needs a root that refuses some caller.
func shareRoot(f registry.Fixture, user string) *apiv1.ShareRoot {
	var root apiv1.ShareRoot
	if f.Shares != "" || f.SMB.Mount {
		root.Owner = user
	}
	if slices.Contains(f.Users, "self") || f.Kerberos && f.NFS.Serves() && !f.NFS.Mounts() {
		root.Mode = writableRoot
	}
	return &root
}

// addShare creates the share name with its flags, admitting every client
// with the fixture's squash and offering AUTH_SYS, and Kerberos too in a
// fixture with Kerberos, puts its grants, and waits until the node applied
// it.
func (s *Server) addShare(ctx context.Context, name string) error {
	flavors := []string{"sys"}
	if s.f.Kerberos {
		flavors = append(flavors, "kerberos")
	}
	sh, err := s.client.CreateShare(ctx, apiv1.NewShare{
		Spec:         apiv1.ShareSpec{Name: name, Path: "/" + name, Namespace: s.namespace},
		ExportPolicy: apiv1.ExportPolicySpec{Flavors: flavors, Squash: s.f.Squash, Clients: []apiv1.ClientRule{}, SMB: s.smbFlags[name]},
		Root:         shareRoot(s.f, s.users[User]),
	})
	if err != nil {
		return fmt.Errorf("creating the share %s: %w", name, err)
	}
	s.shareIDs[name] = sh.ID
	for user, access := range grants(s.f) {
		id := s.users[user]
		// decision: everyone holds read-write on a share created with
		// squash none, and read on one created with any other squash: root,
		// all, or unset, which squashes root. SetSquash keeps the grant when
		// a fuzz cell switches the mode of a share created with squash none,
		// so squashed rounds can write. A suite on a share that squashes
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
	if s.f.SMB.Enabled {
		name, err := os.Hostname()
		if err != nil {
			return err
		}
		s.host = strings.ToLower(name) // Samba's client asks for no ticket to an address
	}
	if s.kdc, err = startKDC(ctx, filepath.Join(s.home, "kdc"), s.host, s.userPassword, port, out); err != nil {
		return fmt.Errorf("the KDC: %w", err)
	}
	if err := os.WriteFile(filepath.Join(s.kdc.dir, hostsFile), hosts(s.server, s.host), 0o644); err != nil {
		return err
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
	_, _ = fmt.Fprintf(s.out, "[dt] fixture: KDC for %s on port %d, %s's ticket in %s\n", strings.Join(principals(s.host), " "), port, User, ccacheFile)
	return nil
}

// leaseSetting is the installation's setting the fixture's lease is
// written to: open state's client lease, NFSv4's lease_time.
const leaseSetting = "open_state.lease"

// proposalsSetting is the installation's setting the fixture's per-source
// proposal cap is written to: the unconfirmed clients one address may hold.
const proposalsSetting = "open_state.proposals_per_source"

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

// SetSquash changes the export policy's squash mode on the fixture's first
// share. The share's grants stay as they were created, so a fixture started
// with squash none keeps everyone's read-write grant when switched to root or
// all for a round; the node reads the policy on every call, so the next call
// sees the new mode.
func (s *Server) SetSquash(ctx context.Context, mode string) error {
	switch mode {
	case "none", "root", "all":
	default:
		return fmt.Errorf("squash %q: want none, root or all", mode)
	}
	if len(s.shares) == 0 {
		return errors.New("the fixture has no share")
	}
	id := s.shareIDs[s.shares[0]]
	if id == "" {
		return fmt.Errorf("the fixture has no share %s", s.shares[0])
	}
	cur, err := s.client.ExportPolicies().Get(ctx, id)
	if err != nil {
		return fmt.Errorf("reading the export policy of %s: %w", s.shares[0], err)
	}
	spec := cur.Spec
	spec.Squash = mode
	if _, err := s.client.ExportPolicies().Put(ctx, id, spec, cur.ETag); err != nil {
		return fmt.Errorf("setting squash %s on %s: %w", mode, s.shares[0], err)
	}
	return s.WaitApplied(ctx, id)
}

// Reset deletes the share a test runs on, its {share}, waits until it is
// gone, and creates it again with its flags and grants.
func (s *Server) Reset(ctx context.Context, name string) error {
	id, ok := s.shareIDs[name]
	if !ok {
		return fmt.Errorf("the fixture has no share %s", name)
	}
	if id != "" {
		if err := s.removeShare(ctx, id); err != nil {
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

// removeShare deletes the share whose ID is id and polls it until it is gone,
// or ctx ends. The answer to the delete alone isn't enough: the share's files
// go after it, in the namespace the share Reset creates next is in. A share
// already removing, by an earlier Reset that ended before it was gone or by
// the test itself, is not deleted again: the store refuses that as stale,
// which would fail every later reset of the cell.
func (s *Server) removeShare(ctx context.Context, id string) error {
	for {
		sh, err := s.client.Shares().Get(ctx, id)
		if p, ok := errors.AsType[*apiv1.Problem](err); ok && p.Status == http.StatusNotFound {
			return nil
		}
		if err == nil && sh.Status.State != "removing" {
			_, err = s.client.Shares().Delete(ctx, id, sh.ETag)
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("it is still %s: %w", sh.Status.State, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Placeholders returns what the server gives a cell's commands, by name, as
// its current start decided them.
func (s *Server) Placeholders() map[string]string {
	vals := map[string]string{"server": s.host, "share": s.shares[0], "user": User, "user2": User2, "password": s.userPassword}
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
//
// decision: Kill keeps the covered start marker while SIGKILL loses the
// server's counters, so a base-cell test must not Kill a covered fixture
// server; only Halt and Stop flush counters.
func (s *Server) Kill() error {
	select {
	case <-s.exited:
		return fmt.Errorf("dfs exited on its own before Kill (%v); its output is %s", s.err, s.log.Name())
	default:
	}
	s.end(true)
	<-s.exited
	s.killed = true
	return nil
}

// Halt stops dfs's group as Stop does, SIGTERM and then haltGrace to exit
// before SIGKILL, so the node drains its adapters within their own deadline,
// but leaves its installation for Restart: a clean stop, where Kill's is a
// crash. It returns an error, and leaves dfs not restartable,
// when dfs had already exited on its own, as Kill does; and an error when
// dfs did not exit zero on the signal, after which Restart may still start
// it.
func (s *Server) Halt() error {
	select {
	case <-s.exited:
		return fmt.Errorf("dfs exited on its own before Halt (%v); its output is %s", s.err, s.log.Name())
	default:
	}
	s.end(false)
	select {
	case <-s.exited:
	case <-time.After(cmp.Or(s.grace, haltGrace)):
		s.end(true)
		<-s.exited
	}
	s.killed = true
	if err := stopResult(false, s.err, s.log.Name()); err != nil {
		return err
	}
	return s.verifyCoverage(s.pid)
}

// Restart starts dfs again over the installation a Kill or a Halt left, and
// signs in again. The node binds each adapter's port it bound before, so a
// client mounted before the restart reaches the server again.
//
// ponytail: a mounted share is left as it was, though Reset's new share has
// new handles. No cell mounts and then resets; remount in each once one
// does. It refuses a dfs that neither Kill nor Halt ended, or a server Stop
// ended, so it never leaves a dfs that nothing stops.
func (s *Server) Restart(ctx context.Context) error {
	if !s.killed || s.stopDone {
		return errors.New("Restart follows a Kill or a Halt, before Stop")
	}
	return s.run(ctx)
}

// Stop unmounts the share, stops the process group dt started dfs in, and
// nothing outside it, removes the namespaced clients, and removes the
// server's data; its output stays. dfs gets SIGTERM, on Windows a Ctrl+Break,
// and stopGrace to exit before SIGKILL, or haltGrace for a covered server, and
// its pid's counters are checked when GOCOVERDIR and DT_COVERAGE=1 are set.
// Its error is stopResult's or the counter check's.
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
			s.withdrawMetrics()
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
			s.end(false)
			select {
			case <-s.exited:
			case <-time.After(s.stopGrace()):
				s.end(true)
				<-s.exited
			}
		}
		if s.killed {
			return
		}
		s.stopErr = stopResult(early, s.err, s.log.Name())
		if s.stopErr == nil {
			s.stopErr = s.verifyCoverage(s.pid)
		}
	})
	return s.stopErr
}

// stopGrace is how long Stop waits after SIGTERM: the explicit grace when
// set, haltGrace for a covered server so it outlasts drainage and flushes its
// counters, else stopGrace.
func (s *Server) stopGrace() time.Duration {
	if s.coverDir != "" {
		return cmp.Or(s.grace, s.coverGrace, haltGrace)
	}
	return cmp.Or(s.grace, stopGrace)
}

// verifyCoverage requires a covcounters file for this server's pid in dt's
// covered GOCOVERDIR, so a killed or init-only process cannot stand in for
// the server's counters.
func (s *Server) verifyCoverage(pid int) error {
	if s.coverDir == "" {
		return nil
	}
	counter := false
	entries, err := os.ReadDir(s.coverDir)
	if err != nil {
		return fmt.Errorf("reading GOCOVERDIR: %w", err)
	}
	for _, e := range entries {
		if got, ok := CounterPID(e.Name()); ok && got == strconv.Itoa(pid) {
			counter = true
		}
	}
	if !counter {
		return fmt.Errorf("server pid %d wrote no covcounters file in %s; its output is %s", pid, s.coverDir, s.log.Name())
	}
	return nil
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
