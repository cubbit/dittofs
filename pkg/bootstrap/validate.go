package bootstrap

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/internal/kmip"
	"github.com/cubbit/dittofs/pkg/keyprovider"
)

// keyFileLimit is the most validate reads of a key file or a KMIP PEM file,
// each a few KiB, so a large regular file named there is not read whole.
const keyFileLimit = 64 << 10

// Validate refuses a bootstrap whose facts cannot make one node: a role
// missing, both roles naming one wrapping key, a listener off loopback with
// no certificate, a socket path no operating system could bind, a state
// directory another user could replace. It reads the bootstrap, the
// directories the environ argument names and the key files the bootstrap
// names; it creates nothing. It unwraps no key and calls no key server, so
// it needs no passphrase and ctx is not used: a wrong passphrase, or a key
// the server no longer holds, is the start's refusal.
//
// Every refusal is a line of the load's report, <where>: <key>: <rule>, and
// all are collected in one error.
func (b *Bootstrap) Validate(ctx context.Context, environ []string) error {
	var rep report

	b.validateFacts(&rep)
	b.validateKeys(false, &rep)
	b.validateDirs(lookupDirs(environ), processUser(), &rep)

	if len(rep) == 0 {
		return nil
	}

	return rep.err()
}

// ValidateKeys refuses the wrapping keys Validate refuses, and checks nothing
// else, for the initialisation step and a start, which cannot run without
// them. With allowMissing a local key file that does not exist passes, and
// the caller answers for it: dfs init creates it or refuses it, and a start
// refuses a node that is not initialised, then, when the node opens its keys,
// the missing file by its path.
func (b *Bootstrap) ValidateKeys(allowMissing bool) error {
	var rep report

	b.validateKeys(allowMissing, &rep)

	if len(rep) == 0 {
		return nil
	}

	return rep.err()
}

// validateFacts runs the checks that read nothing but the bootstrap: the
// roles, the required keys, the certificate and the socket path.
func (b *Bootstrap) validateFacts(rep *report) {
	b.validateRoles(rep)
	b.validateRequired(rep)
	b.validateCertificate(rep)
	b.validateSocket(rep)
}

// whereOf is the <where> of a refusal of a key nobody set: the file the
// bootstrap was read from, else the environment.
func (b *Bootstrap) whereOf() string {
	if b.where != "" {
		return b.where
	}

	return whereEnvironment
}

// validateRoles refuses a node that does not run both roles. The roles are
// compared as a set: both is the only accepted value, in any order, and a
// role listed twice is refused.
func (b *Bootstrap) validateRoles(rep *report) {
	var missing []string

	count := map[string]int{}

	for _, r := range b.Node.Roles {
		count[r]++
	}

	for _, role := range []string{"protocol", "storage"} {
		switch {
		case count[role] == 0:
			missing = append(missing, strconv.Quote(role))
		case count[role] > 1:
			rep.add(b.whereOf(), "node.roles", strconv.Quote(role)+" is listed twice")
		}
	}

	switch len(missing) {
	case 0:
	case 1:
		rep.add(b.whereOf(), "node.roles", "both roles are needed, "+missing[0]+" is missing")
	default:
		rep.add(b.whereOf(), "node.roles",
			"both roles are needed, "+strings.Join(missing, " and ")+" are missing")
	}
}

// validateRequired refuses the keys that are required here and not in Load,
// which the schema and show paths run with no node behind them: a node with
// no journal has nowhere to write, and a FoundationDB store with no cluster
// file has nowhere to look.
func (b *Bootstrap) validateRequired(rep *report) {
	if len(b.Journals) == 0 {
		rep.add(b.whereOf(), "journals", "required")
	}

	if b.Metadata.Backend == "foundationdb" && b.Metadata.FoundationDB.ClusterFile == "" {
		rep.add(b.whereOf(), "metadata.foundationdb.cluster_file",
			"required with metadata.backend: foundationdb")
	}
}

