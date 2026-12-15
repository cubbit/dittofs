// A seed of the adapters' import check, read and never built: a lock
// service's handler looks a name up, which a HostCall call does past the
// share's minimums.
package nsm

type service interface{ Lookup() }

func lookup(svc service) { svc.Lookup() }
