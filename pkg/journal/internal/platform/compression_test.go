package platform

import (
	"errors"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// TestCheckCompression pins the verdict of RFC 28 Appendix A's compression
// rule on gathered attributes, so it runs on every platform: a directory
// with the compressed attribute is refused naming the directory, a file with
// it is refused naming the file, and every other attribute passes.
func TestCheckCompression(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const (
		dir = `C:\journal`
		seg = `C:\journal\00000000000000000001.seg`
		// Attributes a journal's directory and segments carry without
		// compression: FILE_ATTRIBUTE_DIRECTORY, FILE_ATTRIBUTE_ARCHIVE and
		// FILE_ATTRIBUTE_SPARSE_FILE (winnt.h).
		attrDirectory uint32 = 0x10
		attrArchive   uint32 = 0x20
		attrSparse    uint32 = 0x200
	)

	tests := []struct {
		name     string
		dirAttrs uint32
		files    []attrFile
		want     string // the refused path; "" for a pass
	}{
		{"no compression", attrDirectory, []attrFile{{seg, attrArchive}}, ""},
		{"sparse is not compression", attrDirectory, []attrFile{{seg, attrArchive | attrSparse}}, ""},
		{"empty directory", attrDirectory, nil, ""},
		{"compressed directory", attrDirectory | fileAttributeCompressed, nil, dir},
		{"compressed directory before its file", attrDirectory | fileAttributeCompressed, []attrFile{{seg, fileAttributeCompressed}}, dir},
		{"compressed segment", attrDirectory, []attrFile{{`C:\journal\format`, attrArchive}, {seg, attrArchive | fileAttributeCompressed}}, seg},
		{"compressed file that is not a segment", attrDirectory, []attrFile{{`C:\journal\format`, attrArchive | fileAttributeCompressed}, {seg, attrArchive}}, `C:\journal\format`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkCompression(dir, tc.dirAttrs, tc.files)
			if tc.want == "" {
				wantPass(t, err)
				return
			}

			wantRefusal(t, err, ruleCompression, dir, "", "", tc.want)

			if !errors.Is(err, core.ErrUnsuitableStorage) {
				t.Fatalf("got %v, want it matching core.ErrUnsuitableStorage", err)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "NTFS compression") {
				t.Errorf("got %q, want the message naming %s and NTFS compression", err, tc.want)
			}
		})
	}
}
