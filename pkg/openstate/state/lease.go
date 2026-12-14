package state

import "time"

const (
	// DefaultLease is the client lease a node arms until its open_state.lease
	// setting says otherwise, and every period derived from it.
	//
	// decision: 90 s, long enough that a client is not expired across a brief
	// network or suspend gap, short enough that a failover's grace stays near a
	// minute and a half. It is not measured. Change the default if failover
	// time or clients expired by survivable gaps say so; a deployment, or a
	// conformance run that waits out leases, sets the node setting.
	DefaultLease = 90 * time.Second

	// MinLease and MaxLease bound the lease a node may be set to.
	//
	// decision: the floor is 10 s, knfsd's own (nfsd's nfsv4leasetime), as
	// NFSv4 reports the lease in whole seconds and a client renews at about
	// two thirds of it: below 10 s a renewal round trip and the renewal
	// interval, a ninth of the lease, leave a client one stalled second from
	// expiry. The ceiling is an hour, knfsd's too: longer keeps a dead
	// client's locks, and a failover's grace, past what any client waits.
	// Lower the floor only if a test needs leases shorter than 10 s and shows
	// clients renewing reliably there.
	MinLease = 10 * time.Second
	MaxLease = time.Hour
)
