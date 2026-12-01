//go:build integration && remote_service

package s3

import (
	"crypto/rand"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/s3/s3fault"
)

// canary is the fixed string TestTheGrepSeesAPassingRowsLog logs. The
// remote-service cell, run once with DITTOFS_TEST_S3_PLANT set to it, must
// fail on its grep alone, naming the file the row's log reached.
const canary = "dittofs-remote-service-canary-6b1f0c2e"

// A passing row's t.Log reaches the cell's output, the path every row's log
// takes, so the cell's grep for a credential sees what a passing row logged.
func TestTheGrepSeesAPassingRowsLog(t *testing.T) {
	t.Log(canary)
}

// A wrong secret against a production service, which checks it: the open
// fails ErrDenied of cause access, and neither its error nor any record of its
// log holds the access key, the target's secret, the wrong one, a signature
// the client sent, which the service echoes back, or the name of the element
// that echoes it. Nothing here prints the error or the log: a leak would
// reach the run's output.
func TestOpenWithAWrongSecretOnTheService(t *testing.T) {
	// Fails rather than skips when the variables name no service: LocalStack
	// checks no secret, and the row needs nothing else of it.
	if !productionRun() {
		t.Fatal("this row needs a production service, named by the DITTOFS_TEST_S3_* variables: LocalStack checks no secret")
	}

	r := newRig(t, s3fault.Service)

	wrong := strings.ToLower(rand.Text()) + strings.ToLower(rand.Text())[:14] // a secret's 40 characters
	cfg := r.config()
	cfg.SecretAccessKey = wrong

	var tr *s3fault.Transport
	l := &logs{}

	c, err := NewClient(cfg, r.deps(slog.New(slog.NewJSONHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug})), &calls{}, &tr, nil))
	if err != nil {
		t.Fatal("NewClient refused the configuration")
	}
	t.Cleanup(func() { _ = c.Close() })

	s, _, err := Open(t.Context(), c, r.tg.Namespace(t), remote.Mutable)
	if s != nil {
		_ = s.Close()
	}

	d, denied := errors.AsType[*remote.DeniedError](err)
	if s != nil || !denied || d.Cause != remote.CauseAccess {
		t.Fatalf("Open with a wrong secret: store %v, ErrDenied %v, cause access %v; want no store and ErrDenied of cause access",
			s != nil, denied, denied && d.Cause == remote.CauseAccess)
	}

	l.mu.Lock()
	logged := l.buf.String()
	l.mu.Unlock()

	if logged == "" {
		t.Fatal("the refused open logged nothing, want the cleanup's Warn line to search")
	}

	leaks := map[string]string{
		"the access key":                    r.tg.AccessKeyID.Value(),
		"the target's secret":               r.tg.SecretAccessKey.Value(),
		"the wrong secret":                  wrong,
		"the element echoing the signature": "SignatureProvided",
	}

	sent := 0
	for _, q := range tr.Requests() {
		if _, sig, ok := strings.Cut(q.Header.Get("Authorization"), "Signature="); ok && sig != "" {
			sent++
			if strings.Contains(err.Error(), sig) || strings.Contains(logged, sig) {
				t.Errorf("the signature of a %s request appears in the error or the log", q.Op)
			}
		}
	}
	if sent == 0 {
		t.Fatal("no request reached the transport signed, want the open's requests to search for their signatures")
	}

	for what, leak := range leaks {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the error holds %s", what)
		}
		if strings.Contains(logged, leak) {
			t.Errorf("the log holds %s", what)
		}
	}
}
