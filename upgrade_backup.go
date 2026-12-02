package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	upgradeBackupBinaryName = "dun"
	upgradeBackupManifest   = "manifest.json"
	upgradeBackupBinaryMax  = 64 << 20
	upgradeBackupFileMax    = 16 << 20
	upgradeBackupDataMax    = 32 << 20
	upgradeBackupFileCount  = 64
	upgradeSpaceMargin      = 4 << 20
	upgradeStagePrefix      = ".dun-upgrade-"
)

var (
	upgradeBackupIDPattern = regexp.MustCompile(`^backup-[0-9]{1,19}-[0-9]{1,10}$`)
	upgradeStagePattern    = regexp.MustCompile(`^\.dun-upgrade-[0-9]{1,10}$`)
)

type upgradeBackupStore struct {
	Dir, Binary string
	Files       []upgradeBackupSource
	DropIns     []string
}

type upgradeBackupSource struct {
	Path     string
	Required bool
}

type upgradeBackup struct {
	ID      string              `json:"id"`
	Tag     string              `json:"tag"`
	Binary  string              `json:"-"`
	SHA256  string              `json:"sha256"`
	Created time.Time           `json:"created"`
	Size    int64               `json:"size"`
	Mode    os.FileMode         `json:"mode"`
	Files   []upgradeBackupFile `json:"files"`
}

