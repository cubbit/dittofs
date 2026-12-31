// Package fixture sets up the server a cell's tests run against, and what
// they reach it through: DittoFS, initialised with dfs init and started with
// dfs start, or the kernel's NFS server, the namespaced clients, a KDC, an S3
// bucket, and the share's NFS and SMB mounts. dt starts it before a cell's
// first test and stops it after the last.
package fixture

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
	"github.com/cubbit/dittofs/test/harness/registry"
)

// Share is the fixture's share, the default one when no shares file is given.
const Share = "/export"

// User is {user} and User2 is {user2}: the test users every DittoFS fixture
// creates, each with its UID as its GID too, and the password {password}.
const (
	User     = "dt-user"
	UserUID  = uint32(65535)
	User2    = "dt-user2"
	User2UID = uint32(65536)
)

// CoverageEnv is the variable dt sets to 1 alongside GOCOVERDIR for a covered
// base cell, so a fixture only records server starts and checks counters when
// dt asked for coverage, not when go test -cover inherits GOCOVERDIR.
const CoverageEnv = "DT_COVERAGE"

// StartMarkerPrefix names the empty marker a covered fixture writes for each
// started server pid; dt requires a covcounters file for every marked pid.
const StartMarkerPrefix = "dfs-start."

// CounterPID returns the pid field of a covcounters.<hash>.<pid>.<nanos>
// filename.
func CounterPID(name string) (string, bool) {
	if !strings.HasPrefix(name, "covcounters.") {
		return "", false
	}
	parts := strings.Split(name, ".")
	if len(parts) < 4 {
		return "", false
	}
	return parts[2], true
}

// stopGrace is how long a process dt started has to exit before its group is
// killed.
const stopGrace = 10 * time.Second

// haltGrace is how long Halt gives dfs to exit, and Stop a covered server:
// a clean stop drains every adapter, a step the node bounds by the longest
// drain_timeout, 90 s by default, plus 30 s (RFC 23 §2.2), and its other steps
// take seconds.
const haltGrace = 3 * time.Minute

// Server is a DittoFS fixture: the dfs it started, the API client signed in
// as its administrator, the share it mounts, over NFS or SMB, the
// namespaced clients it mounts it from, and its KDC.
//
// decision: the SMB mount and the S3 bucket stay on Server, though no
// fixture reaches them yet (Unserved), because a fixture serving a protocol
// through the node reuses them. Delete them if that fixture lands without
// them.
type Server struct {
	f       registry.Fixture
	data    string
	server  string    // the address its adapters listen on
	host    string    // {server}: that address, or the name an SMB client with Kerberos connects to
	shares  []string  // the shares' names; the first is {share}
	nfsPort int       // 0 when the fixture serves no NFS
	smbPort int       // 0 when the fixture serves no SMB
	mount   string    // {mount}, once the fixture makes it
	clients *clients  // its namespaced clients, when it has them
	kdc     *kdc      // its KDC, when it has Kerberos
	out     io.Writer // dt's lines on the setup and the teardown
	cell    string    // the cell's slug, which names its output directory
	target  string    // the file naming the node's metrics listener, once publishMetrics wrote it

	bin          string            // the directory holding dfs
	config       string            // the bootstrap's path
	home         string            // the children's HOME, under which their XDG directories are
	passphrase   string            // the storage key's
	password     string            // the administrator's
	userPassword string            // {password}: the fixture users' own
	node         [16]byte          // the node's identity, which the bootstrap names
	namespace    string            // the ID of the namespace the shares are in
	users        map[string]string // each fixture user's ID, by name
	shareIDs     map[string]string // each share's ID, by name
	log          *os.File          // dfs.log, dfs init's and dfs start's output

	smbFlags map[string]apiv1.SMBShare // each share's, by name, as a shares file gives them; nil without one

	cmd     *exec.Cmd // dfs start, or the sudo above it, while it runs
	pid     int       // dfs's own
	exited  chan struct{}
	err     error // what cmd's Wait returned, once exited is closed
	logErr  error // the first write to dfs.log that failed, in this run or an earlier one; set as a run ends
	killed  bool  // Kill or Halt ended cmd, which Restart may replace
	api     string
	metrics string // the node's metrics listener, empty when dfs logged none or off
	client  *client.Client
	session *session // the client's token source

	grace      time.Duration // how long Stop waits after SIGTERM; zero is stopGrace, or haltGrace when coverDir is set
	coverGrace time.Duration // decision: a per-instance test seam for covered stops; zero uses haltGrace
	coverDir   string        // GOCOVERDIR from the server's environment, empty when uncovered
	stop       sync.Once
	stopDone   bool // Stop has run: nothing starts again
	stopErr    error
}

// Command is argv as a cell's test runs it, in dir with env added: on the
// fixture's namespaced client, as the user dt runs as, or without setpriv on
// a root suite (whose caller runs it as root), or else as it is.
func (s *Server) Command(argv []string, dir string, env []string, root bool) ([]string, error) {
	if s.clients == nil {
		return argv, nil
	}
	if root {
		// Without setpriv: the caller supplies root and environment (sudoIn
		// when dt runs as a user, or the inherited environment as root).
		return s.clients.enter(1, dir, argv...), nil
	}
	return s.clients.asUser(argv, dir, env)
}

// Client is the API client signed in as the administrator, signing in again
// when the server refuses its token. A Restart replaces it, so a caller
// asks again after one.
func (s *Server) Client() *client.Client { return s.client }

// Namespace is the ID of the namespace the fixture's shares are in.
func (s *Server) Namespace() string { return s.namespace }

// Metrics is the address of the node's metrics listener, as dfs logged it at
// its last start, empty when it logged none or off.
func (s *Server) Metrics() string { return s.metrics }

// secret returns 32 random hex digits.
func secret() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// iface is what choosing {server} reads of a network interface.
type iface struct {
	flags net.Flags
	addrs []net.Addr
}

// interfaces lists this machine's interfaces.
func interfaces() ([]iface, error) {
	list, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]iface, 0, len(list))
	for _, i := range list {
		addrs, _ := i.Addrs()
		out = append(out, iface{i.Flags, addrs})
	}
	return out, nil
}

// address is {server}, picked from this machine's interfaces.
func address() (string, error) {
	list, err := interfaces()
	if err != nil {
		return "", err
	}
	return pickAddress(list)
}

// pickAddress is {server} among the interfaces in list: the IPv4 address of
// the first that is up and not loopback, leaving out link-local addresses. A
// client connecting to it has an address of the same kind, which the server
// dials for NFSv4.0 callbacks; it refuses a loopback one.
func pickAddress(list []iface) (string, error) {
	for _, i := range list {
		if i.flags&net.FlagUp == 0 || i.flags&net.FlagLoopback != 0 {
			continue
		}
		for _, a := range i.addrs {
			if n, ok := a.(*net.IPNet); ok {
				if ip := n.IP.To4(); ip != nil && !ip.IsLinkLocalUnicast() && !ip.IsLoopback() {
					return ip.String(), nil
				}
			}
		}
	}
	return "", errors.New("this machine has no IPv4 address on an interface that is up and not loopback")
}