// validateCertificate refuses a node whose management API or metrics
// listener opens off loopback with no certificate: the API's password
// sign-in would travel in clear text. Loopback is read as RFC 23 §5.3 reads
// it, 127.0.0.0/8 and ::1 with an IPv4-mapped address read as its IPv4
// address; an unspecified address and a private one are off it.
//
// decision: a host name is off loopback here. Load refuses a host that is
// not an IP literal, so through a load the case never arrives; a bootstrap
// built by hand would need the name resolved, and the answer of a resolver
// is not a fact this check may depend on.
func (b *Bootstrap) validateCertificate(rep *report) {
	key, off := b.offLoopback()
	if !off {
		return
	}

	rule := "required, " + key + " has an address off loopback"

	if b.API.TLS.CertFile == "" {
		rep.add(b.whereOf(), "api.tls.cert_file", rule)
	}

	if b.API.TLS.KeyFile == "" {
		rep.add(b.whereOf(), "api.tls.key_file", rule)
	}
}

// offLoopback names the key of the first listen address that is not on
// loopback, and reports whether there is one. metrics.listen: off listens
// nowhere.
func (b *Bootstrap) offLoopback() (string, bool) {
	for _, a := range b.API.Listen {
		if !loopback(a) {
			return "api.listen", true
		}
	}

	if b.Metrics.Listen != "" && b.Metrics.Listen != "off" && !loopback(b.Metrics.Listen) {
		return "metrics.listen", true
	}

	return "", false
}

// loopback reports whether an ip:port address names the loopback.
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// validateSocket refuses an api.socket past the socket-address limit, the
// default one the directories make included: Load checks the paths a source
// gave, and the default is only known once the runtime directory is.
func (b *Bootstrap) validateSocket(rep *report) {
	if len(b.API.Socket) > socketLimit {
		rep.add(b.whereOf(), "api.socket",
			"longer than "+strconv.Itoa(socketLimit)+" bytes, the socket address limit")
	}
}

// validateKeys refuses two roles that name one wrapping key, since a leaked
// key would then open both kinds of secret, and a key the start would refuse
// with no passphrase and no server: a field kmip needs left empty, a file
// that cannot be read, a key file with no ID, a retired key that is the
// current one or another retired one.
//
// decision: keys are compared by ID without unwrapping them, so a copied key
// file and a link to one are one key, as the start sees them. A local key is
// the master_key_id its file records; a kmip key is its key_uid at its
// endpoint, since the server names the key. With allowMissing a local file that
// does not exist has no ID yet, so its path stands for it: two roles at one
// path, or a role that also lists its path as retired, would be one key once
// the file is created.
func (b *Bootstrap) validateKeys(allowMissing bool, rep *report) {
	protocol, protocolOK := b.roleKeyID("protocol", b.Keys.Protocol, allowMissing, rep)
	storage, storageOK := b.roleKeyID("storage", b.Keys.Storage, allowMissing, rep)

	if protocolOK && storageOK && protocol == storage {
		rep.add(b.whereOf(), "keys.storage.kind", "names the same key as keys.protocol")
	}
}

// roleKeyID returns one role's key as its kind and ID, false when the
// role's key is refused.
func (b *Bootstrap) roleKeyID(
	role string,
	k WrappingKey,
	allowMissing bool,
	rep *report,
) (string, bool) {
	where := b.whereOf()
	key := "keys." + role + "."

	switch k.Kind {
	case keyprovider.KindLocal:
		key += "local."

		if k.Local.File == "" {
			rep.add(where, key+"file", "required with local")

			return "", false
		}

		path, missing := filepath.Clean(k.Local.File), false

		if allowMissing {
			_, err := os.Lstat(path)
			missing = errors.Is(err, fs.ErrNotExist)
		}

		id := "missing\x00" + path

		if !missing {
			raw, rule := readKeyFile(k.Local.File)
			if rule != "" {
				rep.add(where, key+"file", rule)

				return "", false
			}

			var err error
			if id, err = keyfile.MasterKeyID(raw); err != nil {
				rep.add(where, key+"file", "the key file is corrupt")

				return "", false
			}
		}

		// A retired file that cannot be read only loses its blocks at the
		// start, which warns and goes on, so it passes here too.
		var retired []string

		for _, f := range k.Local.RetiredFiles {
			if missing && filepath.Clean(f) == path {
				retired = append(retired, id)

				continue
			}

			if raw, rule := readKeyFile(f); rule == "" {
				if id, err := keyfile.MasterKeyID(raw); err == nil {
					retired = append(retired, id)
				}
			}
		}

		if !retiredApart(where, key+"retired_files", id, retired, rep) {
			return "", false
		}

		return string(k.Kind) + "\x00" + id, true
	case keyprovider.KindKMIP:
		key += "kmip."

		if !kmipFiles(where, key, k, rep) {
			return "", false
		}

		uids := k.KMIP.RetiredKeyUIDs
		if !retiredApart(where, key+"retired_key_uids", k.KMIP.KeyUID, uids, rep) {
			return "", false
		}

		return string(k.Kind) + "\x00" + k.KMIP.Endpoint + "\x00" + k.KMIP.KeyUID, true
	case "":
		rep.add(where, key+"kind", "required")

		return "", false
	default:
		rep.add(where, key+"kind", "must be local or kmip")

		return "", false
	}
}

