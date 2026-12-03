package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestUpgradeBackupServicePaths(t *testing.T) {
	previous := initSys
	t.Cleanup(func() { initSys = previous })
	initSys = "systemd"
	systemd := systemUpgradeBackups()
	if !slices.Equal(systemd.DropIns, []string{"/etc/systemd/system/dun.service.d", "/etc/systemd/system/dun-sb.service.d"}) {
		t.Fatalf("systemd backup drop-ins changed: %v", systemd.DropIns)
	}
	initSys = "openrc"
	openrc := systemUpgradeBackups()
	if len(openrc.DropIns) != 0 {
		t.Fatalf("OpenRC backup includes drop-ins: %v", openrc.DropIns)
	}
	for _, path := range []string{"/etc/systemd/system/dun.service", "/etc/systemd/system/dun-sb.service"} {
		file := upgradeBackupSource{Path: path}
		if !slices.Contains(systemd.Files, file) || slices.Contains(openrc.Files, file) {
			t.Fatalf("unexpected systemd backup source %s", path)
		}
	}
	for _, path := range []string{"/etc/init.d/dun", "/etc/init.d/dun-sb", "/etc/conf.d/dun", "/etc/conf.d/dun-sb"} {
		file := upgradeBackupSource{Path: path}
		if !slices.Contains(openrc.Files, file) || slices.Contains(systemd.Files, file) {
			t.Fatalf("unexpected OpenRC backup source %s", path)
		}
	}
}

func TestUpgradeBackupRoundTripAndDataIsolation(t *testing.T) {
	store, config, optional := testUpgradeBackupStore(t)
	if err := store.checkSpace(8 << 20); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(store.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("disk preflight modified the backup location")
	}
	original := "installed-binary"
	backup, err := store.create("v1.1.5-podman.5")
	if err != nil {
		t.Fatal(err)
	}
	if backup.Created.IsZero() || backup.Size != int64(len(original)) || backup.Mode != 0751 {
		t.Fatal("backup did not capture binary size, mode and date")
	}
	backupDir := filepath.Dir(backup.Binary)
	for path, mode := range map[string]os.FileMode{
		store.Dir: 0700, backupDir: 0700, backup.Binary: 0600, filepath.Join(backupDir, upgradeBackupManifest): 0600,
	} {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != mode {
			t.Fatalf("backup mode of %s: %v", filepath.Base(path), err)
		}
	}
	if err := store.verifyDataUnchanged(backup); err != nil {
		t.Fatal(err)
	}
	for _, item := range backup.Files {
		if !item.Present {
			continue
		}
		fi, err := os.Stat(filepath.Join(backupDir, item.Name))
		if err != nil || fi.Mode().Perm() != 0600 {
			t.Fatal("backup configuration was not protected")
		}
	}
	writeTestUpgradeFile(t, config, "new-live-state", 0600)
	if err := store.verifyDataUnchanged(backup); err == nil {
		t.Fatal("did not detect modified live settings")
	}
	writeTestUpgradeFile(t, config, "initial-state", 0600)
	writeTestUpgradeFile(t, optional, "created later", 0600)
	if err := store.verifyDataUnchanged(backup); err == nil {
		t.Fatal("did not detect previously absent settings file")
	}
	newBinary, err := store.newStage()
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := newBinary.WriteString("new-binary")
	if err := errors.Join(writeErr, newBinary.Close()); err != nil {
		t.Fatal(err)
	}
	if err := store.activate(newBinary.Name()); err != nil {
		t.Fatal(err)
	}
	assertUpgradeBackupFile(t, store.Binary, "new-binary", 0751)
	stage, err := backup.stage(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.activate(stage); err != nil {
		t.Fatal(err)
	}
	assertUpgradeBackupFile(t, store.Binary, original, 0751)
	assertUpgradeBackupFile(t, backup.Binary, original, 0600)
	assertUpgradeBackupFile(t, optional, "created later", 0600)
}

func TestUpgradeBackupRejectsUnsafeSourcesAndTampering(t *testing.T) {
	store, config, _ := testUpgradeBackupStore(t)
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(store.Binary, config); err != nil {
		t.Fatal(err)
	}
	if err := store.checkSpace(1); err == nil {
		t.Fatal("preflight accepted a symlink")
	}
	if _, err := store.create("v1.1.5-podman.5"); err == nil {
		t.Fatal("backup accepted a symlink")
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	writeTestUpgradeFile(t, config, "initial-state", 0600)
	backup, err := store.create("v1.1.5-podman.5")
	if err != nil {
		t.Fatal(err)
	}
	writeTestUpgradeFile(t, backup.Binary, "altered---binary", 0600)
	if _, err := backup.stage(store); err == nil {
		t.Fatal("staged a modified same-length backup binary")
	}
	if err := store.activate(config); err == nil {
		t.Fatal("activated a file outside the installation directory")
	}
	if err := store.checkSpace(upgradeBackupBinaryMax + 1); err == nil {
		t.Fatal("accepted overlarge candidate")
	}
}

func TestUpgradeBackupPrunesOnlyOwnCompletedHistory(t *testing.T) {
	store, _, _ := testUpgradeBackupStore(t)
	if err := store.ensureDirectory(); err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(store.Dir, ".pending-1-1")
	if err := os.Mkdir(partial, 0700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(store.Dir, "unrelated")
	writeTestUpgradeFile(t, other, "leave untouched", 0600)
	var created []upgradeBackup
	for _, tag := range []string{"v1.1.5-podman.5", "v1.1.5-podman.6", "v1.1.5-podman.7"} {
		item, err := store.create(tag)
		if err != nil {
			t.Fatal(err)
		}
		created = append(created, *item)
	}
	if err := store.prune(2); err != nil {
		t.Fatal(err)
	}
	items, err := store.list()
	if err != nil || len(items) != 2 || items[0].ID != created[2].ID || items[1].ID != created[1].ID {
		t.Fatalf("unexpected retained history: %v", err)
	}
	if _, err := os.Lstat(partial); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unpublished partial backup still present")
	}
	assertUpgradeBackupFile(t, other, "leave untouched", 0600)
	if err := store.discard("../unrelated"); err == nil {
		t.Fatal("accepted a path instead of a backup identifier")
	}
}

func TestUpgradeBackupStageCleanupLeavesUnexpectedFiles(t *testing.T) {
	store, _, _ := testUpgradeBackupStore(t)
	legitimate, err := store.newStage()
	if err != nil {
		t.Fatal(err)
	}
	if err := legitimate.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(store.Binary)
	link := filepath.Join(dir, ".dun-upgrade-101")
	if err := os.Symlink(store.Binary, link); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, ".dun-upgrade-words")
	writeTestUpgradeFile(t, other, "keep", 0700)
	insecure := filepath.Join(dir, ".dun-upgrade-102")
	writeTestUpgradeFile(t, insecure, "keep", 0777)
	directory := filepath.Join(dir, ".dun-upgrade-103")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.cleanStages(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(legitimate.Name()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("abandoned stage was not removed")
	}
	for _, path := range []string{store.Binary, link, other, insecure, directory} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("removed an unexpected object: %v", err)
		}
	}
}

