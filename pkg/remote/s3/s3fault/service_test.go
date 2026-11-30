package s3fault

import (
	"strings"
	"testing"
)

// The variables name a production target only when all six are set; the
// endpoint alone unset is LocalStack, and any other missing one is an error
// naming it, never LocalStack.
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
	with := func(name, value string) map[string]string {
		m := without(name)
		m[name] = value
		return m
	}

	for _, c := range []struct {
		name    string
		vars    map[string]string
		ok      bool
		wantErr string // "" for none
	}{
		{"none set", nil, false, ""},
		{"all but the endpoint", without(envEndpoint), false, ""},
		{"all six", full, true, ""},
		{"no service", without(envService), false, envService + " is not"},
		{"no region", without(envRegion), false, envRegion + " is not"},
		{"no access key", without(envKeyID), false, envKeyID + " is not"},
		{"empty secret", with(envSecret, ""), false, envSecret + " is not"},
		{"no bucket", without(envBucket), false, envBucket + " is not"},
		{"the emulator's name", with(envService, "localstack"), false, envService + " is localstack"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok, err := readVars(func(k string) string { return c.vars[k] })
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("readVars error %v, want one containing %q", err, c.wantErr)
				}
				if ok {
					t.Fatalf("readVars ok with error %v, want not ok", err)
				}
				return
			}
			if err != nil || ok != c.ok {
				t.Fatalf("readVars = ok %v, error %v; want ok %v, no error", ok, err, c.ok)
			}
			if !ok {
				return
			}
			want := Target{
				Service: "scaleway-fr-par", Endpoint: "https://s3.fr-par.scw.cloud", Region: "fr-par",
				AccessKeyID: "AKIDFAKE", SecretAccessKey: "fake-secret", Bucket: "runner-bucket",
			}
			if got != want {
				t.Fatalf("readVars target %+v, want %+v", got, want)
			}
			if !got.Production() {
				t.Fatalf("Production() of %s is false, want true", got.Service)
			}
		})
	}
}
