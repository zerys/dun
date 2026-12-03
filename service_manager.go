package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func serviceManagerReady() bool {
	switch initSys {
	case "systemd":
		return have("systemctl") && isDir("/run/systemd/system")
	case "openrc":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return have("rc-service") && exec.CommandContext(ctx, "rc-status", "--runlevel").Run() == nil
	}
	return false
}

func managedServiceAction(ctx context.Context, action, name string) error {
	switch initSys {
	case "systemd":
		if action == "restart" || action == "start" {
			// Repeated changes can hit systemd's service start limit.
			_ = exec.CommandContext(ctx, "systemctl", "reset-failed", name).Run()
		}
		return exec.CommandContext(ctx, "systemctl", action, name).Run()
	case "openrc":
		return exec.CommandContext(ctx, "rc-service", name, action).Run()
	}
	return errors.New("没有运行中的 systemd 或 OpenRC")
}

func restartManagedService(ctx context.Context, name string) error {
	return managedServiceAction(ctx, "restart", name)
}

func reloadManagedServices(ctx context.Context) error {
	if initSys == "systemd" {
		return exec.CommandContext(ctx, "systemctl", "daemon-reload").Run()
	}
	return nil // OpenRC reads its configuration on every service action.
}

func managedServiceBackupFiles() (files, dropins []string) {
	if initSys == "openrc" {
		return []string{"/etc/init.d/dun", "/etc/init.d/dun-sb", "/etc/conf.d/dun", "/etc/conf.d/dun-sb"}, nil
	}
	return []string{"/etc/systemd/system/dun.service", "/etc/systemd/system/dun-sb.service"},
		[]string{"/etc/systemd/system/dun.service.d", "/etc/systemd/system/dun-sb.service.d"}
}

func managedServicePID(name string) (int, error) {
	if name != svcWeb && name != svcBox {
		return 0, errors.New("无效的 dun 服务名称")
	}
	switch initSys {
	case "systemd":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "systemctl", "show", "--property=MainPID", "--value", name+".service").Output()
		if err == nil {
			return parseServicePID(string(out))
		}
	case "openrc":
		supervisor, err := exec.LookPath("supervise-daemon")
		if err == nil {
			return openRCServicePID(name, supervisor, "/var/run", "/proc")
		}
	}
	return 0, errors.New("无法确认 dun 服务进程")
}

func parseServicePID(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	pid, err := strconv.Atoi(raw)
	if err != nil || pid <= 1 || strconv.Itoa(pid) != raw {
		return 0, errors.New("无法确认 dun 服务进程")
	}
	return pid, nil
}

// OpenRC's PID file identifies supervise-daemon. Its child is the service
// whose executable and environment must be checked, including after a respawn.
func openRCServicePID(name, supervisor, runDir, proc string) (int, error) {
	errIdentity := errors.New("无法确认 OpenRC 监督进程及服务进程")
	pidfile := filepath.Join(runDir, "supervise-"+name+".pid")
	pid, err := readOpenRCPID(pidfile)
	if err != nil {
		return 0, errIdentity
	}
	supervisorProcess := filepath.Join(proc, strconv.Itoa(pid))
	active, err := os.Stat(filepath.Join(supervisorProcess, "exe"))
	installed, installErr := os.Stat(supervisor)
	if err != nil || installErr != nil || !os.SameFile(active, installed) {
		return 0, errIdentity
	}
	child, err := readOpenRCPID(filepath.Join(runDir, "openrc", "options", name, "child_pid"))
	if err != nil {
		// Older OpenRC releases do not store the child in the service state.
		children, readErr := os.ReadFile(filepath.Join(supervisorProcess, "task", strconv.Itoa(pid), "children"))
		if readErr != nil {
			return 0, errIdentity
		}
		child, err = parseServicePID(string(children))
		if err != nil {
			return 0, errIdentity
		}
	}
	status, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(child), "status"))
	if err != nil || !openRCProcessHasParent(string(status), pid) {
		return 0, errIdentity
	}
	if current, err := readOpenRCPID(pidfile); err != nil || current != pid {
		return 0, errIdentity
	}
	return child, nil
}

func readOpenRCPID(path string) (int, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || !natOriginFileOwnedByCurrentUser(info) || info.Size() > 32 {
		return 0, errors.New("OpenRC 进程记录的归属或文件权限不安全")
	}
	raw, err := io.ReadAll(io.LimitReader(file, 33))
	if err != nil || len(raw) > 32 {
		return 0, errors.New("无法读取 OpenRC 进程记录")
	}
	return parseServicePID(string(raw))
}

func openRCProcessHasParent(status string, parent int) bool {
	for line := range strings.SplitSeq(status, "\n") {
		if raw, found := strings.CutPrefix(line, "PPid:"); found {
			pid, err := parseServicePID(raw)
			return err == nil && pid == parent
		}
	}
	return false
}