// kmipFiles refuses a kmip key with a field the start needs left empty, a
// named file that cannot be read, or a certificate pair and server CA that
// make no TLS configuration; it reports whether the key passed.
func kmipFiles(where, key string, k WrappingKey, rep *report) bool {
	ok := true

	for _, f := range []struct{ name, value string }{
		{"endpoint", k.KMIP.Endpoint},
		{"key_uid", k.KMIP.KeyUID},
		{"client_cert", k.KMIP.ClientCert},
		{"client_key", k.KMIP.ClientKey},
		{"server_ca", k.KMIP.ServerCA},
	} {
		if f.value == "" {
			rep.add(where, key+f.name, "required with kmip")

			ok = false
		}
	}

	if !ok {
		return false
	}

	var files [3][]byte

	for i, f := range []struct{ name, path string }{
		{"client_cert", k.KMIP.ClientCert},
		{"client_key", k.KMIP.ClientKey},
		{"server_ca", k.KMIP.ServerCA},
	} {
		raw, rule := readKeyFile(f.path)
		if rule != "" {
			rep.add(where, key+f.name, rule)

			ok = false
		}

		files[i] = raw
	}

	if !ok {
		return false
	}

	if _, err := kmip.TLSConfig(files[0], files[1], files[2]); err != nil {
		rep.add(where, strings.TrimSuffix(key, "."),
			"client_cert, client_key and server_ca make no TLS configuration")

		return false
	}

	return true
}

// retiredApart refuses retired IDs that hold the current one or one another,
// as the start does: two keys under one ID leave which one opens a block to
// chance. It reports whether they passed.
func retiredApart(where, key, current string, retired []string, rep *report) bool {
	seen := map[string]bool{current: true}

	for _, id := range retired {
		if seen[id] {
			if id == current {
				rep.add(where, key, "holds the current key")
			} else {
				rep.add(where, key, "holds one key twice")
			}

			return false
		}

		seen[id] = true
	}

	return true
}

// readKeyFile reads at most keyFileLimit bytes of the file at path. When it
// cannot, it returns a fixed phrase, with the system's cause after it, never
// the path.
func readKeyFile(path string) ([]byte, string) {
	// Opened without blocking, a FIFO answers the open instead of holding it
	// until a writer comes, and is then refused as no regular file.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, unreadable(err)
	}

	// The file is only read, so its close has nothing to report.
	defer func() {
		_ = f.Close()
	}()

	info, err := f.Stat()
	if err != nil {
		return nil, unreadable(err)
	}

	if !info.Mode().IsRegular() {
		return nil, "is not a regular file"
	}

	raw, err := io.ReadAll(io.LimitReader(f, keyFileLimit))
	if err != nil {
		return nil, unreadable(err)
	}

	return raw, ""
}

// unreadable names why a key file could not be read by the system's error
// number alone: the error's own text holds the path.
func unreadable(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return "cannot be read: " + errno.Error()
	}

	return "cannot be read"
}

