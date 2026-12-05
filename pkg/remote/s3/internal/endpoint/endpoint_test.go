package endpoint

import "testing"

// A valid endpoint prints whole, but for its query and fragment. A Shown that
// masked every endpoint would pass the store's leak tests and fail here.
func TestAValidEndpointPrints(t *testing.T) {
	for in, want := range map[string]string{
		"https://s3.example.test/b":       "https://s3.example.test/b",
		"https://s3.example.test:9000/b":  "https://s3.example.test:9000/b",
		"https://s3.example.test/b?x=1#f": "https://s3.example.test/b",
	} {
		if got := Shown(in); got != want {
			t.Errorf("Shown(%q) = %q, want %q", in, got, want)
		}
	}
}

// Each shape that may hold a credential is refused by Shape and prints
// masked, naming the rule it breaks.
func TestShapeRefusesWhereACredentialMaySit(t *testing.T) {
	for in, rule := range map[string]string{
		"https://:443/KEY:SECRET":            "names no host",
		"https://KEY:SECRET@s3.example.test": "holds an @",
		"https://s3.example.test/a@b":        "holds an @",
		"https://[fe80::1%25KEY:SECRET]/":    "holds a % (an IPv6 zone)",
		"https://KEY:/SECRET":                "holds an empty port",
		"https://exa mple.com\x7f":           "is not a URL",
	} {
		if _, err := Shape(in); err == nil || err.Error() != rule {
			t.Errorf("Shape(%q) = %v, want %q", in, err, rule)
		}
		if got := Shown(in); got != "[masked]" {
			t.Errorf("Shown(%q) = %q, want [masked]", in, got)
		}
	}
	if got := Shown(""); got != "[unset]" {
		t.Errorf("Shown(\"\") = %q, want [unset]", got)
	}
}
