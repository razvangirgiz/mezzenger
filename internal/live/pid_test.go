package live

import (
	"os"
	"os/exec"
	"testing"
)

func TestPIDAlive(t *testing.T) {
	if !PIDAlive(os.Getpid()) {
		t.Fatal("this process is not alive")
	}
	if PIDAlive(0) || PIDAlive(-1) {
		t.Fatal("pid 0 reported alive")
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if PIDAlive(pid) {
		t.Fatalf("pid %d still alive after exit", pid)
	}
}
