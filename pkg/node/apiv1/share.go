package apiv1

// Share is one share as a resource.
type Share = Resource[ShareSpec, ShareStatus]

// ShareSpec is what an operator declares of a share: the name an SMB client
// tree-connects to, its path in the NFS namespace, the ID of the namespace
// its content is counted in, which only a re-home changes, and its case
// sensitivity, sensitive or insensitive, bound when the share is created and
// sensitive when the create leaves it empty.
type ShareSpec struct {
	Name            string `json:"name"`
	Path            string `json:"path"`
	Namespace       string `json:"namespace"`
	CaseSensitivity string `json:"case_sensitivity"`
}

// ShareStatus is what the system records of a share: its state, enabled,
// quiesced, removing or retired; on how many nodes it is applied; how many
// of the nodes reporting a status refused it; and the namespaces its content
// is counted in, one outside a re-home and two during one. A write's answer,
// made before any node can have applied the share, carries only the state.
type ShareStatus struct {
	State      string           `json:"state"`
	Applied    *Applied         `json:"applied,omitempty"`
	Refused    int              `json:"refused,omitempty"`
	Namespaces []ShareNamespace `json:"namespaces,omitempty"`
}

// ShareNamespace is one namespace a share's content is counted in, by ID,
// and the generation the share counts it under.
type ShareNamespace struct {
	Namespace  string `json:"namespace"`
	Generation uint32 `json:"generation"`
}

// NewShare is the body that creates a share: its spec, its export policy
// and, optionally, its root directory's owner, group and mode.
type NewShare struct {
	Spec         ShareSpec        `json:"spec"`
	ExportPolicy ExportPolicySpec `json:"export_policy"`
	Root         *ShareRoot       `json:"root,omitempty"`
}

// ShareRoot is a new share's root directory as its create states it, each
// field optional: the ID of the user that owns it and of its group, nobody
// when absent, and its mode in octal, setuid, setgid and sticky included,
// 0755 when absent. They are written with the root, in the share's create;
// after it, the root's owner, group and mode change by a chown or chmod
// through a protocol, like any file's.
type ShareRoot struct {
	Owner string `json:"owner,omitempty"`
	Group string `json:"group,omitempty"`
	Mode  string `json:"mode,omitempty"`
}
