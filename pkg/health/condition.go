package health

import (
	"fmt"
	"time"
)

// Scope is the kind of thing a condition is about.
type Scope uint8

// The scopes, in RFC 25's order.
const (
	ScopeStore        Scope = iota + 1 // a remote store
	ScopeNamespace                     // a namespace
	ScopeJournal                       // a journal device: ID its identity, Name its directory
	ScopeShare                         // a share: ID its identity
	ScopeNode                          // this node: ID its identity
	ScopeInstallation                  // the installation
)

// String is the scope's name, as RFC 25 spells it; a scope it does not
// define reads as its number.
func (s Scope) String() string {
	switch s {
	case ScopeStore:
		return "store"
	case ScopeNamespace:
		return "namespace"
	case ScopeJournal:
		return "journal"
	case ScopeShare:
		return "share"
	case ScopeNode:
		return "node"
	case ScopeInstallation:
		return "installation"
	}
	return fmt.Sprintf("scope(%d)", s)
}

// Subject is what a condition is about.
type Subject struct {
	Scope    Scope
	ID, Name string
}

// Condition is one health condition a component raises. It is derived, never
// latched: a condition its source no longer returns is cleared. A source may
// still remember when it first raised one, carried in Since, so a condition
// that clears and comes back soon keeps its first raise.
type Condition struct {
	Name    string // as RFC 25's condition table spells it
	Subject Subject
	Cause   error  // the error or reason that raised it
	Detail  string // a constant message and the figures that matter
	// Since is when the condition was first raised, for a source that keeps
	// it; zero for one that does not.
	Since time.Time
}

// Source is what a component implements to publish its conditions: it
// appends the conditions it holds now to dst and returns the result. The
// monitor's evaluator removes a source by identity, so an implementation is a
// pointer: a value of an uncomparable type, such as a struct holding a func,
// panics there.
type Source interface {
	Conditions(dst []Condition) []Condition
}
