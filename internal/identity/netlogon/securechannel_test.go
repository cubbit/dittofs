package netlogon

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	logon "github.com/oiweiwei/go-msrpc/msrpc/nrpc/logon/v1"
	"github.com/oiweiwei/go-msrpc/ssp/credential"
	nlssp "github.com/oiweiwei/go-msrpc/ssp/netlogon"

	"github.com/cubbit/dittofs/internal/identity/directory"
)

// A call that reaches a channel after its Close, as one queued on the
// channel's lock behind Close does, answers errChannelClosed and binds no new
// association: the controller's port here is closed, so a bind would answer
// the refused connection instead.
func TestChannelClosedBindsNoAssociation(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().(*net.TCPAddr)
	_ = l.Close()
	d := &dc{dial: (&net.Dialer{}).DialContext, binding: "ncacn_ip_tcp:127.0.0.1[" + strconv.Itoa(addr.Port) + "]", server: `\\DC1`}
	machine, err := machineCredential("NAS", "CORP.EXAMPLE", []byte("Nas-Passw0rd-2"))
	if err != nil {
		t.Fatal(err)
	}
	c := &channel{dc: d, name: "NAS", cfg: &nlssp.Config{}, machine: machine}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.Logon(ctx, LogonRequest{User: "alice"}); !errors.Is(err, errChannelClosed) {
		t.Errorf("Logon after Close: %v, want errChannelClosed", err)
	}
	if err := c.SetPassword(ctx, []byte("Nas-Passw0rd-3")); !errors.Is(err, errChannelClosed) {
		t.Errorf("SetPassword after Close: %v, want errChannelClosed", err)
	}
	if c.as != nil {
		t.Errorf("association after Close: bound, want none")
	}
}

// The server challenge is refused when missing, not 8 bytes, or one byte
// repeated, before any session key is computed from it.
func TestCheckServerChallenge(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    *logon.Credential
		want error
	}{
		{"nonzero", &logon.Credential{Data: []byte{0, 0, 0, 0, 0, 0, 0, 1}}, nil},
		{"one byte repeated but the last", &logon.Credential{Data: []byte{7, 7, 7, 7, 7, 7, 7, 8}}, nil},
		{"all zero", &logon.Credential{Data: make([]byte, 8)}, errServerChallenge},
		{"one byte repeated", &logon.Credential{Data: bytes.Repeat([]byte{7}, 8)}, errServerChallenge},
		{"short", &logon.Credential{Data: []byte{1, 2, 3, 4, 5, 6, 7}}, errServerChallenge},
		{"long", &logon.Credential{Data: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9}}, errServerChallenge},
		{"missing", nil, errServerChallenge},
	} {
		if err := checkServerChallenge(tc.c); !errors.Is(err, tc.want) {
			t.Errorf("%s: checkServerChallenge = %v, want %v", tc.name, err, tc.want)
		}
	}
}

// The server credential must equal the one the client computed, and an
// all-zero one is refused even when the computed one is all zero too.
func TestCheckServerCredential(t *testing.T) {
	cred := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	zero := make([]byte, 8)
	for _, tc := range []struct {
		name string
		want []byte
		got  *logon.Credential
		err  error
	}{
		{"matches", cred, &logon.Credential{Data: cred}, nil},
		{"differs", cred, &logon.Credential{Data: []byte{1, 2, 3, 4, 5, 6, 7, 9}}, errServerCredential},
		{"all zero, computed all zero", zero, &logon.Credential{Data: zero}, errServerCredential},
		{"all zero, computed nonzero", cred, &logon.Credential{Data: zero}, errServerCredential},
		{"missing", cred, nil, errServerCredential},
	} {
		if err := checkServerCredential(tc.want, tc.got); !errors.Is(err, tc.err) {
			t.Errorf("%s: checkServerCredential = %v, want %v", tc.name, err, tc.err)
		}
	}
}

