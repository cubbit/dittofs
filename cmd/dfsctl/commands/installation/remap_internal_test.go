package installation

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// A dry run's footer names the --etag a run takes, once and bare, and, for a
// cut report alone, the --after that lists on from its last principal.
func TestReportFooter(t *testing.T) {
	const last = "group:7c1e2f3a-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		name string
		r    apiv1.RemapIDsReport
		cut  bool
	}{
		{"whole", apiv1.RemapIDsReport{ETag: `"12"`}, false},
		{"cut", apiv1.RemapIDsReport{ETag: `"12"`, Last: last}, true},
	} {
		var b bytes.Buffer
		reportFooter(&b, tc.r)
		out := b.String()
		if n := strings.Count(out, "12"); n != 1 || !strings.Contains(out, "--etag 12\n") {
			t.Errorf("%s report's footer %q: want the ETag once, as --etag 12", tc.name, out)
		}
		if got := strings.Contains(out, "--check --after "+last); got != tc.cut {
			t.Errorf("%s report's footer %q names --after %s: %v, want %v", tc.name, out, last, got, tc.cut)
		}
	}
}
