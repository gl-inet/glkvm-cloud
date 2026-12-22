//go:build linux

package server

import (
	"os/exec"
	"testing"
	"time"
)

func TestReapChildrenCollectsExitedChildren(t *testing.T) {
	// Exited children nobody waits for, like the orphans PID 1 inherits.
	for i := 0; i < 3; i++ {
		if err := exec.Command("true").Start(); err != nil {
			t.Skipf("cannot start a child process: %v", err)
		}
	}

	reaped := 0
	for deadline := time.Now().Add(5 * time.Second); reaped < 3 && time.Now().Before(deadline); {
		reaped += reapChildren()
		time.Sleep(10 * time.Millisecond)
	}
	if reaped != 3 {
		t.Fatalf("reaped %d children, want 3", reaped)
	}

	if n := reapChildren(); n != 0 {
		t.Fatalf("reaped %d more with no child left, want 0", n)
	}
}

func TestReapChildrenLeavesRunningChildren(t *testing.T) {
	cmd := exec.Command("sleep", "5")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start a child process: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	if n := reapChildren(); n != 0 {
		t.Fatalf("reaped %d, but the only child is still running", n)
	}
}
