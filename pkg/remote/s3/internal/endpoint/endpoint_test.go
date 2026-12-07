package endpoint

import "testing"

// A valid endpoint prints whole, but for its query and fragment. A Shown that
// masked every endpoint would pass the store's leak tests and fail here.
func TestAValidEndpointPrints(t *testing.T) {
	for in, want := range map[string]string{
		"https://s3.example.test/b":       "https://s3.example.test/b",
		"https://s3.example.test:9000/b":  "https://s3.example.test:9000/b",
		"https://s3.example.test:1/b":     "https://s3.example.test:1/b",
		"https://s3.example.test:65535/b": "https://s3.example.test:65535/b",
		"https://s3.example.test/b?x=1#f": "https://s3.example.test/b",
	} {
		if got := Shown(in); got != want {
			t.Errorf("Shown(%q) = %q, want %q", in, got, want)
		}
	}
}

// Each shape that may hold a credential is refused by Shape and prints
// masked, naming the rule it breaks; one that breaks two is named by the first
// in Shape's order, since the store's and the test target's tests match the
// message exactly.
func TestShapeRefusesWhereACredentialMaySit(t *testing.T) {
	for in, rule := range map[string]string{
		"https://:443/KEY:SECRET":                              "names no host",
		"https://KEY:SECRET@s3.example.test":                   "holds an @",
		"https://s3.example.test/a@b":                          "holds an @",
		"https://s3.example.test/KEY%3a%40b":                   "holds an @",
		"https://KEY：SECRET＠s3.example.test":                   "holds a character outside ASCII",
		"https://[fe80::1%25KEY:SECRET]/":                      "holds a % in its host",
		"https://KEY%EF%BC%9ASECRET%EF%BC%A0s3.example.test/":  "holds a character outside ASCII",
		"https://AKIA:123456789012/":                           "holds a port not written as 1-65535",
		"https://s3.example.test:0/":                           "holds a port not written as 1-65535",
		"https://s3.example.test:65536/":                       "holds a port not written as 1-65535",
		"https://KEY:/SECRET":                                  "holds an empty port",
		"https://s3.example.test/KEY%EF%BC%9ASECRET%EF%BC%A0b": "holds a character outside ASCII",
		"https://minioadmin:00012345/":                         "holds a port not written as 1-65535",
		// It breaks two rules, and the first in Shape's order names it.
		"https://[fe80::1%25ＫＥＹ]/": "holds a character outside ASCII",
		"https://exa mple.com\x7f": "is not a URL",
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

// Check refuses what Shape refuses, a scheme other than https, a query and a
// fragment, naming the rule; it accepts an https endpoint Shape accepts.
func TestCheck(t *testing.T) {
	for in, rule := range map[string]string{
		"https://s3.example.test/b":                     "",
		"http://s3.example.test":                        "is not https",
		"https://KEY:SECRET@s3.example.test":            "holds an @",
		"https://s3.example.test/?X-Amz-Credential=KEY": "holds a query",
		"https://s3.example.test?":                      "holds a query",
		"https://s3.example.test/#KEY":                  "holds a fragment",
		"https://s3.example.test#":                      "holds a fragment",
	} {
		got := ""
		if err := Check(in); err != nil {
			got = err.Error()
		}
		if got != rule {
			t.Errorf("Check(%q) = %q, want %q", in, got, rule)
		}
	}
}
