// A seed of the adapters' import check, read and never built: a lock
// service's handler test looks a name up through the service it sets up.
package nlm

func setup(svc service) { svc.Lookup() }
