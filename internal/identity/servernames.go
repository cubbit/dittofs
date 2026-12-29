package identity

import (
	"context"
	"fmt"
	"strings"

	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// ServerNames is the names an NTLM CHALLENGE carries, the settings' and the
// directory's from the State in force (RFC 22 §4.1). Its Computer is
// identity.netbios_name, which a join writes as the machine account's name, so
// a response passed through names the computer the secure channel is set up as,
// which a controller may require (RFC 18 §3.5). Kerberos is whether an SMB
// client's ticket can be checked. ErrUnavailable before the first Apply and
// after Stop.
//
// Joined needs what pass-through needs, a machine account and an Active
// Directory record: a client that echoes any other domain would be refused.
func (s *Server) ServerNames(context.Context) (identity.ServerNames, error) {
	st := s.state.Load()
	if st == nil {
		return identity.ServerNames{}, fmt.Errorf("%w: no State applied", vfserr.ErrUnavailable)
	}
	name := st.Settings.NetBIOSName
	host, err := s.deps.Hostname()
	host = strings.TrimRight(host, ".")
	// "(none)" is what Linux reports before a name is set.
	if err != nil || host == "" || host == "(none)" || strings.Contains("."+host, "..") {
		host = strings.ToLower(name)
	}
	_, domain, _ := strings.Cut(host, ".")
	n := identity.ServerNames{Computer: name, Domain: name, DNSComputer: host, DNSDomain: domain, Kerberos: st.holdsKeysOf(identity.ServiceCIFS)}
	if d := st.Directory; st.Join.Joined && d != nil && d.IsAD() {
		n.Domain, n.DNSDomain, n.Joined = d.NetBIOSDomain, strings.ToLower(d.Realm), true
	}
	return n, nil
}
