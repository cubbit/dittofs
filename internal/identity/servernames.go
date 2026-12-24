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
// which a controller may require (RFC 18 §3.5). ErrUnavailable before the first
// Apply and after Stop.
//
// Joined is the condition pass-through runs under: a directory alone, with no
// machine account in it, is not a domain the server belongs to.
func (s *Server) ServerNames(context.Context) (identity.ServerNames, error) {
	st := s.state.Load()
	if st == nil {
		return identity.ServerNames{}, fmt.Errorf("%w: no State applied", vfserr.ErrUnavailable)
	}
	name := st.Settings.NetBIOSName
	host, err := s.deps.Hostname()
	if err != nil || host == "" {
		host = strings.ToLower(name)
	}
	_, domain, _ := strings.Cut(host, ".")
	n := identity.ServerNames{Computer: name, Domain: name, DNSComputer: host, DNSDomain: domain}
	if st.Join.Joined && st.Directory != nil {
		n.Domain, n.DNSDomain, n.Joined = st.Directory.NetBIOSDomain, strings.ToLower(st.Directory.Realm), true
	}
	return n, nil
}
