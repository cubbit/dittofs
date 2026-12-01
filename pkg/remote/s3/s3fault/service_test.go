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
		AccessKeyID: "AKIDFAKE", SecretAccessKey: newSecret("fake-secret"), Bucket: "runner-bucket",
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
		{"a bucket the sweep reaches", func() map[string]string { m := without(envBucket); m[envBucket] = testPrefix + "runner"; return m }(),
			Target{}, envBucket + ` "` + testPrefix + `runner" starts with`},
		{"a plain http endpoint", func() map[string]string {
			m := without(envEndpoint)
			m[envEndpoint] = "http://s3.fr-par.scw.cloud"
			return m
		}(),
			Target{}, envEndpoint + ` "http://s3.fr-par.scw.cloud" is not an https URL`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := readVars(func(k string) string { return c.vars[k] }, time.Hour)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("readVars error %v, want one containing %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("readVars error %v, want none", err)
			}
			// Compared apart, since a target prints with no credential.
			if got.AccessKeyID != c.want.AccessKeyID {
				t.Errorf("readVars AccessKeyID differs from %s's value", envKeyID)
			}
			if got.SecretAccessKey.value() != c.want.SecretAccessKey.value() {
				t.Errorf("readVars SecretAccessKey differs from %s's value", envSecret)
			}
			got.AccessKeyID, got.SecretAccessKey = c.want.AccessKeyID, c.want.SecretAccessKey
			if got != c.want {
				t.Errorf("readVars target %+v, want %+v", got, c.want)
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
	tg := Target{Service: "s", Endpoint: "https://e", Region: "r", Bucket: "b", AccessKeyID: "AKIDCANARY", SecretAccessKey: newSecret("secret-canary")}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		out := fmt.Sprintf(verb, tg)
		if strings.Contains(out, "CANARY") || strings.Contains(out, "canary") {
			t.Errorf("Sprintf(%q, target) = %q, want neither the access key nor the secret", verb, out)
		}
	}
}

// The secret prints in no verb, neither from a target fmt calls no method of,
// under %d, nor from one it reaches through an unexported field.
func TestATargetPrintsNoSecret(t *testing.T) {
	const canary = "secret-canary-value"
	tg := Target{Service: "s", Endpoint: "https://e", Region: "r", Bucket: "b", AccessKeyID: "AKIDFAKE", SecretAccessKey: newSecret(canary)}
	held := struct{ tg Target }{tg}
	for _, c := range []struct {
		verb string
		v    any
	}{
		{"%d", tg}, {"%v", held}, {"%+v", held}, {"%#v", held}, {"%s", held}, {"%x", held}, {"%v", tg.SecretAccessKey},
	} {
		if out := fmt.Sprintf(c.verb, c.v); strings.Contains(out, canary) {
			t.Errorf("Sprintf(%q, %T) = %q, want no secret in it", c.verb, c.v, out)
		}
	}
}

// Only FreshBucket's shape is fresh: testPrefix, then 26 characters of
// lowered base32.
func TestFresh(t *testing.T) {
	for _, c := range []struct {
		name string
		want bool
	}{
		{testPrefix + strings.Repeat("a", freshLen), true},
		{testPrefix + "abcdefghijklmnopqrstuvwxyz", true},
		{testPrefix + "234567abcdefghijklmnopqrst", true},
		{testPrefix + strings.Repeat("a", freshLen-1), false},
		{testPrefix + strings.Repeat("a", freshLen+1), false},
		{testPrefix + "runner", false},
		{testPrefix + strings.Repeat("a", freshLen-1) + "1", false},
		{testPrefix + strings.Repeat("a", freshLen-1) + "-", false},
		{testPrefix + strings.Repeat("A", freshLen), false},
		{"other-" + strings.Repeat("a", freshLen+7), false},
	} {
		if got := fresh(c.name); got != c.want {
			t.Errorf("fresh(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

// readVars refuses a production target whose run carries no -timeout, or
// one longer than the sweep's age, and takes LocalStack's with either.
func TestReadVarsChecksTheTimeout(t *testing.T) {
	full := map[string]string{
		envService: "scaleway-fr-par", envEndpoint: "https://s3.fr-par.scw.cloud", envRegion: "fr-par",
		envKeyID: "AKIDFAKE", envSecret: "fake-secret", envBucket: "runner-bucket",
	}
	for _, c := range []struct {
		vars    map[string]string
		timeout time.Duration
		want    bool // refused
	}{
		{full, 0, true},
		{full, 13 * time.Hour, true},
		{full, time.Hour, false},
		{nil, 0, false},
		{nil, 13 * time.Hour, false},
	} {
		_, err := readVars(func(k string) string { return c.vars[k] }, c.timeout)
		if (err != nil) != c.want {
			t.Errorf("readVars with %d variables set and -timeout %v = %v, want refused %v", len(c.vars), c.timeout, err, c.want)
		}
	}
}

// A run on a production service needs a -timeout, and one no longer than
// the age past which another run's sweep deletes its buckets.
func TestCheckTimeout(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want bool // refused
	}{
		{0, true},
		{-time.Second, true},
		{time.Minute, false},
		{sweepAge - clockMargin, false},
		{sweepAge - clockMargin + time.Second, true},
		{sweepAge, true},
	} {
		if err := checkTimeout(c.d); (err != nil) != c.want {
			t.Errorf("checkTimeout(%v) = %v, want refused %v", c.d, err, c.want)
		}
	}
}
