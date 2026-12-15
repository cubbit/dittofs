// Command s3run is the part of a run against a production S3 service that holds
// its keys outside go test. It loads them as s3fault.Service does, into its own
// memory, from the source DITTOFS_TEST_S3_PROFILE names or from the key
// variables, and never prints them.
//
//	s3run create LEDGER     create a bucket of the run's own, recording its name in LEDGER first; print the name
//	s3run remove LEDGER     remove every bucket LEDGER lists, with every object in it, when LEDGER's
//	                        endpoint and region are the variables'
//	s3run check FILE NAME   exit 0 when FILE holds neither key, raw or URL-encoded, no signature and no
//	                        DITTOFS_TEST_S3_PLANT; 1 when it holds one, saying so under NAME alone; 2 when
//	                        the check cannot run. The caller deletes FILE on any exit but 0.
//
// Callers run it through go run, which reports any failing status as 1, so they
// compare 0 against non-zero only, and treat non-zero as a failure.
//
// create and remove read the endpoint and region from DITTOFS_TEST_S3_ENDPOINT and
// DITTOFS_TEST_S3_REGION. A new ledger's first line is header's, naming them, so
// remove reaches only the buckets LEDGER lists, in the shapes runs make (ours), on
// the service they were made on. create and s3fault's createBucket record each
// bucket there before making it.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/cubbit/dittofs/pkg/remote/s3/s3fault"
)

// runPrefix starts the name of every bucket create makes, followed by
// nameBytes random bytes in hex.
const (
	runPrefix = "dittofs-run-"
	nameBytes = 8
)

// ours reports whether name has the shape of a bucket a run makes: create's,
// or FreshBucket's. remove refuses any other name a ledger lists.
func ours(name string) bool {
	rest, ok := strings.CutPrefix(name, runPrefix)
	if ok {
		_, err := hex.DecodeString(rest)
		return err == nil && len(rest) == 2*nameBytes && strings.ToLower(rest) == rest
	}
	return s3fault.Fresh(name)
}

// opTimeout bounds create.
const opTimeout = 10 * time.Minute

// Exit statuses of check and of the other commands.
const (
	clean  = 0
	leaked = 1
	failed = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func run(args []string, lookup func(string) string, stdout, stderr io.Writer) int {
	usage := len(args) == 3 && args[0] == "check" || len(args) == 2 && (args[0] == "create" || args[0] == "remove")
	if !usage {
		_, _ = fmt.Fprintln(stderr, "usage: s3run create LEDGER | remove LEDGER | check FILE NAME")
		return failed
	}
	// Keys' errors carry no key material.
	id, key, err := s3fault.Keys(lookup)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "s3run %s: no keys to use (%v); a checked file is deleted unprinted\n", args[0], err)
		return failed
	}
	// A service's error that s3run reports may echo a key: it is withheld.
	stderr = guarded{stderr, []string{id, key}}
	switch args[0] {
	case "check":
		return check(args[1], args[2], id, key, lookup, stderr)
	case "create":
		return create(args[1], id, key, lookup, stdout, stderr)
	}
	return remove(args[1], id, key, lookup, stderr)
}

// guarded writes each message to w unless it holds a key or a signature,
// and a line saying it was withheld in its place.
type guarded struct {
	w    io.Writer
	keys []string
}

func (g guarded) Write(p []byte) (int, error) {
	if leaks(p, g.keys...) {
		if _, err := io.WriteString(g.w, "s3run: a message held a key or a signature and is withheld\n"); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return g.w.Write(p)
}

// check is the check a production run's output passes before it is printed or
// kept.
func check(file, name, id, key string, lookup func(string) string, stderr io.Writer) int {
	data, err := os.ReadFile(file)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "s3run: reading %s to search it for the keys failed, so it is deleted unprinted\n", name)
		return failed
	}
	if leaks(data, id, key, lookup("DITTOFS_TEST_S3_PLANT")) {
		_, _ = fmt.Fprintf(stderr, "s3run: a credential, a signature or the planted string is in %s, deleted unprinted\n", name)
		return leaked
	}
	return clean
}

// escape matches one URL escape, to lower its hex.
var escape = regexp.MustCompile(`%[0-9A-F]{2}`)

// leaks reports whether data holds a signature, the element a service echoes
// one in, or any non-empty value raw or URL-encoded with upper or lower hex.
func leaks(data []byte, values ...string) bool {
	patterns := []string{"Signature=", "SignatureProvided"}
	for _, v := range values {
		if v == "" {
			continue // an empty pattern matches everything and stands for nothing
		}
		e := url.QueryEscape(v)
		patterns = append(patterns, v, e, escape.ReplaceAllStringFunc(e, strings.ToLower))
	}
	for _, p := range patterns {
		if bytes.Contains(data, []byte(p)) {
			return true
		}
	}
	return false
}

