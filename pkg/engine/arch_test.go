package engine

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/archtest"
)

// archTable is what the engine's production code may reach in this module,
// transitively (RFC 0 §1.2): the contracts of the metadata store, health, the
// syncer, the remote tier, the transform chain, the key provider and the
// filesystem's errors, and the work scheduler and the directory sync, which
// are libraries. The journal still holds contract and
// implementation together, so the engine reaches its implementation until its
// contract is split out; nothing else.
var archTable = []archtest.Row{
	{
		Pkg: "pkg/engine",
		Reach: []string{
			"pkg/journal",
			"pkg/journal/internal/...",
			"pkg/health",
			"pkg/metadata/entity",
			"pkg/metadata/errors",
			"pkg/syncer",
			"pkg/remote",
			"pkg/transform",
			"pkg/transform/keys",
			"pkg/vfs/vfserr",
			"pkg/workqueue",
			"internal/statfs",
			"pkg/internal/dirsync",
			"pkg/engine/offload",
			// Through the offload pipeline's carver port; the direct-import
			// rule keeps the engine's own files off the carver.
			"pkg/carver",
			"pkg/carver/internal/params",
		},
		But:  []string{"pkg/journal/internal/platform/platformtest"},
		Libs: archtest.EntityLibs("golang.org/x/sys/..."),
	},
	// The offload pipeline reaches the carver's root and its internal
	// parameters, never the carver's cut or fold (RFC 8 §2.8); the journal's
	// implementation only until its contract is split out, as the engine
	// does; and the remote tier's, the syncer's, the transform chain's and
	// the key provider's contracts, which its put ports type over. Each
	// other component's contract joins with the port that first types over
	// it.
	{
		Pkg: "pkg/engine/offload",
		Reach: []string{
			"pkg/journal",
			"pkg/journal/internal/...",
			"pkg/metadata/entity",
			"pkg/workqueue",
			"pkg/carver",
			"pkg/carver/internal/params",
			"pkg/remote",
			"pkg/syncer",
			"pkg/transform",
			"pkg/transform/keys",
			"internal/statfs", // through the journal, not offload's own
		},
		But:  []string{"pkg/journal/internal/platform/platformtest"},
		Libs: archtest.EntityLibs("golang.org/x/sys/..."),
	},
}

// kit is the engine's test kit, which composes the engine over real
// collaborators, the metadata store and open state among them, as a test may.
//
// decision: the kit is dropped from the walk's roots rather than given a row,
// since a row would have to allow every implementation it composes; its direct
// imports are held by TestImportRule's allowed map instead.
const kit = archtest.Module + "pkg/engine/enginetest"

// The engine's production code reaches, through any chain of imports and on
// every platform the walk lists, only what archTable allows.
func TestImportWalk(t *testing.T) {
	graphs, err := archtest.Walk(".", false)
	if err != nil {
		t.Fatal(err)
	}

	for i, g := range graphs {
		if !slices.Contains(g.Roots, archtest.Module+"pkg/engine") {
			t.Fatalf("the walk listed %q, not pkg/engine", g.Roots)
		}
		graphs[i].Roots = slices.DeleteFunc(g.Roots, func(r string) bool { return r == kit })
	}

	for _, v := range archtest.Check(archTable, graphs...) {
		t.Error(v)
	}

	unwalked, err := archtest.Unwalked(".", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range unwalked {
		t.Error(v)
	}
}

// The table refuses the metadata store's implementation and the health
// monitor, and the store reached through a package the engine may reach; and
// the carver's cut in the offload pipeline, beside its root and parameters.
func TestImportWalkRefusesImplementations(t *testing.T) {
	m := func(p string) string { return archtest.Module + p }
	g := archtest.Graph{
		Roots: []string{m("pkg/engine")},
		Imports: map[string][]string{
			m("pkg/engine"):    {m("pkg/workqueue"), m("pkg/metadata"), m("pkg/health/monitor")},
			m("pkg/workqueue"): {m("pkg/metadata")},
		},
	}

	want := []string{
		"pkg/engine reaches pkg/health/monitor, which row pkg/engine does not allow",
		"pkg/engine reaches pkg/metadata, which row pkg/engine does not allow",
	}
	if got := archtest.Check(archTable, g); !slices.Equal(got, want) {
		t.Errorf("violations: got %q, want %q", got, want)
	}

	off := archtest.Graph{
		Roots:   []string{m("pkg/engine/offload")},
		Imports: map[string][]string{m("pkg/engine/offload"): {m("pkg/carver"), m("pkg/carver/carve")}, m("pkg/carver"): {m("pkg/carver/internal/params")}},
	}
	want = []string{"pkg/engine/offload reaches pkg/carver/carve, which row pkg/engine/offload does not allow"}
	if got := archtest.Check(archTable, off); !slices.Equal(got, want) {
		t.Errorf("offload's violations: got %q, want %q", got, want)
	}

	// The engine may reach the carver's root through the pipeline, once the
	// pipeline's carver port imports it.
	through := archtest.Graph{
		Roots:   []string{m("pkg/engine")},
		Imports: map[string][]string{m("pkg/engine"): {m("pkg/engine/offload")}, m("pkg/engine/offload"): {m("pkg/carver")}, m("pkg/carver"): {m("pkg/carver/internal/params")}},
	}
	if got := archtest.Check(archTable, through); len(got) != 0 {
		t.Errorf("the engine reaching the carver's root through offload: violations %q, want none", got)
	}

	g.Imports[m("pkg/engine")] = []string{m("pkg/workqueue")}
	want = []string{"pkg/engine reaches pkg/metadata through pkg/workqueue, which row pkg/engine does not allow"}
	if got := archtest.Check(archTable, g); !slices.Equal(got, want) {
		t.Errorf("violations through a permitted package: got %q, want %q", got, want)
	}
}
