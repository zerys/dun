package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	firstUpgradeTag     = "1.1.5-podman.6"
	legacyUpgradeTag    = "1.1.5-podman.5"
	legacyUpgradeSHA256 = "8a03f6b3a6c6fcee5d4cef7820bc679321b9988b1f0cddc5cb8c29309636e57d"
	upgradeBackupLimit  = 2
)

type upgradePending struct {
	BackupID string `json:"backup_id"`
	Target   string `json:"target"`
}

type dunUpdater struct {
	backups        upgradeBackupStore
	inspect        func(path string, want upgradeVersion) (upgradeManifest, error)
	current        func() (upgradeVersion, error)
	restart        func() error
	health         func() error
	rollbackHealth func() error
}

func currentUpgradeManifest(release string) upgradeManifest {
	return upgradeManifest{Version: release, Format: 1, StateSchema: 1, UserSchema: 1, NATSchema: 1, APISchema: 1}
}

func systemDunUpdater() dunUpdater {
	return dunUpdater{backups: systemUpgradeBackups(), inspect: inspectUpgradeBinary,
		current:        func() (upgradeVersion, error) { return runningUpgradeVersion(selfPath) },
		restart:        restartUpgradeService,
		health:         func() error { return checkUpgradeHealth(true) },
		rollbackHealth: func() error { return checkUpgradeHealth(false) }}
}

