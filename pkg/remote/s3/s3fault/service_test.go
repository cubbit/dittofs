package s3fault

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// The variables name a production target only when all six are set; none
// set is LocalStack, and some set and some missing is an error naming a
// missing one, never LocalStack.
func TestReadVars(t *testing.T) {
	full := map[string]string{
		envService: "scaleway-fr-par", envEndpoint: "https://s3.fr-par.scw.cloud", envRegion: "fr-par",
		envKeyID: "AKIDFAKE", envSecret: "fake-secret", envBucket: "runner-bucket",
	}
	without := func(name string) map[string]string {
		m := map[string]string{}
		for k, v := range full {
			if k != name {
				m[k] = v
			}
		}
		return m
	}
	prod := Target{
		Service: "scaleway-fr-par", Endpoint: "https://s3.fr-par.scw.cloud", Region: "fr-par",
		AccessKeyID: "AKIDFAKE", SecretAccessKey: "fake-secret", Bucket: "runner-bucket",
	}

	for _, c := range []struct {
		name    string
		vars    map[string]string
		want    Target
		wantErr string // "" for none
	}{
		{"none set", nil, Target{}, ""},
		{"all but the endpoint", without(envEndpoint), Target{}, envEndpoint + " is not set"},
		{"only the service", map[string]string{envService: "x"}, Target{}, envEndpoint + " is not set"},
		{"only the region", map[string]string{envRegion: "x"}, Target{}, envEndpoint + " is not set"},
		{"only the access key", map[string]string{envKeyID: "x"}, Target{}, envEndpoint + " is not set"},
		{"only the secret", map[string]string{envSecret: "x"}, Target{}, envEndpoint + " is not set"},
		{"only the bucket", map[string]string{envBucket: "x"}, Target{}, envEndpoint + " is not set"},
		{"all six", full, prod, ""},
		{"no service", without(envService), Target{}, envService + " is not"},
		{"no region", without(envRegion), Target{}, envRegion + " is not"},
		{"no access key", without(envKeyID), Target{}, envKeyID + " is not"},
		{"no secret", without(envSecret), Target{}, envSecret + " is not"},
		{"no bucket", without(envBucket), Target{}, envBucket + " is not"},
		{"the emulator's name", func() map[string]string { m := without(envService); m[envService] = "localstack"; return m }(),
			Target{}, envService + " is localstack"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := readVars(func(k string) string { return c.vars[k] })
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("readVars error %v, want one containing %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("readVars error %v, want none", err)
			}
			if got != c.want {
				t.Fatalf("readVars target %+v, want %+v", got, c.want)
			}
		})
	}
}

// A time the service left out never counts as old, so a service that sends
// no timestamps has nothing swept.
func TestOlderThan(t *testing.T) {
	cut := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	before, after, zero := cut.Add(-time.Second), cut.Add(time.Second), time.Time{}
	for _, c := range []struct {
		name string
		t    *time.Time
		want bool
	}{
		{"missing", nil, false},
		{"zero", &zero, false},
		{"before the cutoff", &before, true},
		{"at the cutoff", &cut, false},
		{"after the cutoff", &after, false},
	} {
		if got := olderThan(c.t, cut); got != c.want {
			t.Errorf("olderThan(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

// A target printed in any verb names no credential.
func TestATargetPrintsNoCredential(t *testing.T) {
	tg := Target{Service: "s", Endpoint: "https://e", Region: "r", Bucket: "b", AccessKeyID: "AKIDCANARY", SecretAccessKey: "secret-canary"}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		out := fmt.Sprintf(verb, tg)
		if strings.Contains(out, "CANARY") || strings.Contains(out, "canary") {
			t.Errorf("Sprintf(%q, target) = %q, want neither the access key nor the secret", verb, out)
		}
	}
}
