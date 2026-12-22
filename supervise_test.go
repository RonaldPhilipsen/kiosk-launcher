package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// One supervisor for all tests: each one reaps every child of the process.
var testSupervisor = sync.OnceValue(newSupervisor)

// setPostStart sets postStart for one test. The lock keeps reap out, which
// reads postStart when the command of an earlier test exits.
func setPostStart(t *testing.T, command []string) {
	t.Helper()
	s := testSupervisor()
	set := func(c []string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		postStart = c
	}
	set(command)
	t.Cleanup(func() { set(nil) })
}

func fastRestarts(t *testing.T) {
	t.Helper()
	oldMin, oldMax := restartMin, restartMax
	restartMin, restartMax = 10*time.Millisecond, 40*time.Millisecond
	t.Cleanup(func() { restartMin, restartMax = oldMin, oldMax })
}

func TestSuperviseRestartsUntilCleanExit(t *testing.T) {
	fastRestarts(t)
	count := filepath.Join(t.TempDir(), "count")
	// Exits with 1, then is killed by SIGKILL, then exits with 0.
	script := `n=$(cat "$1" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$1"
case $n in 1) exit 1;; 2) kill -KILL $$;; *) exit 0;; esac`
	prepared := 0
	code := supervise(testSupervisor(), []string{"/bin/sh", "-c", script, "sh", count}, func(context.Context) { prepared++ })
	if code != 0 {
		t.Errorf("supervise() = %d; want 0", code)
	}
	if prepared != 3 {
		t.Errorf("prepare ran %d times; want 3, once before every start", prepared)
	}
}

