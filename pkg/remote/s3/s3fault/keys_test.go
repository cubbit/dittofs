package s3fault

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Fake keys the AWS files and processes below hold; no service knows them.
const (
	fakeID     = "AKIDFAKESTUB"
	fakeSecret = "fake/secret+stub="
)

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

func TestKeysFromSource(t *testing.T) {
	const keys = "[fake]\naws_access_key_id = " + fakeID + "\naws_secret_access_key = " + fakeSecret + "\n"
	for _, c := range []struct {
		name, source, files string
		wantErr             string // "" for the fake keys
	}{
		{"an AWS profile", awsSource + "fake", keys, ""},
		{"an AWS profile not in the files", awsSource + "absent", keys, "loading the AWS shared-config profile absent failed"},
		{"an AWS profile with no secret", awsSource + "fake", "[fake]\naws_access_key_id = " + fakeID + "\n", "the AWS shared-config profile fake failed"},
		{"an AWS profile with a session token", awsSource + "fake", keys + "aws_session_token = " + fakeSecret + "\n", errTemporary.Error()},
		{"an AWS profile assuming a role", awsSource + "fake", keys + "role_arn = arn:aws:iam::000000000000:role/r\nsource_profile = fake\n", errTemporary.Error()},
		{"an AWS profile running a credential process", awsSource + "fake", "[fake]\ncredential_process = /bin/false\n", errTemporary.Error()},
		{"aws: with no profile", awsSource, keys, "want aws:PROFILE or scw"},
		{"an unknown source", "vault", keys, "want aws:PROFILE or scw"},
		{"a key pasted as the source", fakeSecret, keys, "want aws:PROFILE or scw"},
	} {
		t.Run(c.name, func(t *testing.T) {
			awsFiles(t, c.files)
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

// cliValue over what real processes printed and returned: a value on standard
// output is taken trimmed, and a failure names the exit alone, never what the
// process printed on either stream.
func TestCLIValue(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the processes are sh scripts")
	}
	run := func(script string) ([]byte, error) { return exec.Command("sh", "-c", script).Output() }
	for _, c := range []struct {
		name, script, want, wantErr string
	}{
		{"a value", "echo '  " + fakeSecret + "  '", fakeSecret, ""},
		{"an exit after printing a key on both streams", "echo '" + fakeSecret + "'; echo '" + fakeSecret + "' >&2; exit 3", "", "cmd exited 3"},
		{"nothing printed", "true", "", ""},
	} {
		out, err := run(c.script)
		got, err := cliValue("cmd", out, err)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) || strings.Contains(err.Error(), fakeSecret) {
				t.Errorf("cliValue of %s: error %v, want one containing %q and no key", c.name, err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("cliValue of %s: value matches %v, error %v; want the value and no error", c.name, got == c.want, err)
		}
	}
	out, err := exec.Command(filepath.Join(t.TempDir(), "absent")).Output()
	if _, err := cliValue("cmd", out, err); err == nil || !strings.Contains(err.Error(), "running cmd failed") {
		t.Errorf("cliValue of a command that cannot start: error %v, want running cmd failed", err)
	}
	if _, _, err := nonEmpty(scwSource, "", ""); !errors.Is(err, errKeysEmpty) {
		t.Errorf("nonEmpty of empty keys: %v, want errKeysEmpty", err)
	}
}

// A profile stands for the two key variables in readVars: the target holds
// the source's keys, and naming both the source and a key is refused.
func TestReadVarsWithAProfile(t *testing.T) {
	awsFiles(t, "[fake]\naws_access_key_id = "+fakeID+"\naws_secret_access_key = "+fakeSecret+"\n")
	vars := map[string]string{
		envService: "scaleway-fr-par", envEndpoint: "https://s3.fr-par.scw.cloud", envRegion: "fr-par",
		envProfile: awsSource + "fake", envBucket: "dittofs-run-0123", envLedger: "/ledger",
	}
	got, err := readVars(func(k string) string { return vars[k] }, time.Hour)
	if err != nil {
		t.Fatalf("readVars with %s=aws:fake: %v", envProfile, err)
	}
	if got.AccessKeyID.Value() != fakeID || got.SecretAccessKey.Value() != fakeSecret {
		t.Errorf("readVars with %s=aws:fake: the target's keys are not the profile's", envProfile)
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
