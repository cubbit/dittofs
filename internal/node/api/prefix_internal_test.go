package api

import "testing"

// Two prefixes overlap when one is the other or begins with it, compared as
// bytes, so a sibling sharing a leading string does not.
func TestPrefixesOverlap(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"a/", "a/", true},
		{"a/", "a/b/", true},
		{"a/b/", "a/", true},
		{"a/", "a//", true},
		{"/", "/x/", true},
		{"a/", "a2/", false},
		{"a/", "b/", false},
		{"a/", "A/", false},
		{"/", "a/", false},
		{"café/", "café/", false},
	} {
		if got := prefixesOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("prefixesOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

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
