package fixture

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// lowPort reports whether port is one an ordinary user may not bind on Linux.
func lowPort(port int) bool { return port > 0 && port < 1024 }

// pidFile is where a dfs started through sudo leaves its own pid.
func (s *Server) pidFile() string { return filepath.Join(s.home, "dfs.pid") }

// startCommand is dfs start as dt runs it: as it is, or, where the fixture serves
// SMB on a port the user dt runs as may not bind, through sudo, as that user
// with one capability, CAP_NET_BIND_SERVICE.
//
// decision: the capability is held as an ambient one. A file capability would
// put dfs in secure mode, where Go prints no trace when it panics.
//
// decision: sudo resets the environment, so it is told by name to keep the
// fixture's own variables and GOCOVERDIR. Their values, the storage key's
// passphrase among them, never show on its command line, which any user can
// read while it runs.
//
// decision: a shell under sudo writes its pid before it becomes dfs. sudo
// stays above dfs as root, where the user dt runs as can't signal it, and at
// a terminal it may give dfs a process group of its own.
//
// ponytail: such a dfs outlives a dt that is killed, since the kernel drops
// the signal that ends dfs with dt as sudo starts, and it holds the port until
// it is stopped by hand. Have dt stop it before it starts the next if that
// shows up.
func (s *Server) startCommand() []string {
	argv := []string{filepath.Join(s.bin, "dfs"), "start", "--config", s.config}
	if !lowPort(s.f.SMB.Port) || geteuid() == 0 {
		return argv
	}
	keep := []string{"GOCOVERDIR"}
	for _, kv := range s.own() {
		name, _, _ := strings.Cut(kv, "=")
		keep = append(keep, name)
	}
	return append([]string{"sudo", "-n", "--preserve-env=" + strings.Join(keep, ","),
		"setpriv", "--reuid=" + strconv.Itoa(os.Getuid()), "--regid=" + strconv.Itoa(os.Getgid()), "--init-groups",
		"--inh-caps=+net_bind_service", "--ambient-caps=+net_bind_service", "--",
		"sh", "-c", `echo $$ >"$0" && exec "$@"`, s.pidFile()}, argv...)
}

// readPID is the pid of the dfs that cmd started: cmd's own, or, under sudo,
// the one the shell there wrote, which it waits for. It is 0 once sudo has
// exited without one.
//
// It doesn't end with a context: sudo -n asks nothing, and a dfs that started
// after dt stopped waiting would have nothing to stop it.
func (s *Server) readPID() int {
	if s.cmd.Args[0] != "sudo" {
		return s.cmd.Process.Pid
	}
	for {
		b, _ := os.ReadFile(s.pidFile())
		if line, whole := strings.CutSuffix(string(b), "\n"); whole {
			if pid, err := strconv.Atoi(line); err == nil {
				return pid
			}
		}
		select {
		case <-s.exited:
			return 0
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// end sends dfs's group SIGTERM, or SIGKILL when kill is set; where sudo
// started it, dfs alone.
func (s *Server) end(kill bool) {
	if s.pid == s.cmd.Process.Pid {
		stopGroup(s.cmd, kill)
		return
	}
	var sig os.Signal = syscall.SIGTERM
	if kill {
		sig = os.Kill
	}
	if p, err := os.FindProcess(s.pid); err == nil {
		_ = p.Signal(sig)
	}
}
