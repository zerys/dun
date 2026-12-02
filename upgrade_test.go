package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpgradeKeepsDirectAPITransportCompatible(t *testing.T) {
	config := filepath.Join(t.TempDir(), "user-api-https.json")
	old, next := mustUpgradeVersion(t, "1.1.5-podman.6"), mustUpgradeVersion(t, "1.1.5-podman.7")
	if err := checkUpgradeAPIVersion(old, config); err != nil {
		t.Fatalf("old binary should remain eligible without direct API settings: %v", err)
	}
	if err := os.WriteFile(config, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkUpgradeAPIVersion(old, config); err == nil {
		t.Fatal("old binary accepted despite direct API settings")
	}
	if err := checkUpgradeAPIVersion(next, config); err != nil {
		t.Fatalf("direct API settings should not change the transport compatibility floor: %v", err)
	}
}

func TestUpgradeRecognizesLegacyAndHelperVersionOutput(t *testing.T) {
	for _, raw := range []string{"1.1.5-podman.7", "1.1.5-podman.8", "1.1.5-helper.1-rc.1", "1.1.5-helper.1"} {
		want := mustUpgradeVersion(t, raw)
		got, err := parseUpgradeVersionOutput(productVersionLine(raw))
		if err != nil || got != want {
			t.Fatalf("version output for %s: %v, %v", raw, got, err)
		}
	}
	for _, output := range []string{"dun-helper 1.1.5-podman.8", "dun 1.1.5-helper.1", "dun-helper v1.1.5-helper.1", "dun-helper  1.1.5-helper.1"} {
		if _, err := parseUpgradeVersionOutput(output); err == nil {
			t.Fatalf("accepted incorrect version output %q", output)
		}
	}
}

func TestUpgradeMigratesThroughBridgeAndKeepsCurrentUserState(t *testing.T) {
	u, data, calls := testDunUpdater(t)
	legacy := mustUpgradeVersion(t, "1.1.5-podman.7")
	bridge := mustUpgradeVersion(t, upgradeBridgeTag)
	candidate := mustUpgradeVersion(t, "1.1.5-helper.1-rc.1")
	stable := mustUpgradeVersion(t, "1.1.5-helper.1")
	if err := os.WriteFile(u.backups.Binary, []byte(legacy.String()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkUpgradeBackupVersion(legacy, bridge, nil); err != nil {
		t.Fatalf("initial bridge rollback must remain available: %v", err)
	}
	current := legacy
	for _, next := range []upgradeVersion{bridge, candidate, stable} {
		stage := testUpgradeStage(t, u.backups, next.String())
		if err := u.switchBinary(stage, next, current, currentUpgradeManifest(next.String())); err != nil {
			t.Fatalf("upgrade %s to %s: %v", current.tag(), next.tag(), err)
		}
		assertUpgradeFile(t, data, `{"users":[{"enabled":true}]}`)
		current = next
	}
	if err := checkUpgradeBackupVersion(legacy, stable, nil); err == nil {
		t.Fatal("allowed a rollback that would leave a helper backup unreadable")
	}
	items, err := u.backups.list()
	if err != nil || len(items) != 2 || *calls != 3 {
		t.Fatalf("retained backups: %d, restarts: %d, error: %v", len(items), *calls, err)
	}
	if err := checkUpgradeBackupVersion(legacy, bridge, items); err == nil {
		t.Fatal("allowed an old rollback from a bridge with existing helper backups")
	}
	if err := checkUpgradeBackupVersion(bridge, stable, items); err != nil {
		t.Fatal(err)
	}
	const disabled = `{"users":[{"enabled":false}]}`
	if err := os.WriteFile(data, []byte(disabled), 0600); err != nil {
		t.Fatal(err)
	}
	stage, err := u.backups.read(items[0].ID)
	if err != nil || stage.Tag != candidate.tag() {
		t.Fatalf("missing the candidate rollback backup: %v", err)
	}
	file, err := stage.stage(u.backups)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.switchBinary(file, candidate, stable, currentUpgradeManifest(candidate.String())); err != nil {
		t.Fatal(err)
	}
	assertUpgradeFile(t, u.backups.Binary, candidate.String())
	assertUpgradeFile(t, data, disabled)
}

func TestUpgradePreservesCurrentDataAndBinaryOnlyRollback(t *testing.T) {
	u, data, calls := testDunUpdater(t)
	old, next := mustUpgradeVersion(t, "1.1.5-podman.6"), mustUpgradeVersion(t, "1.1.5-podman.7")
	stage := testUpgradeStage(t, u.backups, next.String())
	if err := u.switchBinary(stage, next, old, currentUpgradeManifest(next.String())); err != nil {
		t.Fatal(err)
	}
	assertUpgradeFile(t, u.backups.Binary, next.String())
	assertUpgradeFile(t, data, `{"users":[{"enabled":true}]}`)
	items, err := u.backups.list()
	if err != nil || len(items) != 1 || *calls != 1 {
		t.Fatalf("upgrade backup/restart: %v, %d", err, *calls)
	}
	if err := os.WriteFile(data, []byte(`{"users":[{"enabled":false}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	rollback, err := items[0].stage(u.backups)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.switchBinary(rollback, old, next, currentUpgradeManifest(old.String())); err != nil {
		t.Fatal(err)
	}
	assertUpgradeFile(t, u.backups.Binary, old.String())
	assertUpgradeFile(t, data, `{"users":[{"enabled":false}]}`)
	if *calls != 2 {
		t.Fatalf("restart count = %d", *calls)
	}
}

func TestUpgradeFailureRestoresBinaryAndClearsUnneededBackup(t *testing.T) {
	u, data, calls := testDunUpdater(t)
	old, next := mustUpgradeVersion(t, "1.1.5-podman.6"), mustUpgradeVersion(t, "1.1.5-podman.7")
	stage := testUpgradeStage(t, u.backups, next.String())
	u.health = func() error { return errors.New("temporary public WS check failure") }
	err := u.switchBinary(stage, next, old, currentUpgradeManifest(next.String()))
	if err == nil || !strings.Contains(err.Error(), "已回滚") || *calls != 2 {
		t.Fatalf("failed update: %v, restarts %d", err, *calls)
	}
	assertUpgradeFile(t, u.backups.Binary, old.String())
	assertUpgradeFile(t, data, `{"users":[{"enabled":true}]}`)
	if p, err := u.pending(); err != nil || p != nil {
		t.Fatalf("pending rollback left behind: %v", err)
	}
	if b, err := u.backups.list(); err != nil || len(b) != 0 {
		t.Fatalf("failed upgrade retained unnecessary backup: %v", err)
	}
}

func TestUpgradeLeavesPendingWhenDataDrifts(t *testing.T) {
	u, data, calls := testDunUpdater(t)
	old, next := mustUpgradeVersion(t, "1.1.5-podman.6"), mustUpgradeVersion(t, "1.1.5-podman.7")
	stage := testUpgradeStage(t, u.backups, next.String())
	u.health = func() error { return os.WriteFile(data, []byte(`{"schema":2,"users":[]}`), 0600) }
	err := u.switchBinary(stage, next, old, currentUpgradeManifest(next.String()))
	if err == nil || !strings.Contains(err.Error(), "阻止自动回退") || *calls != 1 {
		t.Fatalf("unexpected drift handling: %v, restarts %d", err, *calls)
	}
	assertUpgradeFile(t, u.backups.Binary, next.String())
	assertUpgradeFile(t, data, `{"schema":2,"users":[]}`)
	pending, err := u.pending()
	if err != nil || pending == nil {
		t.Fatalf("lost pending journal: %v", err)
	}
	if err := os.WriteFile(data, []byte(`{"users":[{"enabled":true}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	items, err := u.backups.list()
	if err != nil || len(items) != 1 || items[0].ID != pending.BackupID {
		t.Fatalf("lost immediate backup: %v", err)
	}
	if err := u.restoreInterrupted(&items[0]); err != nil {
		t.Fatal(err)
	}
	assertUpgradeFile(t, u.backups.Binary, old.String())
	if *calls != 2 {
		t.Fatalf("restart count = %d", *calls)
	}
}

func TestUpgradeRejectsDifferentCompatibilityBeforeWrites(t *testing.T) {
	u, data, calls := testDunUpdater(t)
	old, next := mustUpgradeVersion(t, "1.1.5-podman.6"), mustUpgradeVersion(t, "1.1.5-podman.7")
	stage := testUpgradeStage(t, u.backups, next.String())
	manifest := currentUpgradeManifest(next.String())
	manifest.UserSchema++
	if err := u.switchBinary(stage, next, old, manifest); err == nil || *calls != 0 {
		t.Fatalf("different schema accepted: %v", err)
	}
	assertUpgradeFile(t, u.backups.Binary, old.String())
	assertUpgradeFile(t, data, `{"users":[{"enabled":true}]}`)
	if _, err := os.Lstat(u.backups.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incompatible release created backup: %v", err)
	}
}

func testDunUpdater(t *testing.T) (dunUpdater, string, *int) {
	t.Helper()
	dir := t.TempDir()
	binary, data := filepath.Join(dir, "dun"), filepath.Join(dir, "users.json")
	if err := os.WriteFile(binary, []byte("1.1.5-podman.6"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(data, []byte(`{"users":[{"enabled":true}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	calls := new(int)
	u := dunUpdater{
		backups: upgradeBackupStore{Dir: filepath.Join(dir, "backups"), Binary: binary, Files: []upgradeBackupSource{{Path: data, Required: true}}},
		inspect: func(path string, want upgradeVersion) (upgradeManifest, error) {
			content, err := os.ReadFile(path)
			if err != nil || string(content) != want.String() {
				return upgradeManifest{}, errors.New("wrong candidate")
			}
			return currentUpgradeManifest(want.String()), nil
		},
		current: func() (upgradeVersion, error) {
			content, err := os.ReadFile(binary)
			if err != nil {
				return upgradeVersion{}, err
			}
			return parseUpgradeVersion(string(content))
		},
		restart: func() error { *calls++; return nil }, health: func() error { return nil }, rollbackHealth: func() error { return nil },
	}
	return u, data, calls
}

func mustUpgradeVersion(t *testing.T, raw string) upgradeVersion {
	t.Helper()
	parsed, err := parseUpgradeVersion(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func testUpgradeStage(t *testing.T, store upgradeBackupStore, version string) string {
	t.Helper()
	f, err := store.newStage()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(version); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return f.Name()
}

func assertUpgradeFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("unexpected file %s: %q, %v", filepath.Base(path), got, err)
	}
}
