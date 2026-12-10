package apiv1

import (
	"encoding/json"
	"fmt"
	"log/slog"
)

// Store is one remote store as a resource: its settings at its own scope,
// and its credential's reference.
type Store = Resource[StoreSpec, struct{}]

// StoreCredential is a remote store's credential: its value, base64 of a
// JSON object of access_key_id and secret_access_key, which only a create or
// a patch takes and no answer ever carries, and its secret's reference and
// current version, which every read answers and the value never joins.
type StoreCredential struct {
	Ref     string `json:"ref,omitempty"`
	Version uint64 `json:"version,omitempty"`
	Value   []byte `json:"value,omitempty"`
}

// StoreSpec is what an operator declares of a remote store: its settings,
// by key, as JSON, and its credential, which a create states by value and
// every later call sets by its own route; each answer holds the credential
// as its reference and version, never its value.
type StoreSpec struct {
	Settings   map[string]json.RawMessage `json:"settings"`
	Credential *StoreCredential           `json:"credential,omitempty"`
}

// VerifyEscrowRequest is POST /stores/{id}:verify-escrow's body: Copy, an
// off-host copy of the store's key file, base64, which the node checks and
// never keeps or answers.
type VerifyEscrowRequest struct {
	Copy []byte `json:"copy"`
}

// VerifyEscrow is POST /stores/{id}:verify-escrow's answer: the store's
// passed escrow checks.
type VerifyEscrow struct {
	Escrowed []EscrowPass `json:"escrowed"`
}

// EscrowPass is one passed escrow check of a store's key-file master key:
// the key's ID, as its key file records it, and its fingerprint, in hex.
type EscrowPass struct {
	MasterKeyID string `json:"master_key_id"`
	Fingerprint string `json:"fingerprint"`
}

func (VerifyEscrowRequest) LogValue() slog.Value { return redacted }

func (v VerifyEscrowRequest) Format(f fmt.State, _ rune) { show(f, v.LogValue()) }
