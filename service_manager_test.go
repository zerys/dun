package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRCServicePIDConfirmsSupervisorAndChild(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	runtimeDir := filepath.Join(root, "run")
	pidfile := filepath.Join(runtimeDir, "supervise-dun.pid")
	childPID := filepath.Join(runtimeDir, "openrc", "options", "dun", "child_pid")
	supervisor := filepath.Join(root, "supervise-daemon")
	writeFixture := func(file, data string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	writeFixture(pidfile, "24\n", 0600)
	writeFixture(childPID, "28\n", 0600)
	writeFixture(supervisor, "supervisor", 0700)
	children := filepath.Join(proc, "24", "task", "24", "children")
	writeFixture(children, "28 ", 0600)
	if err := os.Symlink(supervisor, filepath.Join(proc, "24", "exe")); err != nil {
		t.Fatal(err)
	}
	status := filepath.Join(proc, "28", "status")
	writeFixture(status, "Name:\tdun\nPPid:\t24\n", 0600)
	for _, useState := range []bool{true, false} {
		if !useState {
			if err := os.Remove(childPID); err != nil {
				t.Fatal(err)
			}
		}
		if pid, err := openRCServicePID(svcWeb, supervisor, runtimeDir, proc); err != nil || pid != 28 {
			t.Fatalf("PID resolver with service state %t: %d, %v", useState, pid, err)
		}
	}
	writeFixture(status, "Name:\tdun\nPPid:\t19\n", 0600)
	if _, err := openRCServicePID(svcWeb, supervisor, runtimeDir, proc); err == nil {
		t.Fatal("accepted an unrelated process")
	}
	writeFixture(status, "Name:\tdun\nPPid:\t24\n", 0600)
	writeFixture(children, "28 31 ", 0600)
	if _, err := openRCServicePID(svcWeb, supervisor, runtimeDir, proc); err == nil {
		t.Fatal("accepted ambiguous child processes")
	}
	if err := os.Chmod(pidfile, 0666); err != nil {
		t.Fatal(err)
	}
	if _, err := readOpenRCPID(pidfile); err == nil {
		t.Fatal("accepted a writable supervisor PID file")
	}
}
