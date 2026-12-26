// Package settings holds the adapters' settings shapes: what every adapter
// reads, and what only NFS or only SMB reads. It is a leaf, importing only the
// standard library, so the node, the control plane and every adapter can take
// it.
//
// Every field's json tag names its key under adapters.<protocol>. The defaults
// are DefaultNFS and DefaultSMB: the loader decodes a record over them, so an
// omitted field keeps its default, and Validate refuses a zero value where one
// is required, never filling it.
//
// decision: every adapter setting is live but Port, the one field whose class
// tag is restart, every other's live, so no two shapes are compared. The node
// applies a changed Port by building a new adapter and never hands it to
// Reconfigure, which refuses one with a sentinel error and a one-field
// comparison.
//
// decision: Port defaults to 12049 for NFS and 12445 for SMB, not the
// well-known 2049 and 445, so dfs serves without root and the guides and test
// fixtures that mount on those ports keep working. An operator who wants the
// well-known port sets it. Withdraw it if dfs comes to run privileged by
// default.
package settings

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Adapter is what every adapter reads; core reads only this.
type Adapter struct {
	// Addrs are the addresses each listener binds, supplied by the node from
	// the host's bootstrap and the addresses it took over, never from the
	// settings record.
	//
	// decision: Addrs is live, though a host's listen addresses are
	// restart-only in its bootstrap file: a floating-address takeover must add
	// an address to a serving adapter, and a restart would drop every
	// connection on the others. The node, not the operator, changes Addrs
	// while serving. Withdraw it if a bind on a live adapter is found to
	// disturb the connections already accepted.
	Addrs []netip.Addr `json:"-"`

	// Port is what each listener that would bind the protocol's well-known
	// port binds instead, on every address; 0 lets the system pick, for tests. It
	// is restart-class: the node applies a change by building a new adapter.
	Port uint16 `json:"port" class:"restart"`

	// DrainTimeout is the longest a draining adapter waits for requests
	// already handed to the service; at least the break deadline plus the
	// request deadline, so a request held on a break can finish.
	DrainTimeout time.Duration `json:"drain_timeout"       class:"live"`
	// IdleTimeout closes a connection with no request and no held state.
	IdleTimeout time.Duration `json:"idle_timeout"        class:"live"`
	// WriteTimeout is the longest one message may wait to be written before
	// its connection is closed.
	WriteTimeout time.Duration `json:"write_timeout"       class:"live"`
	// HandshakeTimeout bounds negotiate and authenticate, from accept.
	HandshakeTimeout time.Duration `json:"handshake_timeout"   class:"live"`
	// ReadTimeout bounds the rest of a request once its first byte arrived.
	ReadTimeout time.Duration `json:"read_timeout"        class:"live"`
	// DisabledOperations are switched off by name; the pipeline answers one as
	// an operation its table lacks.
	DisabledOperations []string `json:"disabled_operations" class:"live"`
}

// Common returns the Adapter; NFS and SMB promote it.
func (a Adapter) Common() Adapter { return a }

// TLS is NFS over TLS. Any Mode but off requires CertFile and KeyFile, and
// none of the files is set while off. The version floor is TLS 1.3, fixed.
type TLS struct {
	Mode     string `json:"mode"` // "off", "opportunistic" or "require"
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
	ClientCA string `json:"client_ca"` // set: a client certificate is required and verified
}

// VersionRange is the versions an adapter serves, inclusive, as the protocol
// names them. A change applies to connections accepted afterwards; a
// connection keeps what it negotiated.
type VersionRange struct {
	Min string `json:"min"`
	Max string `json:"max"`
}

// ImplID is the nfs_impl_id4 every EXCHANGE_ID reply carries: the domain, the
// name and the date the server gives a client for its implementation (RFC
// 8881 section 18.35.3). Any caller that reaches the port can read it. A change
// applies to connections accepted afterwards.
//
// Domain and Name hold at most 1024 bytes of UTF-8 and no control character;
// an empty one is sent empty, never read as unset. A Domain is not checked as
// a DNS name.
type ImplID struct {
	Domain string   `json:"domain"`
	Name   string   `json:"name"`
	Date   ImplDate `json:"date"`
}

// ImplDate is an nfstime4 (RFC 8881 section 3.3.1): seconds since 1970, below
// zero for a date before it, and the nanoseconds, below one second, added to
// them.
type ImplDate struct {
	Seconds  int64  `json:"seconds"`
	NSeconds uint32 `json:"nseconds"`
}

