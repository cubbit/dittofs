package run

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cubbit/dittofs/test/harness/registry"
)

// restarter is a fixture's server that a command can have dt restart through
// {restart}: DittoFS's, which Halt stops cleanly and Restart starts again
// over the installation Halt left.
type restarter interface {
	Halt() error
	Restart(ctx context.Context) error
}

// squasher is a fixture's server whose share squash mode a command can
// change through {squash}.
type squasher interface {
	SetSquash(ctx context.Context, mode string) error
}

// restartHook is the socket a command reaches dt on through {restart} or
// {squash}, the programs those placeholders name, both in a directory of the
// cell's own, and the server dt restarts or reconfigures when asked.
type restartHook struct {
	sock, program, squash string
	server                restarter
}

// newRestartHook makes the hook's directory for a cell whose server is s, and
// in it {restart} and {squash}: programs that run self, dt, as dt restart at
// the socket, with their own arguments after it, so a tool names them as it
// names any helper. Removing the directory once the cell ends is the caller's.
//
// decision: the directory is a short one of its own, not under the cell's
// results, since a unix socket's path is at most 107 bytes, which a results
// directory inside a checkout passes, as the fixture's home does for dfs's
// own socket.
func newRestartHook(s restarter, self string) (restartHook, error) {
	dir, err := os.MkdirTemp("", "dt-restart-")
	if err != nil {
		return restartHook{}, err
	}
	h := restartHook{sock: filepath.Join(dir, "sock"), program: filepath.Join(dir, "restart"),
		squash: filepath.Join(dir, "squash"), server: s}
	script := "#!/bin/sh\nexec " + shellQuote(self) + " restart " + shellQuote(h.sock) + ` "$@"` + "\n"
	if err := os.WriteFile(h.program, []byte(script), 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return restartHook{}, err
	}
	squashScript := "#!/bin/sh\nexec " + shellQuote(self) + " restart " + shellQuote(h.sock) + ` squash "$@"` + "\n"
	if err := os.WriteFile(h.squash, []byte(squashScript), 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return restartHook{}, err
	}
	return h, nil
}

// holdsRestart reports whether c fills {restart}, so dt listens while it runs.
func holdsRestart(c registry.Command) bool {
	return slices.Contains(registry.Placeholders(c.Line+" "+c.Sh), "restart")
}

// holdsSquash reports whether c fills {squash}, so dt listens while it runs.
func holdsSquash(c registry.Command) bool {
	return slices.Contains(registry.Placeholders(c.Line+" "+c.Sh), "squash")
}

// serve listens on h's socket until stop, answering each connection's one
// line, a verb and its arguments as pynfs's serverhelper sends them, one
// connection at a time. reboot halts the server and starts it again, and is
// answered once it serves NFS again. squash mode changes the fixture share's
// squash mode through the fixture server and is answered once applied. Any
// other verb, as the unlink, rename, link and chmod of pynfs's delegation
// tests, is answered at once with nothing done, as pynfs goes on when it names
// no helper. The answer is ok, or why the action failed. ctx bounds a restart; stop closes the socket and
// returns once the answer in progress is sent.
//
// decision: reboot halts the server, a clean stop, rather than killing it:
// RFC 21 §13 runs the reboot tests against a restart of the single node,
// pynfs's own helper restarts knfsd with systemctl, a clean stop, and the e2e
// restart rows reclaim across the same Halt and Restart. The client records a
// reclaim reads are durable either way (RFC 14 §8). Kill instead once a row
// asks for reclaim after a crash.
func (h restartHook) serve(ctx context.Context) (stop func(), err error) {
	l, err := net.Listen("unix", h.sock)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			h.answer(ctx, c)
		}
	}()
	return func() {
		_ = l.Close()
		<-done
	}, nil
}

// answer reads one request from c and answers it, as serve says.
func (h restartHook) answer(ctx context.Context, c net.Conn) {
	defer func() { _ = c.Close() }()
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return
	}
	reply := "ok"
	verb, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
	switch verb {
	case "reboot":
		err := h.server.Halt()
		if err == nil {
			err = h.server.Restart(ctx)
		}
		if err != nil {
			reply = "the restart failed: " + err.Error()
		}
	case "squash":
		sq, ok := h.server.(squasher)
		if !ok {
			reply = "this fixture cannot change squash"
		} else if err := sq.SetSquash(ctx, strings.TrimSpace(rest)); err != nil {
			reply = "the squash change failed: " + err.Error()
		}
	}
	_, _ = fmt.Fprintln(c, reply)
}

// AskRestart sends a verb and its arguments, args, to the dt listening on
// sock, and returns once dt answers: nil when it answers ok, else its answer.
func AskRestart(sock string, args []string) error {
	c, err := net.Dial("unix", sock)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if _, err := fmt.Fprintln(c, strings.Join(args, " ")); err != nil {
		return err
	}
	reply, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return fmt.Errorf("dt didn't answer: %w", err)
	}
	if reply = strings.TrimSpace(reply); reply != "ok" {
		return errors.New(reply)
	}
	return nil
}
