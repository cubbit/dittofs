package protocol

import (
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// Has reports whether c is one of the connections the back channel is bound to.
func (b *BackChannel) Has(c *core.Conn) bool {
	b.mu.Lock()

	defer b.mu.Unlock()

	return slices.ContainsFunc(b.conns, isConn(c))
}

// Reset replaces how the client is called: the program and the credential it
// asked to be called under, which the connections bound are left as they were.
func (b *BackChannel) Reset(prog, flavour uint32, cred []byte) {
	b.mu.Lock()

	defer b.mu.Unlock()

	b.Program, b.Flavour, b.Cred = prog, flavour, cred
}
