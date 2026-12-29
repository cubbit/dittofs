package identity_test

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/identity/directory"
	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/secrets"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// ServerNames answers RFC 22 §4.1's table from the State in force and the
// host's name as it is now: the directory's names only when joined to it, and
// the computer's own where the host has none to give. It says Kerberos while a
// key is held for a cifs name, imported or the machine account's, and no other
// service's key will do. Each case is applied over the one before, so a name or
// a key kept from an earlier call fails the next. Before any State, and after
// Stop, it answers ErrUnavailable and no name.
func TestServerNames(t *testing.T) {
	var host string
	var hostErr error
	s, err := identity.New(identity.Deps{Store: newStore(t), Clock: sim.NewTestClock(mt0),
		Hostname: func() (string, error) { return host, hostErr }})
	if err != nil {
		t.Fatal(err)
	}
	refused := func(when string) {
		t.Helper()
		if got, err := s.ServerNames(t.Context()); !errors.Is(err, vfserr.ErrUnavailable) || got != (pid.ServerNames{}) {
			t.Errorf("ServerNames %s = %+v, %v; want ErrUnavailable and no name", when, got, err)
		}
	}
	refused("before Apply")
	corp := &directory.Record{Schema: directory.SchemaAD, Address: "ldaps://dc1.corp.example", Realm: "CORP.EXAMPLE", NetBIOSDomain: "CORP"}
	rfc2307 := *corp
	rfc2307.Schema = directory.SchemaRFC2307
	password := []secrets.Version{ver(1, 1, "machine password", false)}
	for _, tc := range []struct {
		name    string
		netbios string
		host    string
		hostErr error
		dir     *directory.Record
		joined  bool
		keytab  string   // a service name to import a key for
		account []string // the machine account's service names
		machine []secrets.Version
		want    pid.ServerNames
	}{
		{name: "no directory", netbios: "NAS", host: "nas01.lab.example",
			want: pid.ServerNames{Computer: "NAS", Domain: "NAS", DNSComputer: "nas01.lab.example", DNSDomain: "lab.example"}},
		{name: "joined", netbios: "NAS", host: "nas01.lab.example", dir: corp, joined: true,
			want: pid.ServerNames{Computer: "NAS", Domain: "CORP", DNSComputer: "nas01.lab.example", DNSDomain: "corp.example", Joined: true}},
		{name: "another NetBIOS name", netbios: "FILER-2", host: "nas01.lab.example", dir: corp, joined: true,
			want: pid.ServerNames{Computer: "FILER-2", Domain: "CORP", DNSComputer: "nas01.lab.example", DNSDomain: "corp.example", Joined: true}},
		{name: "a directory it left", netbios: "FILER-2", host: "nas01.lab.example", dir: corp,
			want: pid.ServerNames{Computer: "FILER-2", Domain: "FILER-2", DNSComputer: "nas01.lab.example", DNSDomain: "lab.example"}},
		{name: "joined, the directory's schema changed since", netbios: "FILER-2", host: "nas01.lab.example", dir: &rfc2307, joined: true,
			want: pid.ServerNames{Computer: "FILER-2", Domain: "FILER-2", DNSComputer: "nas01.lab.example", DNSDomain: "lab.example"}},
		{name: "joined, the directory's record removed since", netbios: "FILER-2", host: "nas01.lab.example", joined: true,
			want: pid.ServerNames{Computer: "FILER-2", Domain: "FILER-2", DNSComputer: "nas01.lab.example", DNSDomain: "lab.example"}},
		{name: "a host name written with the root's dot", netbios: "FILER-2", host: "nas01.lab.example.",
			want: pid.ServerNames{Computer: "FILER-2", Domain: "FILER-2", DNSComputer: "nas01.lab.example", DNSDomain: "lab.example"}},
		{name: "a host name written with two dots after it", netbios: "FILER-2", host: "nas01.lab.example..",
			want: pid.ServerNames{Computer: "FILER-2", Domain: "FILER-2", DNSComputer: "nas01.lab.example", DNSDomain: "lab.example"}},
		{name: "a host name of a dot alone", netbios: "FILER-2", host: ".",
			want: pid.ServerNames{Computer: "FILER-2", Domain: "FILER-2", DNSComputer: "filer-2"}},
		{name: "a host name with an empty label", netbios: "FILER-2", host: "nas..lab",
			want: pid.ServerNames{Computer: "FILER-2", Domain: "FILER-2", DNSComputer: "filer-2"}},
		{name: "a host name Linux reports for none", netbios: "FILER-2", host: "(none)",
			want: pid.ServerNames{Computer: "FILER-2", Domain: "FILER-2", DNSComputer: "filer-2"}},
		{name: "a host renamed to a name with no domain", netbios: "FILER-2", host: "filer", dir: corp,
			want: pid.ServerNames{Computer: "FILER-2", Domain: "FILER-2", DNSComputer: "filer"}},
		{name: "a host with no name", netbios: "FILER-2",
			want: pid.ServerNames{Computer: "FILER-2", Domain: "FILER-2", DNSComputer: "filer-2"}},
		{name: "a host whose name cannot be read, joined", netbios: "FILER-2", host: "stale.lab.example", hostErr: errors.New("no name"), dir: corp, joined: true,
			want: pid.ServerNames{Computer: "FILER-2", Domain: "CORP", DNSComputer: "filer-2", DNSDomain: "corp.example", Joined: true}},
		{name: "an imported key", netbios: "NAS", host: "nas", keytab: "CIFS/nas.corp.example",
			want: pid.ServerNames{Computer: "NAS", Domain: "NAS", DNSComputer: "nas", Kerberos: true}},
		{name: "an imported key of another service", netbios: "NAS", host: "nas", keytab: "nfs/nas.corp.example",
			want: pid.ServerNames{Computer: "NAS", Domain: "NAS", DNSComputer: "nas"}},
		{name: "joined, the account's key", netbios: "NAS", host: "nas", dir: corp, joined: true, account: []string{"host/nas.corp.example", "CIFS/nas.corp.example"}, machine: password,
			want: pid.ServerNames{Computer: "NAS", Domain: "CORP", DNSComputer: "nas", DNSDomain: "corp.example", Joined: true, Kerberos: true}},
		{name: "joined, the account with no cifs name", netbios: "NAS", host: "nas", dir: corp, joined: true, account: []string{"host/nas.corp.example"}, machine: password,
			want: pid.ServerNames{Computer: "NAS", Domain: "CORP", DNSComputer: "nas", DNSDomain: "corp.example", Joined: true}},
		{name: "joined, the account's password not held", netbios: "NAS", host: "nas", dir: corp, joined: true, account: []string{"CIFS/nas.corp.example"},
			want: pid.ServerNames{Computer: "NAS", Domain: "CORP", DNSComputer: "nas", DNSDomain: "corp.example", Joined: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, hostErr = tc.host, tc.hostErr
			st := state(1)
			st.Settings.NetBIOSName, st.Directory = tc.netbios, tc.dir
			st.Join, st.Machine = entity.MachineJoin{Joined: tc.joined, Account: "NAS$", Names: tc.account}, tc.machine
			if tc.keytab != "" {
				st.Keytab = []secrets.Version{{Number: 1, Value: identitytest.NewRealm("CORP.EXAMPLE", tc.keytab).Keytab()}}
			}
			if err := s.Apply(st); err != nil {
				t.Fatal(err)
			}
			if got, err := s.ServerNames(t.Context()); err != nil || got != tc.want {
				t.Errorf("ServerNames = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
	if err := s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	refused("after Stop")
}
