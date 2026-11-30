package health

import "fmt"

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

// scopeNames is each scope's name, as RFC 25 spells it.
var scopeNames = [...]string{ScopeStore: "store", ScopeNamespace: "namespace", ScopeJournal: "journal",
	ScopeShare: "share", ScopeNode: "node", ScopeInstallation: "installation"}

// String is the scope's name, as RFC 25 spells it; a scope it does not
// define reads as its number.
func (s Scope) String() string {
	if int(s) < len(scopeNames) && scopeNames[s] != "" {
		return scopeNames[s]
	}
	return fmt.Sprintf("scope(%d)", s)
}

// Subject is what a condition is about.
type Subject struct {
	Scope    Scope
	ID, Name string
}

// Condition is one health condition a component raises. It is derived, never
// latched: a condition its source no longer returns is cleared.
type Condition struct {
	Name    string // as RFC 25's condition table spells it
	Subject Subject
	Cause   error  // the error or reason that raised it
	Detail  string // a constant message and the figures that matter
}

// Source is what a component implements to publish its conditions: it
// appends the conditions it holds now to dst and returns the result. The
// monitor's evaluator removes a source by identity, so an implementation is a
// pointer: a value of an uncomparable type, such as a struct holding a func,
// panics there.
type Source interface {
	Conditions(dst []Condition) []Condition
}