// NFS is the NFS adapter's whole shape: the common part, NFS over TLS, the
// versions served and the implementation id given to clients.
type NFS struct {
	Adapter
	TLS TLS `json:"tls"      class:"live"`
	// Versions are among "3", "4.0", "4.1" and "4.2"; "3" includes its
	// auxiliary programs MOUNT, NLM and NSM.
	Versions VersionRange `json:"versions" class:"live"`
	ImplID   ImplID       `json:"impl_id"  class:"live"`
}

// SMB is the SMB adapter's whole shape: the common part, the dialect range
// and how long a request is held pending.
type SMB struct {
	Adapter
	Dialects VersionRange `json:"dialects" class:"live"` // among "2.1", "3.0", "3.0.2" and "3.1.1"
	// PendingTimeout is the longest a request refused for a transient cause
	// is held pending before it is answered.
	PendingTimeout time.Duration `json:"pending_timeout" class:"live"`
	// RecallTimeout is the longest a request held on a recall may wait; it
	// exceeds the break deadline.
	RecallTimeout time.Duration `json:"recall_timeout"  class:"live"`
}

// Settings is what Reconfigure takes, so that a protocol's own live settings
// reach it. Reconfigure refuses a Settings of the other protocol, or of any
// other type, with an error.
type Settings interface {
	Validate() error
	Common() Adapter
}

func defaultAdapter(port uint16) Adapter {
	return Adapter{
		Port:             port,
		DrainTimeout:     90 * time.Second,
		IdleTimeout:      15 * time.Minute,
		WriteTimeout:     60 * time.Second,
		HandshakeTimeout: 30 * time.Second,
		ReadTimeout:      30 * time.Second,
	}
}

// DefaultNFS is every NFS setting's default.
func DefaultNFS() NFS {
	return NFS{
		Adapter:  defaultAdapter(12049),
		TLS:      TLS{Mode: "off"},
		Versions: VersionRange{Min: "3", Max: "4.2"},
		ImplID:   ImplID{Domain: "dittofs.io", Name: "DittoFS"},
	}
}

// DefaultSMB is every SMB setting's default.
func DefaultSMB() SMB {
	return SMB{
		Adapter:        defaultAdapter(12445),
		Dialects:       VersionRange{Min: "2.1", Max: "3.1.1"},
		PendingTimeout: 10 * time.Minute,
		RecallTimeout:  60 * time.Second,
	}
}

// The drain timeout's floor: SMB's break deadline plus the request deadline.
const (
	breakDeadline   = 35 * time.Second
	requestDeadline = 30 * time.Second
)

// maxImplText is the most bytes ImplID's Domain and Name each hold, the bound
// the reply's encoder has for them. maxNSeconds is an nfstime4's most
// nanoseconds.
const (
	maxImplText = 1024
	maxNSeconds = 999_999_999
)

// tlsModes, nfsVersions and dialects are the values those fields take;
// versions and dialects in order.
var (
	tlsModes    = []string{"off", "opportunistic", "require"}
	nfsVersions = []string{"3", "4.0", "4.1", "4.2"}
	dialects    = []string{"2.1", "3.0", "3.0.2", "3.1.1"}
)

// refusals collects Validate's errors, each naming its field and rule.
type refusals []error

func (r *refusals) refuse(field, format string, args ...any) {
	*r = append(*r, fmt.Errorf("settings: %s: "+format, append([]any{field}, args...)...))
}

// Validate checks every field against its rule, shapes and ranges only,
// touching no file, and returns an error naming the field and the rule; it
// never clamps or defaults. New, Reconfigure and the control plane call it.
func (s NFS) Validate() error {
	var r refusals
	s.validate(&r)
	s.Versions.validate(&r, "Versions", nfsVersions)
	s.ImplID.validate(&r)
	t := s.TLS
	switch {
	case !slices.Contains(tlsModes, t.Mode):
		r.refuse("TLS.Mode", "%q is not one of %q", t.Mode, tlsModes)
	case t.Mode == "off":
		for _, f := range []struct{ field, v string }{
			{"TLS.CertFile", t.CertFile}, {"TLS.KeyFile", t.KeyFile}, {"TLS.ClientCA", t.ClientCA},
		} {
			if f.v != "" {
				r.refuse(f.field, "set while Mode is off")
			}
		}
	default:
		// The two live modes carry NFS over StartTLS, so each needs its
		// certificate and key (RFC 20 sections 3.6 and 5.5). Both are named,
		// never read: this shapes the setting, and the adapter loads the
		// files at New and at a Reconfigure, refusing a pair it cannot load.
		if t.CertFile == "" {
			r.refuse("TLS.CertFile", "required when Mode is %q", t.Mode)
		}
		if t.KeyFile == "" {
			r.refuse("TLS.KeyFile", "required when Mode is %q", t.Mode)
		}
	}
	return errors.Join(r...)
}

