package apiv1

// Resource is a resource's body, with the same parts in every resource: its
// ID, the generation its spec was last written at, the spec an operator
// declares, the status the system records, and the provisioning source that
// declares it, null for a record no provisioning file declares.
type Resource[Spec, Status any] struct {
	ID         string   `json:"id"`
	Generation uint64   `json:"generation"`
	Spec       Spec     `json:"spec"`
	Status     Status   `json:"status"`
	Managed    *Managed `json:"managed"`
}

// Managed names the provisioning file that declares a record: the file's
// source name, which the API refuses a change to the record by naming, and
// the revision of the file that last wrote it.
type Managed struct {
	Source   string `json:"source"`
	Revision uint64 `json:"revision"`
}

// Applied is on how many nodes a record is applied, of every node that
// reports a status.
type Applied struct {
	Nodes int `json:"nodes"`
	Of    int `json:"of"`
}