// Child probes use fixed subcommands and a small output buffer. Diagnostics
// from the executable never include local state in the updater's errors.
func probeUpgradeBinary(binary string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout = &limitedUpgradeOutput{buf: &out}
	if err := cmd.Run(); err != nil {
		return nil, errors.New("运行 dun 二进制检查失败")
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

type limitedUpgradeOutput struct{ buf *bytes.Buffer }

func (w *limitedUpgradeOutput) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > 4096 {
		return 0, errors.New("升级检查输出超过限制")
	}
	return w.buf.Write(p)
}

func runningUpgradeVersion(binary string) (upgradeVersion, error) {
	f, stat, err := openUpgradeRegular(binary)
	if err != nil {
		return upgradeVersion{}, errors.New("dun 二进制不是可安全检查的本地文件")
	}
	_ = f.Close()
	if stat.Size() <= 0 || stat.Size() > maxUpgradeBinarySize || stat.Mode().Perm()&0100 == 0 {
		return upgradeVersion{}, errors.New("dun 二进制大小或权限无效")
	}
	if err := verifyUpgradeELF(binary); err != nil {
		return upgradeVersion{}, err
	}
	out, err := probeUpgradeBinary(binary, "version")
	if err != nil {
		return upgradeVersion{}, err
	}
	installed, err := parseUpgradeVersionOutput(string(out))
	if err != nil {
		return upgradeVersion{}, err
	}
	if installed.upstream {
		f, stat, err := openUpgradeRegular(binary)
		if err != nil {
			return upgradeVersion{}, errors.New("无法核对原版 dun 的本地二进制")
		}
		sha, _, err := hashUpgradeFile(io.Discard, f, stat.Size(), maxUpgradeBinarySize)
		if err != nil || sha != upstreamUpgradeHashes[installed.String()] {
			return upgradeVersion{}, errors.New("原版 dun 二进制与上游官方 Linux amd64 发布校验值不符")
		}
	}
	return installed, nil
}

func parseUpgradeVersionOutput(output string) (upgradeVersion, error) {
	label, raw, found := strings.Cut(output, " ")
	if label == "dun" {
		if ver, ok := parseUpstreamVersion(raw); ok {
			return ver, nil
		}
	}
	parsed, err := parseUpgradeVersion(raw)
	if !found || err != nil || productVersionLine(parsed.String()) != label+" "+raw {
		return upgradeVersion{}, errors.New("无法确认二进制的 dun-helper 版本及发行系列")
	}
	return parsed, nil
}

func inspectUpgradeBinary(binary string, want upgradeVersion) (upgradeManifest, error) {
	if err := checkUpgradeAPIVersion(want, userAPIHTTPSPath); err != nil {
		return upgradeManifest{}, err
	}
	got, err := runningUpgradeVersion(binary)
	if err != nil || got.compare(want) != 0 {
		return upgradeManifest{}, errors.New("二进制版本与目标发布标签不匹配")
	}
	if got.upstream {
		if err := checkUpstreamMigrationFiles(upstreamMigrationFiles()); err != nil {
			return upgradeManifest{}, err
		}
		return currentUpgradeManifest(got.String()), nil
	}
	if got.String() == legacyUpgradeTag {
		// .5 predates the manifest. Only the already published, exact binary
		// is accepted when saving or rolling back the initial .5 installation.
		f, err := os.Open(binary)
		if err != nil {
			return upgradeManifest{}, err
		}
		defer f.Close()
		hash := sha256.New()
		n, err := io.Copy(hash, io.LimitReader(f, 64<<20+1))
		if err != nil || n > 64<<20 || hex.EncodeToString(hash.Sum(nil)) != legacyUpgradeSHA256 {
			return upgradeManifest{}, errors.New("无法确认 .5 二进制与已验证的历史发布一致")
		}
		return currentUpgradeManifest(got.String()), nil
	}
	floor, _ := parseUpgradeVersion(firstUpgradeTag)
	if got.compare(floor) < 0 {
		return upgradeManifest{}, errors.New("不支持此版本的自动升级或回滚，数据兼容性未确认")
	}
	out, err := probeUpgradeBinary(binary, "upgrade", "manifest")
	var manifest upgradeManifest
	if err != nil || json.Unmarshal(out, &manifest) != nil || manifest != currentUpgradeManifest(got.String()) {
		return upgradeManifest{}, errors.New("目标二进制的数据格式与当前用户、NAT 或管理 API 配置不兼容")
	}
	out, err = probeUpgradeBinary(binary, "upgrade", "verify-data")
	if err != nil || string(out) != "dun upgrade data OK" {
		return upgradeManifest{}, errors.New("目标二进制无法读取当前部署数据")
	}
	return manifest, nil
}

func checkUpgradeAPIVersion(target upgradeVersion, configPath string) error {
	floor, _ := parseUpgradeVersion("1.1.5-podman.7")
	if target.compare(floor) >= 0 {
		return nil
	}
	if _, err := os.Lstat(configPath); !errors.Is(err, os.ErrNotExist) {
		return errors.New("此版本不支持独立管理 API HTTPS 配置，请先按指南撤下该配置再回滚")
	}
	return nil
}

func checkUpgradeBackupVersion(target, current upgradeVersion, backups []upgradeBackup) error {
	if target.upstream {
		return nil // Original releases have no upgrade backup index to read.
	}
	bridge, _ := parseUpgradeVersion(upgradeBridgeTag)
	migrationFloor, _ := parseUpgradeVersion("1.1.6-helper.1-rc.1")
	// Older updaters stop reading the backup index at an unrecognized helper tag.
	unsupported := errors.New("此版本无法读取 helper 系列升级备份，请选择迁移版或更新版本的备份")
	if target.compare(bridge) < 0 && current.helper {
		return unsupported
	}
	for _, backup := range backups {
		parsed, err := parseUpgradeBackupVersion(backup.Tag)
		if err != nil {
			return err
		}
		if parsed.upstream && target.compare(migrationFloor) < 0 {
			return errors.New("此版本无法读取原版迁移备份，请选择支持原版迁移的版本")
		}
		if parsed.helper && target.compare(bridge) < 0 {
			return unsupported
		}
	}
	return nil
}

func (u dunUpdater) pendingPath() string { return filepath.Join(u.backups.Dir, "pending.json") }

func (u dunUpdater) pending() (*upgradePending, error) {
	if _, err := checkNATOriginDirectory(u.backups.Dir, true); err != nil {
		return nil, err
	}
	f, err := readNATOriginFile(u.pendingPath(), true)
	if err != nil || !f.Present {
		return nil, err
	}
	var state upgradePending
	if json.Unmarshal(f.Data, &state) != nil || !upgradeBackupIDPattern.MatchString(state.BackupID) {
		return nil, errors.New("升级事务记录无效，请保留备份并检查")
	}
	if _, err := parseUpgradeBackupVersion(state.Target); err != nil {
		return nil, errors.New("升级事务的目标版本无效")
	}
	return &state, nil
}

func (u dunUpdater) switchBinary(stage string, target, current upgradeVersion, manifest upgradeManifest) (err error) {
	if manifest != currentUpgradeManifest(target.String()) {
		return errors.New("候选发布的数据格式不兼容")
	}
	if pending, err := u.pending(); err != nil || pending != nil {
		return errors.Join(err, errors.New("有未完成的升级，请先运行 dun upgrade rollback"))
	}
	installed, err := u.current()
	if err != nil || installed.compare(current) != 0 {
		return errors.New("准备升级时已安装版本发生变化，请重试")
	}
	if _, err := u.inspect(u.backups.Binary, current); err != nil {
		return err
	}
	candidate, err := u.inspect(stage, target)
	if err != nil || candidate != manifest {
		return errors.Join(err, errors.New("二进制与已校验的兼容性清单不一致"))
	}
	backup, err := u.backups.create(current.tag())
	if err != nil {
		return err
	}
	state, err := json.Marshal(upgradePending{BackupID: backup.ID, Target: target.tag()})
	if err != nil || writeNATOriginFile(u.pendingPath(), state, 0600) != nil {
		if _, statErr := os.Lstat(u.pendingPath()); errors.Is(statErr, os.ErrNotExist) {
			return errors.Join(errors.New("无法持久化升级事务，二进制保持原样"), u.backups.discard(backup.ID))
		}
		return errors.New("升级事务未能确认持久化，二进制保持原样且已保留备份")
	}
	defer func() {
		if err != nil {
			if rollbackErr := u.restoreInterrupted(backup); rollbackErr != nil {
				err = errors.Join(err, fmt.Errorf("已保留升级事务与备份，恢复未完成：%w", rollbackErr))
			} else {
				err = errors.Join(err, errors.New("已回滚原 dun 二进制并验证本地服务"), u.backups.discard(backup.ID))
			}
		}
	}()
	if err := u.backups.activate(stage); err != nil {
		return err
	}
	if err := u.restart(); err != nil {
		return err
	}
	if _, err := u.inspect(u.backups.Binary, target); err != nil {
		return err
	}
	if err := u.health(); err != nil {
		return err
	}
	if err := u.backups.verifyDataUnchanged(backup); err != nil {
		return err
	}
	if err := removeNATOriginFile(u.pendingPath()); err != nil {
		if _, statErr := os.Lstat(u.pendingPath()); !errors.Is(statErr, os.ErrNotExist) {
			return err
		}
		warn("升级完成，但未能同步已清除的事务记录，请保留备份")
	}
	if err := u.backups.prune(upgradeBackupLimit); err != nil {
		warn("升级完成，未能清理部分历史备份：%v", err)
	}
	return nil
}

func (u dunUpdater) restoreInterrupted(backup *upgradeBackup) error {
	if err := u.backups.verifyDataUnchanged(backup); err != nil {
		return errors.New("本地配置或用户数据已变化，已阻止自动回退，请先核对备份和当前文件")
	}
	ver, err := parseUpgradeBackupVersion(backup.Tag)
	if err != nil {
		return err
	}
	stage, err := backup.stage(u.backups)
	if err != nil {
		return err
	}
	defer os.Remove(stage)
	if _, err := u.inspect(stage, ver); err != nil {
		return err
	}
	if err := u.backups.activate(stage); err != nil {
		return err
	}
	if err := u.restart(); err != nil {
		return err
	}
	if err := u.rollbackHealth(); err != nil {
		return err
	}
	if err := u.backups.verifyDataUnchanged(backup); err != nil {
		return err
	}
	return removeNATOriginFile(u.pendingPath())
}

func readUpgradeData() (*State, *natOriginExisting, *natOriginJournal, error) {
	st, err := loadStateStrict()
	if err != nil || !st.installed() {
		return nil, nil, nil, errors.New("没有可验证的现有 dun 节点配置")
	}
	if err := systemUserStore().checkJournal(); err != nil {
		return nil, nil, nil, err
	}
	if _, err := os.Lstat(userExpiryStopPath); !errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, errors.New("用户认证有尚待恢复的配置，请先处理")
	}
	if _, err := userRegistryFromDisk(); err != nil {
		return nil, nil, nil, err
	}
	if _, err := userAPICredentialStatus(); err != nil {
		return nil, nil, nil, err
	}
	if _, err := loadUserAPIHTTPSConfig(); err != nil {
		return nil, nil, nil, err
	}
	local := defaultNATOriginLocalPaths()
	j, err := readNATOriginJournal(local.Backup)
	if err != nil {
		return nil, nil, nil, err
	}
	if j != nil && (!j.Active || j.Rotation != nil || st.WS == nil || st.Zone == nil || j.Host != st.WS.Host || j.Zone != st.Zone.ID) {
		return nil, nil, nil, errors.New("NAT 回源事务尚待恢复或与当前配置不匹配")
	}
	if st.WS == nil {
		return st, nil, nil, nil
	}
	snapshot, err := captureNATOriginLocal(local)
	if err != nil {
		return nil, nil, nil, err
	}
	existing, err := inspectNATOriginLocal(local, snapshot, st.WS.Host)
	if err != nil {
		return nil, nil, nil, err
	}
	if existing == nil || existing.Token == "" {
		if j != nil {
			return nil, nil, nil, errors.New("NAT 回源备份存在，但活动配置缺失")
		}
		return st, nil, nil, nil
	}
	if !snapshot.DropIn.Present {
		return nil, nil, nil, errors.New("缺少 NAT 回源 systemd 配置")
	}
	return st, existing, j, nil
}