// A NetrServerAuthenticate3 reply is checked for AES before its server
// credential, and its credential is checked as checkServerCredential checks
// it: an all-zero one is refused when the client computed all zero too.
func TestCheckAuthenticated(t *testing.T) {
	ctx := context.Background()
	zeroCfg, zeroCred := zeroComputedCredential(t)
	cfg := &nlssp.Config{Capabilities: offered, Credential: zeroCfg.Credential,
		ClientChallenge: zeroCfg.ClientChallenge, ServerChallenge: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
	cred, err := nlssp.NewSecureCredential(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server, err := cred.Encrypt(ctx, cfg.ServerChallenge)
	if err != nil {
		t.Fatal(err)
	}
	zero := &logon.Credential{Data: make([]byte, 8)}
	noAES := uint32(nlssp.CapStrongKey | nlssp.CapSecureRPC)
	for _, tc := range []struct {
		name  string
		cred  *nlssp.SecureCredential
		chal  []byte
		reply *logon.Authenticate3Response
		want  error
	}{
		{"verifies", cred, cfg.ServerChallenge, &logon.Authenticate3Response{ServerCredential: &logon.Credential{Data: server}, NegotiateFlags: uint32(offered)}, nil},
		{"all zero, computed all zero", zeroCred, zeroCfg.ServerChallenge, &logon.Authenticate3Response{ServerCredential: zero, NegotiateFlags: uint32(offered)}, errServerCredential},
		{"no AES, credential does not verify", cred, cfg.ServerChallenge, &logon.Authenticate3Response{ServerCredential: zero, NegotiateFlags: noAES}, errNoAES},
	} {
		if err := checkAuthenticated(ctx, tc.cred, tc.chal, tc.reply); !errors.Is(err, tc.want) {
			t.Errorf("%s: checkAuthenticated = %v, want %v", tc.name, err, tc.want)
		}
	}
}

// zeroComputedCredential returns a configuration and its credential whose
// server credential the client computes as all zero: under AES-CFB8 with a
// zero IV, a server challenge of 8 copies of the first byte of the session
// key's encryption of zero encrypts to zero. It walks client challenges in
// order, so the pair it finds is the same each run.
func zeroComputedCredential(t *testing.T) (*nlssp.Config, *nlssp.SecureCredential) {
	ctx := context.Background()
	machine := credential.NewFromPassword("DITTOFS$", "password", credential.Workstation("DITTOFS"), credential.Domain("EXAMPLE"))
	for i := range 1 << 16 {
		client := []byte{byte(i), byte(i >> 8), 1, 2, 3, 4, 5, 6}
		for c := range 256 {
			cfg := &nlssp.Config{Capabilities: offered, Credential: machine,
				ClientChallenge: client, ServerChallenge: bytes.Repeat([]byte{byte(c)}, 8)}
			cred, err := nlssp.NewSecureCredential(ctx, cfg)
			if err != nil {
				t.Fatalf("NewSecureCredential: %v", err)
			}
			want, err := cred.Encrypt(ctx, cfg.ServerChallenge)
			if err != nil {
				t.Fatalf("Encrypt: %v", err)
			}
			if allZero(want) {
				return cfg, cred
			}
		}
	}
	t.Fatal("no repeated-byte server challenge computed an all-zero credential")
	return nil, nil
}

// refuseDialer wraps a real net.Dialer and fails every dial on cue with a
// refused connection, as a fault wrapper does.
type refuseDialer struct {
	dial   *net.Dialer
	refuse bool
}

func (d *refuseDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if d.refuse {
		return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
	}
	return d.dial.DialContext(ctx, network, addr)
}

// A controller that cannot be asked — the endpoint mapper refuses or closes
// the connection, or NETLOGON's port closes it — answers an error that is
// never ErrRejected, so the probe does not take an unreachable controller for
// a refused password.
func TestChannelToAnUnreachableControllerIsNoRejection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	acceptAndClose := func(t *testing.T) string {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
		return ln.Addr().String()
	}
	redirect := func(target string) Dialer {
		return NewDialer(func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, target)
		})
	}

	for _, tc := range []struct {
		name       string
		open       func(t *testing.T) DC
		wantMapper bool
	}{
		{"endpoint mapper refuses", func(t *testing.T) DC {
			fault := &refuseDialer{dial: &net.Dialer{}, refuse: true}
			d, err := NewDialer(fault.DialContext).Dial(ctx, directory.Record{}, "dc1.corp.example")
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			return d
		}, true},
		{"endpoint mapper closes", func(t *testing.T) DC {
			d, err := redirect(acceptAndClose(t)).Dial(ctx, directory.Record{}, "dc1.corp.example")
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			return d
		}, true},
		{"NETLOGON port closes", func(t *testing.T) DC {
			addr := acceptAndClose(t)
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				t.Fatal(err)
			}
			return &dc{
				dial:    (&net.Dialer{}).DialContext,
				addr:    "127.0.0.1",
				server:  `\\DC1`,
				realm:   "CORP.EXAMPLE",
				binding: "ncacn_ip_tcp:127.0.0.1[" + port + "]",
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.open(t).Channel(ctx, "NAS", []byte("pw"))
			if err == nil {
				t.Fatal("Channel to an unreachable controller: nil error, want an error")
			}
			if errors.Is(err, ErrRejected) {
				t.Errorf("Channel to an unreachable controller = %v, want not ErrRejected", err)
			}
			if tc.wantMapper && !strings.Contains(err.Error(), "endpoint mapper") {
				t.Errorf("Channel to an unreachable endpoint mapper = %v, want an error naming the endpoint mapper", err)
			}
			if !tc.wantMapper && strings.Contains(err.Error(), "endpoint mapper") {
				t.Errorf("Channel to a closing NETLOGON port = %v, want an error from NETLOGON, not the endpoint mapper", err)
			}
		})
	}
}

// A context cancelled while the sealed bind waits leaves Logon with an error:
// the bind is bound under a context its cancellation does not reach, so the
// abort hook must close the connection instead.
func TestLogonEndsWithItsContextDuringTheBind(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		accepted <- c
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	binding := "ncacn_ip_tcp:127.0.0.1[" + port + "]"
	d := &dc{dial: (&net.Dialer{}).DialContext, server: `\\DC1`, binding: binding}
	machine, err := machineCredential("NAS", "CORP.EXAMPLE", []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	c := &channel{
		dc: d, binding: binding, name: "NAS", machine: machine,
		cfg: &nlssp.Config{
			Capabilities: offered, Credential: machine,
			ClientChallenge: []byte{1, 2, 3, 4, 5, 6, 7, 8},
			ServerChallenge: []byte{8, 7, 6, 5, 4, 3, 2, 1},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.Logon(ctx, LogonRequest{User: "alice"})
		done <- err
	}()
	var srv net.Conn
	select {
	case srv = <-accepted:
	case err := <-done:
		t.Fatalf("Logon ended before the controller accepted the connection: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no connection to the controller within 10s")
	}
	defer func() { _ = srv.Close() }()
	// Wait for the first byte of the bind, an event rather than a sleep, then
	// cancel while the bind waits for an answer the controller never sends.
	if err := srv.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Read(make([]byte, 1)); err != nil {
		t.Fatalf("the bind sent no byte: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Logon after its context was cancelled during the bind: nil error, want non-nil")
		} else if !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) && !strings.Contains(err.Error(), "closed") {
			t.Errorf("Logon after its context was cancelled during the bind = %v, want a closed-connection or cancellation error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Logon did not return within 10s after its context was cancelled")
	}
}