type upgradeBackupFile struct {
	Path    string `json:"path"`
	Name    string `json:"name,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	Size    int64  `json:"size,omitempty"`
	Present bool   `json:"present"`
}

func systemUpgradeBackups() upgradeBackupStore {
	nat := defaultNATOriginLocalPaths()
	return upgradeBackupStore{
		Dir: filepath.Join(baseDir, "upgrade-backups"), Binary: selfPath,
		Files: []upgradeBackupSource{
			{statePath, true}, {sbConf, true}, {userRegistryPath, false}, {userAPIDigestFile, false}, {userAPIHTTPSPath, false},
			{cfPath, false}, {nat.Environment, false}, {nat.Backup, false}, {nat.Cert, false}, {nat.Key, false},
			{certFile, false}, {keyFile, false}, {acmeKeyPath, false}, {customPath, false}, {linksPath, false},
			{"/etc/systemd/system/dun.service", false}, {"/etc/systemd/system/dun-sb.service", false},
		},
		DropIns: []string{"/etc/systemd/system/dun.service.d", "/etc/systemd/system/dun-sb.service.d"},
	}
}

func (store upgradeBackupStore) sources() ([]upgradeBackupSource, error) {
	sources := slices.Clone(store.Files)
	for _, dir := range store.DropIns {
		d, err := openUpgradeDirectory(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		names, readErr := d.Readdirnames(upgradeBackupFileCount + 1)
		closeErr := d.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if len(names) > upgradeBackupFileCount {
			return nil, errors.New("systemd drop-in 数量超过备份上限")
		}
		for _, name := range names {
			if strings.HasSuffix(name, ".conf") {
				sources = append(sources, upgradeBackupSource{Path: filepath.Join(dir, name), Required: true})
			}
		}
	}
	if len(sources) > upgradeBackupFileCount {
		return nil, errors.New("升级配置文件数量超过备份上限")
	}
	slices.SortFunc(sources, func(left, right upgradeBackupSource) int { return strings.Compare(left.Path, right.Path) })
	return sources, nil
}

func (store upgradeBackupStore) checkSpace(candidateSize int64) error {
	if candidateSize <= 0 || candidateSize > upgradeBackupBinaryMax {
		return errors.New("更新二进制大小超出支持范围")
	}
	binary, info, err := openUpgradeRegular(store.Binary)
	if err != nil {
		return fmt.Errorf("无法检查现有 dun 二进制：%w", err)
	}
	binary.Close()
	if info.Size() <= 0 || info.Size() > upgradeBackupBinaryMax || info.Mode().Perm()&0100 == 0 {
		return errors.New("现有 dun 二进制大小或权限不受支持")
	}
	sources, err := store.sources()
	if err != nil {
		return err
	}
	var settingsSize int64
	for _, source := range sources {
		file, stat, err := openUpgradeRegular(source.Path)
		if errors.Is(err, os.ErrNotExist) && !source.Required {
			continue
		}
		if err != nil {
			return err
		}
		file.Close()
		settingsSize += stat.Size()
		if stat.Size() > upgradeBackupFileMax || settingsSize > upgradeBackupDataMax {
			return errors.New("升级配置文件大小超过备份上限")
		}
	}
	binSpace, binDev, err := upgradeDiskSpace(filepath.Dir(store.Binary))
	if err != nil {
		return fmt.Errorf("无法检查二进制目录可用空间：%w", err)
	}
	backupSpace, backupDev, err := upgradeDiskSpace(store.Dir)
	if errors.Is(err, os.ErrNotExist) {
		backupSpace, backupDev, err = upgradeDiskSpace(filepath.Dir(store.Dir))
	}
	if err != nil {
		return fmt.Errorf("无法检查备份目录可用空间：%w", err)
	}
	installNeed := uint64(candidateSize + info.Size() + upgradeSpaceMargin)
	backupNeed := uint64(info.Size() + settingsSize)
	return checkUpgradeCapacity(binSpace, backupSpace, installNeed, backupNeed, binDev == backupDev)
}

func checkUpgradeCapacity(binSpace, backupSpace, installNeed, backupNeed uint64, sameFilesystem bool) error {
	if sameFilesystem {
		if min(binSpace, backupSpace) < installNeed+backupNeed {
			return fmt.Errorf("磁盘空间不足，替换、备份及回退至少需要 %d MiB 可用空间", upgradeMiB(installNeed+backupNeed))
		}
	} else if binSpace < installNeed || backupSpace < backupNeed+upgradeSpaceMargin {
		return fmt.Errorf("磁盘空间不足，二进制目录至少需要 %d MiB，备份目录至少需要 %d MiB", upgradeMiB(installNeed), upgradeMiB(backupNeed+upgradeSpaceMargin))
	}
	return nil
}

func upgradeMiB(bytes uint64) uint64 { return (bytes + (1 << 20) - 1) >> 20 }

func upgradeDiskSpace(path string) (bytes, dev uint64, err error) {
	d, err := openUpgradeDirectory(path)
	if err != nil {
		return 0, 0, err
	}
	defer d.Close()
	var disk unix.Statfs_t
	var status unix.Stat_t
	if err = unix.Fstatfs(int(d.Fd()), &disk); err != nil {
		return 0, 0, err
	}
	if err = unix.Fstat(int(d.Fd()), &status); err != nil {
		return 0, 0, err
	}
	if disk.Bsize <= 0 || disk.Bavail > ^uint64(0)/uint64(disk.Bsize) {
		return 0, 0, errors.New("文件系统可用空间无效")
	}
	return disk.Bavail * uint64(disk.Bsize), uint64(status.Dev), nil
}

func (store upgradeBackupStore) create(tag string) (*upgradeBackup, error) {
	if _, err := parseUpgradeBackupVersion(tag); err != nil {
		return nil, err
	}
	if err := store.ensureDirectory(); err != nil {
		return nil, err
	}
	if err := store.cleanUnpublishedBackups(); err != nil {
		return nil, err
	}
	sources, err := store.sources()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	pending, err := os.MkdirTemp(store.Dir, fmt.Sprintf(".pending-%d-", now.UnixNano()))
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(pending)
	if err := os.Chmod(pending, 0700); err != nil {
		return nil, err
	}
	id := "backup-" + strings.TrimPrefix(filepath.Base(pending), ".pending-")
	manifest := &upgradeBackup{ID: id, Tag: tag, Created: now}
	file, info, err := openUpgradeRegular(store.Binary)
	if err != nil {
		return nil, err
	}
	manifest.Mode = info.Mode().Perm()
	if manifest.Mode&0100 == 0 || info.Size() <= 0 {
		file.Close()
		return nil, errors.New("当前二进制缺少执行权限或内容")
	}
	manifest.SHA256, manifest.Size, err = copyUpgradeBackupFile(file, filepath.Join(pending, upgradeBackupBinaryName), info.Size(), upgradeBackupBinaryMax)
	if err != nil {
		return nil, err
	}
	var total int64
	for i, source := range sources {
		entry := upgradeBackupFile{Path: source.Path}
		file, stat, err := openUpgradeRegular(source.Path)
		if errors.Is(err, os.ErrNotExist) && !source.Required {
			manifest.Files = append(manifest.Files, entry)
			continue
		}
		if err != nil {
			return nil, err
		}
		entry.Present = true
		entry.Name = fmt.Sprintf("config-%02d", i)
		entry.SHA256, entry.Size, err = copyUpgradeBackupFile(file, filepath.Join(pending, entry.Name), stat.Size(), upgradeBackupFileMax)
		if err != nil {
			return nil, err
		}
		total += entry.Size
		if total > upgradeBackupDataMax {
			return nil, errors.New("升级配置文件总大小超过备份上限")
		}
		manifest.Files = append(manifest.Files, entry)
	}
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeNATOriginFile(filepath.Join(pending, upgradeBackupManifest), encoded, 0600); err != nil {
		return nil, err
	}
	final := filepath.Join(store.Dir, id)
	if err := os.Rename(pending, final); err != nil {
		return nil, err
	}
	if err := syncNATOriginDirectory(store.Dir); err != nil {
		return nil, err
	}
	manifest.Binary = filepath.Join(final, upgradeBackupBinaryName)
	return manifest, nil
}

func (store upgradeBackupStore) cleanUnpublishedBackups() error {
	dir, err := openUpgradePrivateDirectory(store.Dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	changed := false
	for _, name := range names {
		suffix, found := strings.CutPrefix(name, ".pending-")
		if !found || !upgradeBackupIDPattern.MatchString("backup-"+suffix) {
			continue
		}
		path := filepath.Join(store.Dir, name)
		pending, err := openUpgradePrivateDirectory(path)
		if err != nil {
			return err
		}
		pending.Close()
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		return dir.Sync()
	}
	return nil
}

func (store upgradeBackupStore) ensureDirectory() error {
	parent, err := openUpgradeDirectory(filepath.Dir(store.Dir))
	if err != nil {
		return err
	}
	defer parent.Close()
	err = unix.Mkdirat(int(parent.Fd()), filepath.Base(store.Dir), 0700)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err == nil {
		if err := unix.Fchmodat(int(parent.Fd()), filepath.Base(store.Dir), 0700, 0); err != nil {
			return err
		}
	}
	d, err := openUpgradePrivateDirectory(store.Dir)
	if err != nil {
		return err
	}
	d.Close()
	return parent.Sync()
}

func (store upgradeBackupStore) list() ([]upgradeBackup, error) {
	d, err := openUpgradePrivateDirectory(store.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return nil, err
	}
	var backups []upgradeBackup
	for _, name := range names {
		if !upgradeBackupIDPattern.MatchString(name) {
			continue
		}
		backup, err := store.read(name)
		if err != nil {
			return nil, err
		}
		backups = append(backups, *backup)
	}
	slices.SortFunc(backups, func(left, right upgradeBackup) int { return right.Created.Compare(left.Created) })
	return backups, nil
}

func (store upgradeBackupStore) read(id string) (*upgradeBackup, error) {
	if !upgradeBackupIDPattern.MatchString(id) {
		return nil, errors.New("升级备份 ID 无效")
	}
	dir := filepath.Join(store.Dir, id)
	d, err := openUpgradePrivateDirectory(dir)
	if err != nil {
		return nil, err
	}
	d.Close()
	file, stat, err := openUpgradeRegular(filepath.Join(dir, upgradeBackupManifest))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if stat.Mode().Perm() != 0600 || stat.Size() > 64<<10 {
		return nil, errors.New("升级备份清单权限或大小不正确")
	}
	var item upgradeBackup
	decoder := json.NewDecoder(io.LimitReader(file, 64<<10))
	if decoder.Decode(&item) != nil || decoder.Decode(new(any)) != io.EOF ||
		item.ID != id || item.Tag == "" || item.Created.IsZero() || item.Size <= 0 || item.Size > upgradeBackupBinaryMax ||
		item.Mode&0100 == 0 || item.Mode != item.Mode.Perm() || !validUpgradeBackupDigest(item.SHA256) || len(item.Files) > upgradeBackupFileCount {
		return nil, errors.New("升级备份清单无效")
	}
	if _, err := parseUpgradeBackupVersion(item.Tag); err != nil {
		return nil, errors.New("升级备份清单版本无效")
	}
	item.Binary = filepath.Join(dir, upgradeBackupBinaryName)
	for i, entry := range item.Files {
		if !filepath.IsAbs(entry.Path) || entry.Path != filepath.Clean(entry.Path) ||
			i > 0 && item.Files[i-1].Path >= entry.Path ||
			entry.Present && (entry.Name != fmt.Sprintf("config-%02d", i) || entry.Size < 0 || entry.Size > upgradeBackupFileMax || !validUpgradeBackupDigest(entry.SHA256)) ||
			!entry.Present && (entry.Name != "" || entry.Size != 0 || entry.SHA256 != "") {
			return nil, errors.New("升级备份配置索引无效")
		}
	}
	return &item, nil
}

func validUpgradeBackupDigest(digest string) bool {
	if len(digest) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func (store upgradeBackupStore) prune(keep int) error {
	if keep < 1 || keep > 2 {
		return errors.New("升级备份保留数量无效")
	}
	backups, err := store.list()
	if err != nil || len(backups) <= keep {
		return err
	}
	for _, backup := range backups[:keep] {
		if err := backup.verifyBinary(); err != nil {
			return err
		}
	}
	for _, backup := range backups[keep:] {
		if err := store.discard(backup.ID); err != nil {
			return err
		}
	}
	return nil
}

func (backup *upgradeBackup) verifyBinary() error {
	file, stat, err := openUpgradeRegular(backup.Binary)
	if err != nil {
		return err
	}
	if stat.Mode().Perm() != 0600 || stat.Size() != backup.Size {
		file.Close()
		return errors.New("升级备份二进制权限或大小不正确")
	}
	sum, _, err := hashUpgradeFile(io.Discard, file, backup.Size, upgradeBackupBinaryMax)
	if err != nil || sum != backup.SHA256 {
		return errors.New("升级备份二进制的 SHA256 校验失败")
	}
	return nil
}

func (store upgradeBackupStore) discard(id string) error {
	if _, err := store.read(id); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(store.Dir, id)); err != nil {
		return err
	}
	return syncNATOriginDirectory(store.Dir)
}

func (store upgradeBackupStore) verifyDataUnchanged(backup *upgradeBackup) error {
	sources, err := store.sources()
	if err != nil {
		return err
	}
	if len(sources) != len(backup.Files) {
		return errors.New("升级过程中本地配置文件列表已变更")
	}
	for i, source := range sources {
		expected := backup.Files[i]
		if expected.Path != source.Path {
			return errors.New("升级过程中本地配置文件列表已变更")
		}
		file, stat, err := openUpgradeRegular(source.Path)
		if errors.Is(err, os.ErrNotExist) && !expected.Present {
			continue
		}
		if err != nil {
			return fmt.Errorf("无法核对升级前配置 %s", filepath.Base(source.Path))
		}
		sum, size, err := hashUpgradeFile(io.Discard, file, stat.Size(), upgradeBackupFileMax)
		if err != nil || !expected.Present || size != expected.Size || sum != expected.SHA256 {
			return fmt.Errorf("升级过程中本地配置发生变化 %s", filepath.Base(source.Path))
		}
	}
	return nil
}

func (store upgradeBackupStore) newStage() (*os.File, error) {
	dir := filepath.Dir(store.Binary)
	d, err := openUpgradeDirectory(dir)
	if err != nil {
		return nil, err
	}
	d.Close()
	f, err := os.CreateTemp(dir, upgradeStagePrefix)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0700); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}

// The caller must hold the upgrade lock and have no live staging file.
func (store upgradeBackupStore) cleanStages() error {
	path := filepath.Dir(store.Binary)
	dir, err := openUpgradeDirectory(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	changed := false
	for {
		names, err := dir.Readdirnames(64)
		for _, name := range names {
			if !upgradeStagePattern.MatchString(name) {
				continue
			}
			file, info, err := openUpgradeRegular(filepath.Join(path, name))
			if err != nil {
				continue
			}
			file.Close()
			if !natOriginFileOwnedByCurrentUser(info) || info.Mode().Perm()&0100 == 0 {
				continue
			}
			if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil {
				return err
			}
			changed = true
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	if changed {
		return dir.Sync()
	}
	return nil
}

func (backup *upgradeBackup) stage(store upgradeBackupStore) (string, error) {
	item, err := store.read(backup.ID)
	if err != nil {
		return "", err
	}
	if backup.Tag != item.Tag || backup.SHA256 != item.SHA256 || backup.Size != item.Size {
		return "", errors.New("升级备份资料已更改")
	}
	src, stat, err := openUpgradeRegular(item.Binary)
	if err != nil {
		return "", err
	}
	if stat.Mode().Perm() != 0600 || stat.Size() != item.Size {
		src.Close()
		return "", errors.New("升级备份二进制权限或大小不正确")
	}
	f, err := store.newStage()
	if err != nil {
		src.Close()
		return "", err
	}
	sum, _, copyErr := hashUpgradeFile(f, src, stat.Size(), upgradeBackupBinaryMax)
	err = errors.Join(copyErr, f.Sync(), f.Close())
	if err != nil || sum != item.SHA256 {
		os.Remove(f.Name())
		return "", errors.New("升级备份二进制的 SHA256 校验失败")
	}
	return f.Name(), nil
}

func (store upgradeBackupStore) activate(stage string) error {
	dir := filepath.Dir(store.Binary)
	if filepath.Dir(stage) != dir || !upgradeStagePattern.MatchString(filepath.Base(stage)) {
		return errors.New("待替换二进制不在安装目录内")
	}
	parent, err := openUpgradeDirectory(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	installed, info, err := openUpgradeRegular(store.Binary)
	if err != nil {
		return err
	}
	defer installed.Close()
	var owner unix.Stat_t
	if err := unix.Fstat(int(installed.Fd()), &owner); err != nil {
		return err
	}
	f, stageInfo, err := openUpgradeRegular(stage)
	if err != nil {
		return err
	}
	defer f.Close()
	if stageInfo.Size() <= 0 || stageInfo.Size() > upgradeBackupBinaryMax || info.Mode().Perm()&0100 == 0 {
		return errors.New("候选二进制或当前安装权限无效")
	}
	var stageOwner unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &stageOwner); err != nil {
		return err
	}
	if (stageOwner.Uid != owner.Uid || stageOwner.Gid != owner.Gid) && f.Chown(int(owner.Uid), int(owner.Gid)) != nil {
		return errors.New("无法保留已安装二进制的归属")
	}
	if err := f.Chmod(info.Mode().Perm()); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	fd := int(parent.Fd())
	if err := unix.Renameat(fd, filepath.Base(stage), fd, filepath.Base(store.Binary)); err != nil {
		return err
	}
	return parent.Sync()
}

func copyUpgradeBackupFile(source *os.File, path string, size, maxSize int64) (string, int64, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		source.Close()
		return "", 0, err
	}
	if err := f.Chmod(0600); err != nil {
		source.Close()
		f.Close()
		return "", 0, err
	}
	sum, copied, err := hashUpgradeFile(f, source, size, maxSize)
	return sum, copied, errors.Join(err, f.Sync(), f.Close())
}

func hashUpgradeFile(dest io.Writer, source *os.File, size, maxSize int64) (string, int64, error) {
	defer source.Close()
	if size < 0 || size > maxSize {
		return "", 0, errors.New("升级备份文件大小超出上限")
	}
	initial, err := source.Stat()
	if err != nil || initial.Size() != size {
		return "", 0, errors.New("读取时升级文件发生变化")
	}
	hash := sha256.New()
	copied, err := io.Copy(io.MultiWriter(dest, hash), io.LimitReader(source, size+1))
	if err != nil {
		return "", 0, err
	}
	final, err := source.Stat()
	if err != nil || copied != size || final.Size() != size || !final.ModTime().Equal(initial.ModTime()) {
		return "", 0, errors.New("读取时升级文件发生变化")
	}
	return hex.EncodeToString(hash.Sum(nil)), copied, nil
}

func openUpgradePrivateDirectory(path string) (*os.File, error) {
	d, err := openUpgradeDirectory(path)
	if err != nil {
		return nil, err
	}
	info, err := d.Stat()
	if err != nil || info.Mode().Perm() != 0700 || !natOriginFileOwnedByCurrentUser(info) {
		d.Close()
		return nil, errors.New("升级备份目录必须由当前用户拥有且权限为 0700")
	}
	return d, nil
}

// Walk the directory chain using descriptors so no path component can be a symlink.
func openUpgradeDirectory(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || path != filepath.Clean(path) {
		return nil, errors.New("升级目录路径无效")
	}
	const flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_DIRECTORY
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		if name == "" {
			continue
		}
		next, err := unix.Openat(fd, name, flags, 0)
		unix.Close(fd)
		if err != nil {
			return nil, fmt.Errorf("无法打开升级目录 %s：%w", path, err)
		}
		fd = next
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil || !trustedUpgradeOwner(stat.Uid) || stat.Mode&0022 != 0 && (stat.Uid != 0 || stat.Mode&01000 == 0) {
			unix.Close(fd)
			return nil, fmt.Errorf("升级目录 %s 的归属或权限不安全", path)
		}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func openUpgradeRegular(path string) (*os.File, os.FileInfo, error) {
	dir, err := openUpgradeDirectory(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(path), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("无法打开升级文件 %s：%w", filepath.Base(path), err)
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	var stat unix.Stat_t
	if err != nil || unix.Fstat(fd, &stat) != nil || !info.Mode().IsRegular() || !trustedUpgradeOwner(stat.Uid) || info.Mode()&(0022|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		file.Close()
		return nil, nil, fmt.Errorf("升级文件 %s 的类型、归属或权限不安全", filepath.Base(path))
	}
	return file, info, nil
}

func trustedUpgradeOwner(uid uint32) bool { return uid == 0 || uid == uint32(os.Geteuid()) }
