package fixture

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"testing"
	"time"
)

// Stop asks dfs to stop and waits for it, so a dfs that exits zero on the
// interrupt has stopped cleanly; Kill ends it as a crash does. The dfs here is
// this test, run again, which waits for an interrupt as dfs start does.
func TestStopAsksAndKillEnds(t *testing.T) {
	if os.Getenv("DT_TEST_DFS") != "" {
		ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt)
		defer stop()
		fmt.Println("ready")
		<-ctx.Done()
		return
	}
	start := func() *Server {
		cmd := exec.Command(os.Args[0], "-test.run=^TestStopAsksAndKillEnds$")
		cmd.Env = append(os.Environ(), "DT_TEST_DFS=1")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		log, err := os.Create(filepath.Join(dir, "dfs.log"))
		if err != nil {
			t.Fatal(err)
		}
		ownGroup(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		s := &Server{cmd: cmd, pid: cmd.Process.Pid, exited: make(chan struct{}), out: io.Discard, log: log,
			home: filepath.Join(dir, "h"), data: filepath.Join(dir, "d"), grace: 30 * time.Second}
		out := bufio.NewReader(stdout)
		line, err := out.ReadString('\n')
		go func() {
			_, _ = io.Copy(io.Discard, out)
			s.err = cmd.Wait()
			close(s.exited)
		}()
		t.Cleanup(func() { _ = s.Stop() })
		if err != nil || line != "ready\n" {
			t.Fatalf("the program to stop said %q, %v; want ready", line, err)
		}
		return s
	}
	if err := start().Stop(); err != nil {
		t.Errorf("Stop of a dfs that exits zero on an interrupt: %v, want a clean stop", err)
	}
	s := start()
	if err := s.Kill(); err != nil || s.err == nil {
		t.Errorf("Kill: %v, dfs ended with %v; want it ended as a crash", err, s.err)
	}
}