func TestUpgradeBackupSpaceAccountsForSharedAndSeparateMounts(t *testing.T) {
	const install, backup = 20 << 20, 10 << 20
	for _, tc := range []struct {
		name                string
		binSpace, dataSpace uint64
		shared, enough      bool
	}{
		{"both requirements fit on shared mount", install + backup, install + backup, true, true},
		{"shared mount cannot count free bytes twice", install + backup - 1, install + backup - 1, true, false},
		{"separate mounts reserve their own margin", install, backup + upgradeSpaceMargin, false, true},
		{"separate backup mount is full", install, backup, false, false},
		{"separate install mount lacks rollback space", install - 1, backup + upgradeSpaceMargin, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkUpgradeCapacity(tc.binSpace, tc.dataSpace, install, backup, tc.shared); (err == nil) != tc.enough {
				t.Fatalf("unexpected disk decision: %v", err)
			}
		})
	}
}

func testUpgradeBackupStore(t *testing.T) (upgradeBackupStore, string, string) {
	t.Helper()
	dir := t.TempDir()
	binDir, dataDir, dropIn := filepath.Join(dir, "bin"), filepath.Join(dir, "data"), filepath.Join(dir, "service.d")
	for _, path := range []string{binDir, dataDir, dropIn} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(binDir, "dun")
	config, optional := filepath.Join(dataDir, "state.json"), filepath.Join(dataDir, "users.json")
	writeTestUpgradeFile(t, binary, "installed-binary", 0751)
	writeTestUpgradeFile(t, config, "initial-state", 0600)
	writeTestUpgradeFile(t, filepath.Join(dropIn, "90-origin.conf"), "[Service]\n", 0644)
	return upgradeBackupStore{Dir: filepath.Join(dataDir, "backups"), Binary: binary,
		Files: []upgradeBackupSource{{config, true}, {optional, false}}, DropIns: []string{dropIn}}, config, optional
}

func writeTestUpgradeFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func assertUpgradeBackupFile(t *testing.T, path, want string, mode os.FileMode) {
	t.Helper()
	blob, err := os.ReadFile(path)
	stat, statErr := os.Stat(path)
	if err != nil || statErr != nil || string(blob) != want || stat.Mode().Perm() != mode {
		t.Fatalf("%s contents or permissions mismatch: %v %v", filepath.Base(path), err, statErr)
	}
}
