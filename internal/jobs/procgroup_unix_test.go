//go:build darwin || linux

package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"filelab/internal/storage"
)

// TestRunnerKillsWholeProcessGroupOnTimeout checks point 2 of the review:
// exec.CommandContext only ever kills the process it started. The handler
// below starts a background sleep, then execs a long foreground sleep, so
// killing the leader (the exec'ed sleep) provably leaves the background
// sleep alive unless the whole process group is signalled.
func TestRunnerKillsWholeProcessGroupOnTimeout(t *testing.T) {
	// The pid file must live outside the job data directory: a recorded
	// failure removes that directory, and the test still needs the pid
	// after the job is closed. The child inherits the test process env
	// (the runner never sets cmd.Env), so an env var names the target.
	pidFile := filepath.Join(t.TempDir(), "sleep.pid")
	t.Setenv("FILELAB_TEST_SLEEP_PID", pidFile)

	handler := writeHandler(t, `
mkdir -p "$dir"
sleep 20 &
echo $! > "$FILELAB_TEST_SLEEP_PID"
exec sleep 30
`)
	// The timeout is generous (1.5 s) so slow process startup on a loaded
	// CI box cannot win the race against the script writing its pid file;
	// the detection side does not care: without a group kill the
	// background sleep would live until t+20 s, far beyond the 3 s
	// polling window below.
	h := newHarness(t, handler, func(c *Config) { c.JobTimeout = 1500 * time.Millisecond })
	job := h.createJob(t)

	runToIdle(t, h)

	got := h.waitForTerminal(t, job.ID)
	if got.State != storage.StateFailed || got.ErrorCode != CodeTimeout {
		t.Fatalf("job = %s/%s, want failed/%s", got.State, got.ErrorCode, CodeTimeout)
	}

	pid := readPid(t, pidFile)

	// The leader (foreground sleep) is gone, the job is closed; the
	// background sleep must follow within its own death window. Without a
	// group kill it would stay alive until roughly t+20s, well past the
	// ~3s below.
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return // gone: the group kill reached the descendant
		}
		if err != nil && !errors.Is(err, syscall.EPERM) {
			t.Fatalf("signal %d: unexpected error %v", pid, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("background sleep %d survived the job timeout: the process group was not killed", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// readPid waits briefly for the handler to record the background pid and
// parses it.
func readPid(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		payload, err := os.ReadFile(path)
		if err == nil {
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(payload)))
			if convErr != nil || pid <= 1 {
				t.Fatalf("pid file %q holds %q", path, payload)
			}
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("read %s: %v", path, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
