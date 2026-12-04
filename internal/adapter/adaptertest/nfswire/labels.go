package nfswire

import (
	"bytes"
	"strings"
)

// skeletonLabels is every label a skeleton holds: the text after the first
// "=" of each element of each line's path, an enum normalize.py kept and
// cut after its first NAME (n). Comment lines, the tshark version among
// them, hold none.
func skeletonLabels(skel []byte) map[string]bool {
	labels := map[string]bool{}
	for line := range bytes.Lines(skel) {
		if bytes.HasPrefix(line, []byte("#")) {
			continue
		}
		for elem := range strings.SplitSeq(strings.TrimRight(string(line), "\n"), "/") {
			if _, label, ok := strings.Cut(elem, "="); ok {
				labels[label] = true
			}
		}
	}

	return labels
}

// missingLabels is each of want that skel holds nowhere, matched whole: a
// procedure or opcode tshark renamed, or a status it stopped labelling,
// leaves both sides of a diff alike and blind, so a run that misses one
// is refused instead of compared.
func missingLabels(skel []byte, want []string) []string {
	have := skeletonLabels(skel)
	var missing []string
	for _, l := range want {
		if !have[l] {
			missing = append(missing, l)
		}
	}

	return missing
}