// Validate checks every field against its rule and returns an error naming
// the field and the rule; it never clamps or defaults. That PendingTimeout
// exceeds the migration freeze timeout plus the break deadline is a rule
// across components, which the control plane checks: Validate sees no
// migration setting.
func (s SMB) Validate() error {
	var r refusals
	s.validate(&r)
	s.Dialects.validate(&r, "Dialects", dialects)
	if s.PendingTimeout <= 0 {
		r.refuse("PendingTimeout", "%s is not positive", s.PendingTimeout)
	}
	if s.RecallTimeout <= breakDeadline {
		r.refuse("RecallTimeout", "%s does not exceed the break deadline (%s)", s.RecallTimeout, breakDeadline)
	}
	return errors.Join(r...)
}

// validate refuses a Domain or Name past maxImplText, not UTF-8 or holding a
// control character, and a Date whose nanoseconds make a whole second. An
// error does not echo the text, which can be long or unprintable.
func (id ImplID) validate(r *refusals) {
	for _, f := range []struct {
		field, v string
	}{
		{"ImplID.Domain", id.Domain},
		{"ImplID.Name", id.Name},
	} {
		switch {
		case len(f.v) > maxImplText:
			r.refuse(f.field, "%d bytes is above %d", len(f.v), maxImplText)
		case !utf8.ValidString(f.v):
			r.refuse(f.field, "is not valid UTF-8")
		case strings.ContainsFunc(f.v, unicode.IsControl):
			// A client can print the text unescaped, where a line feed starts
			// a line of its own and a NUL cuts the text (RFC 21 section 3.3).
			r.refuse(f.field, "holds a control character")
		}
	}

	if id.Date.NSeconds > maxNSeconds {
		r.refuse("ImplID.Date.NSeconds", "%d is above %d", id.Date.NSeconds, maxNSeconds)
	}
}

// validate refuses a bound not among known, which is in order, and Min above
// Max, naming field.Min or field.Max.
func (v VersionRange) validate(r *refusals, field string, known []string) {
	lo, hi := slices.Index(known, v.Min), slices.Index(known, v.Max)
	if lo < 0 {
		r.refuse(field+".Min", "%q is not one of %q", v.Min, known)
	}
	if hi < 0 {
		r.refuse(field+".Max", "%q is not one of %q", v.Max, known)
	}
	if lo >= 0 && hi >= 0 && lo > hi {
		r.refuse(field+".Max", "%s is below %s.Min %s", v.Max, field, v.Min)
	}
}

func (a Adapter) validate(r *refusals) {
	// An IPv4-mapped IPv6 address is its IPv4 address, and an unspecified
	// address already binds every other address of its family.
	for i, addr := range a.Addrs {
		field := fmt.Sprintf("Addrs[%d]", i)
		if !addr.IsValid() {
			r.refuse(field, "not a valid address")
			continue
		}
		addr = addr.Unmap()
		for _, prev := range a.Addrs[:i] {
			prev = prev.Unmap()
			if prev == addr {
				r.refuse(field, "%s is listed twice", addr)
				break
			}
			if prev.Is4() == addr.Is4() && (prev.IsUnspecified() || addr.IsUnspecified()) {
				r.refuse(field, "%s and %s overlap: an unspecified address binds its whole family", prev, addr)
				break
			}
		}
	}
	if floor := breakDeadline + requestDeadline; a.DrainTimeout < floor {
		r.refuse("DrainTimeout", "%s is below %s, the break deadline (%s) plus the request deadline (%s)",
			a.DrainTimeout, floor, breakDeadline, requestDeadline)
	}
	for _, d := range []struct {
		field string
		d     time.Duration
	}{
		{"IdleTimeout", a.IdleTimeout},
		{"WriteTimeout", a.WriteTimeout},
		{"HandshakeTimeout", a.HandshakeTimeout},
		{"ReadTimeout", a.ReadTimeout},
	} {
		if d.d <= 0 {
			r.refuse(d.field, "%s is not positive", d.d)
		}
	}
	// The pipeline lowercases a name to match it, so two names that lowercase
	// alike name one operation; EqualFold differs from that on a few runes.
	disabled := make(map[string]bool, len(a.DisabledOperations))
	for i, op := range a.DisabledOperations {
		field := fmt.Sprintf("DisabledOperations[%d]", i)
		if op == "" {
			r.refuse(field, "empty operation name")
		} else if name := strings.ToLower(op); disabled[name] {
			r.refuse(field, "%q is listed twice", op)
		} else {
			disabled[name] = true
		}
	}
}
