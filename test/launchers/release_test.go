package launchers

// The packages as shipped: they install where no package manager owns the
// folder.

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	goreleaserFile = "../../.goreleaser.yml"
)

// goreleaser is the part of .goreleaser.yml these tests read.
type goreleaser struct {
	NFPMs []struct {
		ID     string `yaml:"id"`
		Bindir string `yaml:"bindir"`
	} `yaml:"nfpms"`
	Release struct {
		Header string `yaml:"header"`
	} `yaml:"release"`
}

func readGoreleaser(t *testing.T) goreleaser {
	t.Helper()

	var g goreleaser
	if err := yaml.Unmarshal(readFile(t, goreleaserFile), &g); err != nil {
		t.Fatalf("parsing %s: %v", goreleaserFile, err)
	}

	return g
}

// packageBindir is the folder the named package installs its program to.
func packageBindir(t *testing.T, id string) string {
	t.Helper()

	for _, p := range readGoreleaser(t).NFPMs {
		if p.ID == id {
			return p.Bindir
		}
	}

	t.Fatalf("%s has no nfpms entry %q", goreleaserFile, id)

	return ""
}

// TestPackagesInstallToUsrBin holds both packages to /usr/bin: a package
// that installs under /usr/local/bin owns that folder, and removing it
// deletes the folder when it is left empty.
func TestPackagesInstallToUsrBin(t *testing.T) {
	var ids []string

	for _, p := range readGoreleaser(t).NFPMs {
		ids = append(ids, p.ID)

		if p.Bindir != "/usr/bin" {
			t.Errorf("%s: package %s has bindir %q, want %q",
				goreleaserFile, p.ID, p.Bindir, "/usr/bin")
		}
	}

	if !slices.Equal(ids, []string{"dfs", "dfsctl"}) {
		t.Errorf("%s: packages are %q, want [dfs dfsctl]", goreleaserFile, ids)
	}
}
