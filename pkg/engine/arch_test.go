package engine

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/archtest"
)

// archTable is what the engine's production code may reach in this module,
// transitively (RFC 0 §1.2): the contracts of the metadata store, the syncer,
// the remote tier and the filesystem's errors, and the work scheduler, a
// library. The journal and pkg/health still hold contract and implementation
// together, so the engine reaches their implementation until their contracts
// are split out; nothing else.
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
			"pkg/vfs/vfserr",
			"pkg/workqueue",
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

// The table refuses the metadata store's implementation however the engine
// reaches it, directly or through a package it may reach.
func TestImportWalkRefusesTheStore(t *testing.T) {
	m := func(p string) string { return archtest.Module + p }
	g := archtest.Graph{
		Roots: []string{m("pkg/engine")},
		Imports: map[string][]string{
			m("pkg/engine"):    {m("pkg/workqueue"), m("pkg/metadata/kvstore")},
			m("pkg/workqueue"): {m("pkg/metadata/kvstore")},
		},
	}

	want := []string{"pkg/engine reaches pkg/metadata/kvstore, which row pkg/engine does not allow"}
	if got := archtest.Check(archTable, g); !slices.Equal(got, want) {
		t.Errorf("violations: got %q, want %q", got, want)
	}

	g.Imports[m("pkg/engine")] = []string{m("pkg/workqueue")}
	want = []string{"pkg/engine reaches pkg/metadata/kvstore through pkg/workqueue, which row pkg/engine does not allow"}
	if got := archtest.Check(archTable, g); !slices.Equal(got, want) {
		t.Errorf("violations through a permitted package: got %q, want %q", got, want)
	}
}
