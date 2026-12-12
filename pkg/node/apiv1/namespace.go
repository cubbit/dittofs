package apiv1

import "encoding/json"

// Namespace is one namespace as a resource.
type Namespace = Resource[NamespaceSpec, NamespaceStatus]

// NamespaceSpec is what an operator declares of a namespace: the ID of the
// remote store it is created on, and its settings, by key, as JSON, the
// bound ones fixed at its creation.
type NamespaceSpec struct {
	Store    string                     `json:"store"`
	Settings map[string]json.RawMessage `json:"settings"`
}

// NamespaceStatus is what the system records of a namespace: its current
// data key, absent for a namespace that does not encrypt, or whose keys the
// node made none of.
type NamespaceStatus struct {
	DataKey *KeyID `json:"data_key,omitempty"`
}

// KeyID names a key by its ID and fingerprint, each hex, and never holds a
// byte of the key.
type KeyID struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
}
