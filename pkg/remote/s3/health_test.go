package s3

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
)

// A probe of no direction, of one outside the two, or on a closed store is
// ErrInvalid with no request, recorded once as health.
func TestHealthRecordsOnceAsHealth(t *testing.T) {
	prof.Watch(t, prof.Options{})
	srv, n := counting(t, md5ETag)
	crc := choice{proved: true, sum: remote.ChecksumCRC32C}

	for _, tc := range []struct {
		why    string
		d      remote.Direction
		closed bool
	}{
		{"no direction", 0, false},
		{"a direction outside the two", remote.DirGet + 1, false},
		{"DirPut on a closed store", remote.DirPut, true},
		{"DirGet on a closed store", remote.DirGet, true},
	} {
		s, rec := storeOn(t, srv, crc, nil)
		if tc.closed {
			_ = s.Close()
		}

		if err := s.Health(t.Context(), tc.d); !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("Health [%s] = %v, want ErrInvalid", tc.why, err)
		}

		if got, want := rec.all(), []recordedCall{{"health", "invalid", "", 0}}; !slices.Equal(got, want) {
			t.Errorf("Health [%s] recorded %+v, want %+v", tc.why, got, want)
		}
	}

	if got := n.Load(); got != 0 {
		t.Errorf("the refused probes sent %d requests, want 0", got)
	}

}

// A probe's errors name op health on both paths: a put probe's ETag mismatch,
// which also logs at Warn, and a get probe's body that is not its ETag's MD5,
// found after the request.
func TestHealthErrorsNameHealth(t *testing.T) {
	prof.Watch(t, prof.Options{})
	srv, _ := counting(t, func([]byte) string { return `"00000000000000000000000000000000"` })
	l := &logs{}
	s, _ := storeOn(t, srv, choice{proved: true, sum: remote.ChecksumNone}, l)

	put := s.Health(t.Context(), remote.DirPut)
	if !errors.Is(put, remote.ErrCorrupt) {
		t.Fatalf("Health(DirPut) under a wrong ETag = %v, want ErrCorrupt", put)
	}

	get := s.Health(t.Context(), remote.DirGet)
	if !errors.Is(get, remote.ErrTransient) {
		t.Fatalf("Health(DirGet) of a body not its ETag's MD5 = %v, want ErrTransient", get)
	}

	for d, err := range map[string]error{"DirPut": put, "DirGet": get} {
		if msg := err.Error(); !strings.Contains(msg, "health") || strings.Contains(msg, "control") {
			t.Errorf("Health(%s) error %q, want it named health and no control call", d, msg)
		}
	}

	var warns []string
	for _, r := range l.records(t) {
		if r["level"] == "WARN" {
			warns = append(warns, r["msg"].(string))
		}
	}

	if want := []string{"remote health put corrupt in transit"}; !slices.Equal(warns, want) {
		t.Errorf("Warn records %q, want %q", warns, want)
	}
}

// A get probe in MD5 mode, of a reply with no CRC32C, is checked as a control
// get is, by its ETag's MD5: a healthy store reads healthy, and a body its ETag
// does not hash is ErrTransient.
func TestHealthGetInMD5ModeChecksTheETag(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		why  string
		body []byte
		want error
	}{
		{"the body its ETag hashes", healthBody, nil},
		{"a body its ETag does not hash", []byte("dittofs-health\n"), remote.ErrTransient},
	} {
		srv := tlsServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("ETag", md5ETag(healthBody))
			_, _ = w.Write(tc.body)
		}, false, nil)
		s, _ := storeOn(t, srv, choice{proved: true, sum: remote.ChecksumMD5}, nil)

		if err := s.Health(t.Context(), remote.DirGet); !errors.Is(err, tc.want) {
			t.Errorf("Health(DirGet) in MD5 mode of %s, with no CRC32C = %v, want %v", tc.why, err, tc.want)
		}
	}
}