// validateDirs refuses the two directories when another user could replace
// what sits in them: the state directory a symlink, owned by neither the
// node's user nor root, or writable by others; the runtime directory a
// symlink or not owned by the node's user or writable by group or others
// (RFC 13 Appendix C: whoever can write it can unlink dfs.sock and bind its
// own), and either one a path that is not absolute. A directory that is
// missing passes, nothing is created here.
func (b *Bootstrap) validateDirs(d resolvedDirs, node uint32, rep *report) {
	switch {
	case d.stateRefused:
		rep.add(whereEnvironment, d.stateVar, "must be an absolute path")

		return
	case d.stateTemp:
		rep.add(whereEnvironment, d.stateVar, "is not set")

		return
	}

	state := dirFacts(d.state)

	for _, rule := range refuseDir(state, node) {
		rep.add(whereEnvironment, d.stateVar, rule)
	}

	// A state directory the host cannot read, or that is no directory, has
	// no runtime directory under it to read either.
	if state.readErr != nil || state.notDir {
		return
	}

	if d.runtimeRefused {
		rep.add(whereEnvironment, d.runtimeVar, "must be an absolute path")

		return
	}

	for _, rule := range refuseRuntime(dirFacts(d.runtime), node) {
		rep.add(whereEnvironment, d.runtimeVar, rule)
	}
}

// dirState is what the host reports of one directory.
type dirState struct {
	exists  bool
	symlink bool

	// notDir is set for a path that exists and is neither a directory nor
	// a symlink, a regular file for one.
	notDir bool
	mode   fs.FileMode

	// readErr is why the host could not report on the path, other than
	// the path being absent.
	readErr error

	// owner is the owner's user id, ownerSet false where the platform
	// records none and the owner check stays off.
	owner    uint32
	ownerSet bool
}

// dirFacts reads one path without following a symlink. Only a path that is
// absent is read as missing; any other error is kept, and refused.
func dirFacts(path string) dirState {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return dirState{}
	case err != nil:
		return dirState{readErr: err}
	}

	f := dirState{
		exists:  true,
		symlink: fi.Mode()&fs.ModeSymlink != 0,
		notDir:  !fi.IsDir() && fi.Mode()&fs.ModeSymlink == 0,
		mode:    fi.Mode().Perm(),
	}

	f.owner, f.ownerSet = dirOwner(fi)

	return f
}

// refuseDir names the refusals of a state directory: a symlink, a world
// write bit, an owner that is neither the node's user nor root. A missing
// directory names nothing, and where the platform records no owner its mode
// bits are not read either: Go reports every directory there as 0777.
func refuseDir(f dirState, node uint32) []string {
	switch {
	case f.readErr != nil:
		return []string{readRule(f.readErr)}
	case !f.exists:
		return nil
	case f.symlink:
		return []string{"is a symlink"}
	case f.notDir:
		return []string{"is not a directory"}
	}

	var rules []string

	if f.ownerSet && f.mode&0o002 != 0 {
		rules = append(rules, "is writable by others")
	}

	if f.ownerSet && f.owner != 0 && f.owner != node {
		rules = append(rules, "is owned by another user")
	}

	return rules
}

// refuseRuntime names the refusals of a runtime directory, checked harder
// than the state one since the socket in it has to be trusted: a symlink, a
// path that is not a directory, an owner that is not the node's user (root
// is not let in), a write bit of group or others. A missing directory names
// nothing, and where the platform records no owner its mode bits are not
// read, as in refuseDir.
func refuseRuntime(f dirState, node uint32) []string {
	switch {
	case f.readErr != nil:
		return []string{readRule(f.readErr)}
	case !f.exists:
		return nil
	case f.symlink:
		return []string{"is a symlink"}
	case f.notDir:
		return []string{"is not a directory"}
	}

	var rules []string

	if f.ownerSet && f.owner != node {
		rules = append(rules, "is owned by another user")
	}

	if f.ownerSet && f.mode&0o022 != 0 {
		rules = append(rules, "is writable by group or others")
	}

	return rules
}

// readRule names why a path could not be read with a fixed phrase, so the
// host's own error text, which holds the path, never reaches a report.
func readRule(err error) string {
	if errors.Is(err, fs.ErrPermission) {
		return "is not readable"
	}

	return "cannot be read"
}
