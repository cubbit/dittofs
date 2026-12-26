package apiv1

// ExportPolicy is a share's export policy as a resource: its ID is the
// share's, its generation the policy's version.
type ExportPolicy = Resource[ExportPolicySpec, struct{}]

// ExportPolicySpec is a share's admission and identity-mapping rule: the
// flavours SECINFO answers, in preference order, which admit nobody; the
// proof every caller must give, none, claimed, secret or ticket, none when
// empty; the protection its messages need, none, integrity or privacy, none
// when empty; whether every caller is held to read-only; the client rules,
// the first match deciding and none matching refusing, which a write must
// state, an empty list admitting every client and an absent or null one
// refused; whose identity is squashed, none, root or all, root when empty;
// the share's SMB flags; and whether a claimed caller's gids are replaced by
// the groups the store and directory hold for its uid's principal, off by
// default.
type ExportPolicySpec struct {
	Flavors       []string     `json:"flavors"`
	MinProof      string       `json:"min_proof"`
	MinProtection string       `json:"min_protection"`
	ReadOnly      bool         `json:"read_only"`
	Clients       []ClientRule `json:"clients"`
	Squash        string       `json:"squash"`
	SMB           SMBShare     `json:"smb"`
	ManageGIDs    bool         `json:"manage_gids"`
}

// ClientRule admits clients by a CIDR or by a netgroup, exactly one of them,
// with an access of none, read or read-write, never wider than the grant.
type ClientRule struct {
	CIDR     string `json:"cidr,omitempty"`
	Netgroup string `json:"netgroup,omitempty"`
	Access   string `json:"access"`
}

// SMBShare is a share's SMB flags: whether every message is sealed, whether
// share enumeration leaves it out, whether its handles are continuously
// available, whether a guest session may connect to it, which a share that
// encrypts never lets one do, and whether its directory listings leave out
// the entries the caller cannot read. Each is off by default. The last two are
// left out while off: a provisioning file is known by the hash of this form, so
// one that names neither keeps the hash an earlier build recorded for it.
type SMBShare struct {
	Encrypt                bool `json:"encrypt"`
	Hidden                 bool `json:"hidden"`
	ContinuouslyAvailable  bool `json:"continuously_available"`
	Guest                  bool `json:"guest,omitempty"`
	AccessBasedEnumeration bool `json:"access_based_enumeration,omitempty"`
}
