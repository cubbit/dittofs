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

// VerifyEscrow is POST /stores/{id}:verify-escrow's body: Copy, an
// off-host copy of the store's key file, base64, which the node checks and
// never keeps or answers.
type VerifyEscrow struct {
	Copy []byte `json:"copy"`
}

// EscrowPasses is POST /stores/{id}:verify-escrow's answer: the store's
// passed escrow checks, and CurrentEscrowed, whether one is of the store's
// current master key, the key file's, which an encrypting namespace's
// create needs. A pass of a retired or next key alone leaves it false.
type EscrowPasses struct {
	Escrowed        []EscrowPass `json:"escrowed"`
	CurrentEscrowed bool         `json:"current_escrowed"`
}

// The key an escrow pass is of, as verify-escrow answers it.
const (
	// EscrowKeyCurrent is the store's key file's master key.
	EscrowKeyCurrent = "current"
	// EscrowKeyRetired is a file in remote.materials.retired_files: a key
	// a rotation retired, or the next key, listed before the rotation that
	// makes it current. The stored row does not tell the two apart.
	EscrowKeyRetired = "retired"
	// EscrowKeyNotHeld is a key no file of the store holds any longer.
	EscrowKeyNotHeld = "not_held"
)

// EscrowPass is one passed escrow check of a store's key-file master key:
// the key's ID, as its key file records it, and its fingerprint, in hex.
type EscrowPass struct {
	MasterKeyID string `json:"master_key_id"`
	Fingerprint string `json:"fingerprint"`
	// Key is which of the store's key files holds the master key, an
	// EscrowKey value; verify-escrow's answer always sets it.
	Key string `json:"key,omitempty"`
}

func (VerifyEscrow) LogValue() slog.Value { return redacted }

func (v VerifyEscrow) Format(f fmt.State, _ rune) { show(f, v.LogValue()) }
