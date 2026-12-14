package api

import "testing"

// Two spellings of one endpoint URL share a key; another host, port or path
// does not.
func TestEndpointKey(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"https://s3.example", "https://s3.example", true},
		{"https://S3.Example", "https://s3.example", true},
		{"https://s3.example/", "https://s3.example", true},
		{"https://s3.example:443", "https://s3.example", true},
		{"https://s3.example/base/", "https://s3.example/base", true},
		{"https://s3.example:9000", "https://s3.example", false},
		{"https://s3.example/base", "https://s3.example", false},
		{"https://s3.other", "https://s3.example", false},
		{"https://[::1]:443", "https://[::1]", true},
		{"https://%zz", "https://%zz", true},
		{"https://%zz", "https://%ZZ", false},
	} {
		if got := endpointKey(tc.a) == endpointKey(tc.b); got != tc.want {
			t.Errorf("endpointKey(%q) == endpointKey(%q): %v (%q, %q), want %v",
				tc.a, tc.b, got, endpointKey(tc.a), endpointKey(tc.b), tc.want)
		}
	}
}
