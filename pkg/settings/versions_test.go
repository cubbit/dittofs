package settings

import (
	"maps"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Every format this binary registers a range for has a first version, the one
// it reads as while the installation records no entry for it.
func TestVersionsHaveAFirstVersion(t *testing.T) {
	for f := range Versions() {
		if got := f.FirstVersion(); got < 1 {
			t.Errorf("%s first version: %d, want at least 1", f, got)
		}
	}
}

// Versions is this binary's four ranges, and a caller that changes the map
// it got changes no later answer.
func TestVersionsIsACopy(t *testing.T) {
	want := map[entity.Format]entity.VersionRange{
		entity.FormatStore:    {Min: 1, Max: 1},
		entity.FormatJournal:  {Min: 1, Max: 1},
		entity.FormatBlock:    {Min: 1, Max: 1},
		entity.FormatSettings: {Min: 1, Max: 1},
	}

	got := Versions()
	if !maps.Equal(got, want) {
		t.Fatalf("Versions(): %v, want %v", got, want)
	}

	got[entity.FormatJournal] = entity.VersionRange{Min: 1, Max: 9}
	delete(got, entity.FormatBlock)

	if again := Versions(); !maps.Equal(again, want) {
		t.Errorf("Versions() after a caller changed its map: %v, want %v", again, want)
	}
}