// client is an SDK client on the service the variables name, path-style, as
// every client of the tests is. Its credentials sit in a closure, which
// prints as an address.
func client(id, key string, lookup func(string) string) (*s3.Client, string, error) {
	endpoint, region := lookup("DITTOFS_TEST_S3_ENDPOINT"), lookup("DITTOFS_TEST_S3_REGION")
	if !strings.HasPrefix(endpoint, "https://") || strings.ContainsAny(endpoint, "@?#") || region == "" {
		return nil, "", errors.New("set DITTOFS_TEST_S3_ENDPOINT to the service's https URL, with no user info, query or fragment, and DITTOFS_TEST_S3_REGION")
	}
	return s3.New(s3.Options{
		Region:       region,
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: id, SecretAccessKey: key, Source: "s3run"}, nil
		}),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}), region, nil
}

// header is a ledger's first line, naming the service its buckets are made
// on. A bucket name holds no space, so no name reads as one.
func header(lookup func(string) string) string {
	return "endpoint " + lookup("DITTOFS_TEST_S3_ENDPOINT") + " " + lookup("DITTOFS_TEST_S3_REGION")
}

// sameService reports why lines, a ledger's, may not be acted on through the
// variables lookup reads: no header, or another service's. Empty when they may.
func sameService(lines []string, lookup func(string) string) string {
	want := header(lookup)
	switch {
	case len(lines) == 0 || !strings.HasPrefix(lines[0], "endpoint "):
		return "the ledger names no endpoint, so the service its buckets are on is unknown"
	case lines[0] != want:
		return fmt.Sprintf("the ledger's buckets are on %q, not on the variables' %q: set the variables the run had", strings.TrimPrefix(lines[0], "endpoint "), strings.TrimPrefix(want, "endpoint "))
	}
	return ""
}

// create makes a bucket named runPrefix and random hex, recorded in ledger
// before the request, so a create whose reply is lost is still removed. A
// ledger it starts gets header's line first; one already there must name the
// same service.
func create(ledger, id, key string, lookup func(string) string, stdout, stderr io.Writer) int {
	c, region, err := client(id, key, lookup)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "s3run: %v\n", err)
		return failed
	}
	lines, err := readLines(ledger)
	if err == nil && len(lines) == 0 {
		err = s3fault.Record(ledger, header(lookup))
		lines = []string{header(lookup)}
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "s3run: reading or starting the ledger: %v\n", err)
		return failed
	}
	if why := sameService(lines, lookup); why != "" {
		_, _ = fmt.Fprintf(stderr, "s3run: %s; no bucket created\n", why)
		return failed
	}
	var b [nameBytes]byte
	_, _ = rand.Read(b[:])
	name := runPrefix + hex.EncodeToString(b[:])
	if err := s3fault.Record(ledger, name); err != nil {
		_, _ = fmt.Fprintf(stderr, "s3run: recording bucket %s in the ledger: %v\n", name, err)
		return failed
	}
	in := &s3.CreateBucketInput{Bucket: &name}
	if region != "us-east-1" {
		in.CreateBucketConfiguration = &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraint(region)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	if _, err := c.CreateBucket(ctx, in); err != nil {
		_, _ = fmt.Fprintf(stderr, "s3run: creating bucket %s: %v\n", name, err)
		return failed
	}
	_, _ = fmt.Fprintln(stdout, name)
	return clean
}

// remove removes each bucket ledger lists, and goes on past one it cannot.
// It refuses a ledger naming no service, or another than the variables', as
// a bucket another service answers missing would read as removed.
func remove(ledger, id, key string, lookup func(string) string, stderr io.Writer) int {
	lines, err := readLines(ledger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "s3run: reading the ledger: %v\n", err)
		return failed
	}
	if len(lines) == 0 {
		return clean
	}
	if why := sameService(lines, lookup); why != "" {
		_, _ = fmt.Fprintf(stderr, "s3run: %s; nothing removed, the ledger kept\n", why)
		return failed
	}
	names := lines[1:]
	c, _, err := client(id, key, lookup)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "s3run: %v; buckets kept: %s\n", err, strings.Join(names, " "))
		return failed
	}
	status := clean
	for _, name := range names {
		if !ours(name) {
			_, _ = fmt.Fprintf(stderr, "s3run: the ledger lists %q, which no run makes: not removed\n", name)
			status = failed
			continue
		}
		// Remove bounds each step and page; a bucket of many pages takes as long as it takes.
		if err := (&s3fault.Bucket{Name: name, Admin: c}).Remove(context.Background()); err != nil {
			_, _ = fmt.Fprintf(stderr, "s3run: removing bucket %s: %v; remove it by hand\n", name, err)
			status = failed
			continue
		}
		_, _ = fmt.Fprintf(stderr, "s3run: removed bucket %s\n", name)
	}
	return status
}

// readLines is file's distinct non-empty lines, in order; none when there
// is no file.
func readLines(file string) ([]string, error) {
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // nothing was recorded, so nothing was made
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var lines []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" && !seen[l] {
			seen[l] = true
			lines = append(lines, l)
		}
	}
	return lines, sc.Err()
}
