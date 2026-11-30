// Package arch holds the node's architecture checks. They start go list, so
// they run in their own test binary: a forked child keeps the parent's open
// files until it execs, Badger's directory lock among them, which breaks the
// node's tests that close and reopen a store.
package arch

// The checks name internal/node's files and the module's through these
// paths rather than from a working directory changed before the test log
// starts, so go test's cache sees every file the test opens; what only a go
// list child reads stays outside it.
const (
	node       = ".."
	moduleRoot = "../../.."
)
