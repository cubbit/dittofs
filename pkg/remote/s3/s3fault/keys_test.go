package s3fault

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Fake keys the scw stub and the AWS files below hold; no service knows them.
const (
	fakeID     = "AKIDFAKESTUB"
	fakeSecret = "fake/secret+stub="
)

// scwStub puts on PATH, alone, an scw that answers config get with script's
// case arms, a fault injected at the process edge in the CLI's place.
func scwStub(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the scw stub is a shell script")
	}
	dir := t.TempDir()
	body := "#!/bin/sh\ncase \"$1 $2 $3\" in\n" + script + "\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "scw"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

// awsFiles points the SDK at shared config files under a temporary
// directory, with credentials holding content, and env keys of other fakes,
// which a named profile must win over.
func awsFiles(t *testing.T, credentials string) {
	t.Helper()
	dir := t.TempDir()
	cfg, creds := filepath.Join(dir, "config"), filepath.Join(dir, "credentials")
	if err := os.WriteFile(cfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(creds, []byte(credentials), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", cfg)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", creds)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDFROMENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-from-env")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

const scwAnswers = `"config get access-key") echo ` + fakeID + ` ;;
"config get secret-key") echo '` + fakeSecret + `' ;;`

func TestKeysFromSource(t *testing.T) {
	for _, c := range []struct {
		name, source string
		setup        func(t *testing.T)
		wantErr      string // "" for the fake keys
	}{
		{"scw", scwSource, func(t *testing.T) { scwStub(t, scwAnswers) }, ""},
		{"scw failing, after printing a secret", scwSource, func(t *testing.T) {
			scwStub(t, `*) echo '`+fakeSecret+`'; echo '`+fakeSecret+`' >&2; exit 3 ;;`)
		}, "scw config get access-key exited 3"},
		{"scw answering empty", scwSource, func(t *testing.T) { scwStub(t, `*) echo ;;`) }, errKeysEmpty.Error()},
		{"scw missing", scwSource, func(t *testing.T) { t.Setenv("PATH", t.TempDir()) }, "running scw config get access-key failed"},
		{"an AWS profile", awsSource + "fake", func(t *testing.T) {
			awsFiles(t, "[fake]\naws_access_key_id = "+fakeID+"\naws_secret_access_key = "+fakeSecret+"\n")
		}, ""},
		{"an AWS profile not in the files", awsSource + "absent", func(t *testing.T) {
			awsFiles(t, "[fake]\naws_access_key_id = "+fakeID+"\naws_secret_access_key = "+fakeSecret+"\n")
		}, "loading the AWS shared-config profile absent failed"},
		{"an AWS profile with no secret", awsSource + "fake", func(t *testing.T) {
			awsFiles(t, "[fake]\naws_access_key_id = "+fakeID+"\n")
		}, "the AWS shared-config profile fake failed"},
		{"aws: with no profile", awsSource, func(*testing.T) {}, "want aws:PROFILE or scw"},
		{"an unknown source", "vault", func(*testing.T) {}, "want aws:PROFILE or scw"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.setup(t)
			id, key, err := keysFrom(t.Context(), c.source)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("keysFrom(%s) error %v, want one containing %q", c.source, err, c.wantErr)
				}
				if strings.Contains(err.Error(), fakeSecret) || strings.Contains(err.Error(), fakeID) {
					t.Errorf("keysFrom(%s) error names a key", c.source)
				}
				return
			}
			if err != nil {
				t.Fatalf("keysFrom(%s) error %v, want none", c.source, err)
			}
			if id != fakeID || key != fakeSecret {
				t.Errorf("keysFrom(%s): the key ID matches %v and the secret %v, want both the source's", c.source, id == fakeID, key == fakeSecret)
			}
		})
	}
}

// A profile stands for the two key variables in readVars: the target holds
// the source's keys, and naming both the source and a key is refused.
func TestReadVarsWithAProfile(t *testing.T) {
	scwStub(t, scwAnswers)
	vars := map[string]string{
		envService: "scaleway-fr-par", envEndpoint: "https://s3.fr-par.scw.cloud", envRegion: "fr-par",
		envProfile: scwSource, envBucket: "dittofs-run-0123", envLedger: "/ledger",
	}
	got, err := readVars(func(k string) string { return vars[k] }, time.Hour)
	if err != nil {
		t.Fatalf("readVars with %s=scw: %v", envProfile, err)
	}
	if got.AccessKeyID.Value() != fakeID || got.SecretAccessKey.Value() != fakeSecret {
		t.Errorf("readVars with %s=scw: the target's keys are not the CLI's", envProfile)
	}
	if got.Ledger != "/ledger" || got.Bucket != "dittofs-run-0123" {
		t.Errorf("readVars: ledger %q, bucket %q; want /ledger and dittofs-run-0123", got.Ledger, got.Bucket)
	}

	for _, v := range []string{envKeyID, envSecret} {
		vars[v] = "x"
		if _, err := readVars(func(k string) string { return vars[k] }, time.Hour); err == nil || !strings.Contains(err.Error(), "not both") {
			t.Errorf("readVars with %s and %s: error %v, want one saying not both", envProfile, v, err)
		}
		delete(vars, v)
	}

	delete(vars, envEndpoint)
	if _, err := readVars(func(k string) string { return vars[k] }, time.Hour); err == nil || !strings.Contains(err.Error(), envEndpoint+" is not set") {
		t.Errorf("readVars with %s and no endpoint: error %v, want one naming %s", envProfile, err, envEndpoint)
	}
}