func TestSuperviseRestartAlways(t *testing.T) {
	fastRestarts(t)
	s := testSupervisor()
	restartAlways = true
	t.Cleanup(func() {
		restartAlways = false
		s.mu.Lock()
		s.stopping = false
		s.mu.Unlock()
	})
	count := filepath.Join(t.TempDir(), "count")
	// Exits with 0, as Grayjay does without a display. The second run
	// stays until SIGTERM and then exits with 3.
	script := `n=$(cat "$1" 2>/dev/null || echo 0); n=$((n+1))
[ $n -ge 2 ] && trap 'exit 3' TERM
echo $n > "$1"
[ $n -ge 2 ] && while :; do sleep 0.05; done
exit 0`
	done := make(chan int)
	go func() {
		done <- supervise(s, []string{"/bin/sh", "-c", script, "sh", count}, func(context.Context) {})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(count)
		s.mu.Lock()
		running := s.child != 0
		s.mu.Unlock()
		if strings.TrimSpace(string(b)) == "2" && running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the client did not start again after a clean exit (count %q)", b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.stop(syscall.SIGTERM)
	select {
	case code := <-done:
		if code != 3 {
			t.Errorf("supervise() = %d; want 3, the exit code of the second run", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervise() did not return after SIGTERM")
	}
}

func TestSuperviseKillsAfterStopTimeout(t *testing.T) {
	s := testSupervisor()
	stopTimeout = 200 * time.Millisecond
	t.Cleanup(func() {
		stopTimeout = 0
		s.mu.Lock()
		s.stopping, s.killed = false, false
		s.mu.Unlock()
	})
	done := make(chan int)
	go func() {
		// Ignores SIGTERM, as Grayjay does.
		done <- supervise(s, []string{"/bin/sh", "-c", `trap '' TERM; while :; do sleep 0.05; done`}, func(context.Context) {})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		running := s.child != 0
		s.mu.Unlock()
		if running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the child did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // let the shell set its trap
	s.stop(syscall.SIGTERM)
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("supervise() = %d; want 0 for a stop on request", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervise() did not return: the child was not killed")
	}
}

func TestSuperviseStartError(t *testing.T) {
	if code := supervise(testSupervisor(), []string{"/nonexistent"}, func(context.Context) {}); code != 1 {
		t.Errorf("supervise() = %d; want 1", code)
	}
}

func TestSuperviseForwardsSIGTERM(t *testing.T) {
	s := testSupervisor()
	t.Cleanup(func() {
		s.mu.Lock()
		s.stopping = false
		s.mu.Unlock()
	})
	done := make(chan int)
	go func() {
		// Exits with 3 on SIGTERM, so the code shows that the signal
		// reached the child and that its exit code comes back.
		done <- supervise(s, []string{"/bin/sh", "-c", `trap 'exit 3' TERM; while :; do sleep 0.05; done`}, func(context.Context) {})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		running := s.child != 0
		s.mu.Unlock()
		if running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the child did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // let the shell set its trap
	s.stop(syscall.SIGTERM)
	select {
	case code := <-done:
		if code != 3 {
			t.Errorf("supervise() = %d; want 3, the child's exit code", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervise() did not return after SIGTERM")
	}
}

func TestSuperviseReapsOrphans(t *testing.T) {
	// The child leaves a grandchild behind. In the container the launcher
	// is PID 1 and inherits it; here, the test process becomes its
	// subreaper, as PID 1 would.
	if err := setChildSubreaper(); err != nil {
		t.Skip(err)
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	code := supervise(testSupervisor(), []string{"/bin/sh", "-c", `sleep 0.1 & echo $! > "$1"; exit 0`, "sh", pidFile}, func(context.Context) {})
	if code != 0 {
		t.Fatalf("supervise() = %d; want 0", code)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	stat := filepath.Join("/proc", strings.TrimSpace(string(b)), "stat")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(stat); os.IsNotExist(err) {
			return // reaped
		}
		if time.Now().After(deadline) {
			s, _ := os.ReadFile(stat)
			t.Fatalf("the orphan was not reaped: %s", s)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func setChildSubreaper() error {
	const prSetChildSubreaper = 36
	_, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func TestExitCode(t *testing.T) {
	tests := []struct {
		ws   syscall.WaitStatus
		want int
	}{
		{0 << 8, 0},                   // exited 0
		{3 << 8, 3},                   // exited 3
		{syscall.WaitStatus(15), 0},   // SIGTERM
		{syscall.WaitStatus(2), 0},    // SIGINT
		{syscall.WaitStatus(9), 137},  // SIGKILL
		{syscall.WaitStatus(11), 139}, // SIGSEGV
	}
	for _, tt := range tests {
		if got := exitCode(tt.ws); got != tt.want {
			t.Errorf("exitCode(%#x) = %d; want %d", uint32(tt.ws), got, tt.want)
		}
	}
}

func TestSupervisePostStart(t *testing.T) {
	fastRestarts(t)
	dir := t.TempDir()
	started, pidFile, count := filepath.Join(dir, "started"), filepath.Join(dir, "pid"), filepath.Join(dir, "count")
	// The command notes every start and its pid, and then stays.
	hook := filepath.Join(dir, "hook")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho x >> "+started+"\necho $$ > "+pidFile+"\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	setPostStart(t, []string{hook})
	// The client waits for the command, exits with 1, and on its second
	// run with 0.
	script := `n=$(cat "$1" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$1"
while [ "$(wc -l < "$2" 2>/dev/null || echo 0)" -lt $n ]; do sleep 0.02; done
[ $n -ge 2 ] && exit 0
exit 1`
	code := supervise(testSupervisor(), []string{"/bin/sh", "-c", script, "sh", count, started}, func(context.Context) {})
	if code != 0 {
		t.Errorf("supervise() = %d; want 0", code)
	}
	if data, _ := os.ReadFile(started); strings.Count(string(data), "x") != 2 {
		t.Errorf("the command started %d times; want 2, once per start of the client", strings.Count(string(data), "x"))
	}
	// The last command is stopped with the client.
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	gone := func() bool {
		_, err := os.Stat("/proc/" + strings.TrimSpace(string(data)))
		return err != nil
	}
	for i := 0; i < 100 && !gone(); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if !gone() {
		t.Errorf("the command still runs after the client exited")
	}
}

func TestSupervisePostStartMissing(t *testing.T) {
	setPostStart(t, []string{"/nonexistent/command"})
	code := supervise(testSupervisor(), []string{"/bin/sh", "-c", "exit 0"}, func(context.Context) {})
	if code != 0 {
		t.Errorf("supervise() = %d; want 0: the client runs without the command", code)
	}
}

func TestWatchDisplayRestarts(t *testing.T) {
	fastRestarts(t)
	set := fakeDRM(t, map[string]string{"card1-HDMI-A-1": "connected", "card1-HDMI-A-2": "disconnected"})
	s := testSupervisor()
	stop := make(chan struct{})
	watched := make(chan struct{})
	go func() { watchDisplay(s, stop); close(watched) }()
	// Before the cleanup of fakeDRM puts the real directory back.
	defer func() { close(stop); <-watched }()
	count := filepath.Join(t.TempDir(), "count")
	// Every run stays until SIGTERM. The third run exits with 0 by itself.
	script := `n=$(cat "$1" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$1"
[ $n -ge 3 ] && exit 0
trap 'exit 7' TERM
while :; do sleep 0.02; done`
	done := make(chan int)
	go func() {
		done <- supervise(s, []string{"/bin/sh", "-c", script, "sh", count}, func(context.Context) {})
	}()
	runs := func() string {
		b, _ := os.ReadFile(count)
		return strings.TrimSpace(string(b))
	}
	waitRuns := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for runs() != want {
			if time.Now().After(deadline) {
				t.Fatalf("runs = %q; want %q", runs(), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitRuns("1")
	time.Sleep(50 * time.Millisecond) // the shell sets its trap
	set("card1-HDMI-A-2", "connected")
	waitRuns("2")
	time.Sleep(50 * time.Millisecond)
	set("card1-HDMI-A-1", "disconnected")
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("supervise() = %d; want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervise did not return")
	}
	if got := runs(); got != "3" {
		t.Errorf("runs = %q; want 3", got)
	}
}
