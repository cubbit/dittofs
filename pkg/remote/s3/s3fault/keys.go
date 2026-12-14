package s3fault

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
)

// envProfile names where a production target's keys come from, in place of
// envKeyID and envSecret: aws:PROFILE, a profile of the AWS shared config
// files, or scw, the Scaleway CLI's active profile. It names a source, never
// a key, so the keys stay in the memory of the process that loads them, out
// of every environment, command line and file a run makes.
const envProfile = "DITTOFS_TEST_S3_PROFILE"

// awsSource prefixes a source naming an AWS shared-config profile; scwSource
// is the Scaleway CLI.
const (
	awsSource = "aws:"
	scwSource = "scw"
)

// keysTimeout bounds loading the keys, which may run the Scaleway CLI.
const keysTimeout = 30 * time.Second

// errKeysEmpty is a source that answered with an empty key ID or secret.
var errKeysEmpty = errors.New("an empty access key ID or secret")

// keysFrom loads the access key ID and secret source names.
//
// decision: an error from the SDK's config loading or from the CLI is
// reported by its class alone, never its text or the CLI's output: either
// may quote the file or the line that holds a key. Return the cause once a
// source is found whose errors are known to carry no key material.
func keysFrom(ctx context.Context, source string) (id, key string, err error) {
	ctx, cancel := context.WithTimeout(ctx, keysTimeout)
	defer cancel()
	if profile, ok := strings.CutPrefix(source, awsSource); ok && profile != "" {
		cfg, err := config.LoadDefaultConfig(ctx, config.WithSharedConfigProfile(profile))
		if err != nil {
			return "", "", fmt.Errorf("loading the AWS shared-config profile %s failed", profile)
		}
		creds, err := cfg.Credentials.Retrieve(ctx)
		if err != nil {
			return "", "", fmt.Errorf("retrieving the keys of the AWS shared-config profile %s failed", profile)
		}
		return nonEmpty(source, creds.AccessKeyID, creds.SecretAccessKey)
	}
	if source != scwSource {
		return "", "", fmt.Errorf("%s is %q: want %sPROFILE or %s", envProfile, source, awsSource, scwSource)
	}
	get := func(name string) (string, error) {
		// Output keeps stdout in memory; the error names the exit alone.
		out, err := exec.CommandContext(ctx, "scw", "config", "get", name).Output()
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return "", fmt.Errorf("scw config get %s exited %d", name, exit.ExitCode())
		}
		if err != nil {
			return "", fmt.Errorf("running scw config get %s failed", name)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if id, err = get("access-key"); err != nil {
		return "", "", err
	}
	if key, err = get("secret-key"); err != nil {
		return "", "", err
	}
	return nonEmpty(source, id, key)
}

// nonEmpty is id and key, or an error when either is empty, so nothing is
// signed with an empty one.
func nonEmpty(source, id, key string) (string, string, error) {
	if id == "" || key == "" {
		return "", "", fmt.Errorf("the source %s gave %w", source, errKeysEmpty)
	}
	return id, key, nil
}