func restartUpgradeService() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "systemctl", "reset-failed", svcWeb+".service").Run()
	if err := exec.CommandContext(ctx, "systemctl", "restart", svcWeb+".service").Run(); err != nil {
		return errors.New("重启 dun.service 失败")
	}
	return nil
}

func checkUpgradeServiceIdentity() (string, error) {
	if !svcActive(svcWeb) || !svcActive(svcBox) {
		return "", errors.New("dun.service 或 dun-sb.service 未保持 active")
	}
	pid, err := runOut("systemctl", "show", "--property=MainPID", "--value", svcWeb+".service")
	num, parseErr := strconv.Atoi(pid)
	if err != nil || parseErr != nil || num < 1 {
		return "", errors.New("无法确认 dun.service 运行进程")
	}
	proc := filepath.Join("/proc", pid)
	installed, err := os.Stat(selfPath)
	if err != nil {
		return "", errors.New("无法读取已安装的 dun 二进制")
	}
	process, err := os.Stat(filepath.Join(proc, "exe"))
	if err != nil || !os.SameFile(installed, process) {
		return "", errors.New("dun.service 尚未加载已安装的二进制")
	}
	return proc, nil
}

func checkUpgradeHealth(public bool) error {
	st, nat, j, err := readUpgradeData()
	if err != nil {
		return err
	}
	var proc string
	for attempt := 0; attempt < 7; attempt++ {
		time.Sleep(350 * time.Millisecond)
		proc, err = checkUpgradeServiceIdentity()
		if err == nil && attempt >= 1 {
			break
		}
	}
	if err != nil {
		return err
	}
	direct, err := loadUserAPIHTTPSConfig()
	if err != nil {
		return err
	}
	if direct != nil {
		if err := direct.verify(); err != nil {
			return fmt.Errorf("独立管理 API HTTPS 检查失败：%w", err)
		}
	}
	if nat == nil {
		return nil
	}
	vars, err := os.ReadFile(filepath.Join(proc, "environ"))
	if err != nil || !natOriginEnvironmentMatches(vars, natOriginEnvironment(defaultNATOriginLocalPaths(), nat.Gateway, nat.Token)) {
		return errors.New("新进程未加载原有 NAT 环境配置")
	}
	if err := verifyNATOriginTLS(st, nat.TLS); err != nil {
		return err
	}
	if !public {
		return nil
	}
	if j != nil {
		c := cfLoad()
		if c == nil {
			return errors.New("无法读取既有 Cloudflare 凭据以检查回源规则")
		}
		if err := j.Cloud.CheckStrict(c); err != nil {
			return err
		}
		if err := j.Cloud.CheckHeader(c, nat.Token); err != nil {
			return err
		}
	}
	return verifyNATOriginPublic(st)
}

func prepareDunUpgrade() (func(), error) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return nil, errors.New("定制发布目前仅支持 Linux amd64")
	}
	detectOS()
	if initSys != "systemd" {
		return nil, errors.New("定制版自动升级需要已安装的 systemd 服务")
	}
	return lockConfigFile(filepath.Join(baseDir, ".upgrade.lock"))
}

func lockUpgradeState() (func(), error) {
	unlockNAT, err := lockNATOrigin()
	if err != nil {
		return nil, err
	}
	unlockConfig, err := lockDunConfig()
	if err != nil {
		unlockNAT()
		return nil, err
	}
	return func() { unlockConfig(); unlockNAT() }, nil
}
