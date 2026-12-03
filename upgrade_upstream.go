package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime"
	"strings"
	"time"
)

// Published Linux assets from byJoey/dun. An upstream executable can
// participate in local migration and rollback without a compatibility manifest.
var upstreamUpgradeHashes = map[string]map[string]string{
	"amd64": {
		"1.1.5": "b70d493ed66e18e923fd2e6f5fb5aab67607c1edcc4e11b78684860eb6c620fe",
		"1.1.6": "9edabbba7587743a88799952bb069f35ceaa5f03bf02e6af552e7c3801716898",
	},
	"arm64": {
		"1.1.5": "e8aa75cdc863a0eefed7196508107c8377ddc4eb4a854841c33183bbe705b0e6",
		"1.1.6": "2232451caa00263d857d7688a1df148bd8838de0410086da5d5de108212b86ce",
	},
}

func parseUpstreamVersion(raw string) (upgradeVersion, bool) {
	switch raw {
	case "1.1.5":
		return upgradeVersion{major: 1, minor: 1, patch: 5, upstream: true}, true
	case "1.1.6":
		return upgradeVersion{major: 1, minor: 1, patch: 6, upstream: true}, true
	default:
		return upgradeVersion{}, false
	}
}

func parseUpgradeBackupVersion(tag string) (upgradeVersion, error) {
	if raw, found := strings.CutPrefix(tag, "v"); found {
		if v, ok := parseUpstreamVersion(raw); ok {
			return v, nil
		}
	}
	return parseUpgradeVersion(tag)
}

func checkCurrentUpstreamMigrationFiles() error {
	return checkUpstreamMigrationFilesWithNAT([]string{userRegistryPath, userTransactionPath, userExpiryStopPath, userAPIDigestFile, userAPIHTTPSPath},
		defaultNATOriginLocalPaths())
}

func checkUpstreamMigrationFilesWithNAT(files []string, nat natOriginLocalPaths) error {
	files = append(files, nat.Environment, nat.Cert, nat.Key, nat.Backup)
	if nat.Manager == "openrc" {
		conf, err := readNATOriginFile(nat.DropIn, false)
		if err != nil || natOriginOpenRCMarker(conf) {
			return errors.New("无法确认 OpenRC 服务未配置 NAT 回源，已阻止按原版配置迁移或回退")
		}
	} else {
		files = append(files, nat.DropIn)
	}
	return checkUpstreamMigrationFiles(files)
}

func checkUpstreamMigrationFiles(files []string) error {
	for _, path := range files {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return errors.New("发现增强版用户、API 或 NAT 文件，已阻止按原版配置迁移或回退")
		}
	}
	return nil
}

func migrateUpstreamDun() error {
	target, err := parseUpgradeVersion(version)
	if err != nil || !target.helper {
		return errors.New("原版迁移需要已验证的 dun-helper 发行二进制")
	}
	staged, err := os.Executable()
	if err != nil || staged == selfPath {
		return errors.New("请使用 dun-helper 安装脚本的 --migrate 选项")
	}
	unlock, err := prepareDunUpgrade()
	if err != nil {
		return err
	}
	defer unlock()
	u := systemDunUpdater()
	u.health, u.rollbackHealth = checkUpstreamMigrationHealth, checkUpstreamMigrationHealth
	current, err := u.current()
	if err != nil || !current.upstream {
		return errors.Join(fmt.Errorf("仅支持迁移官方 dun 1.1.5 或 1.1.6 Linux %s", runtime.GOARCH), err)
	}
	if pending, err := u.pending(); err != nil {
		return err
	} else if pending != nil {
		_, err := runDunRollback(u, "")
		return err
	}
	if target.compare(current) <= 0 {
		return errors.New("候选版本的上游基础版本低于已安装版本")
	}
	src, info, err := openUpgradeRegular(staged)
	if err != nil {
		return errors.New("无法核对安装器下载的候选二进制")
	}
	defer src.Close()
	if err := u.backups.checkSpace(info.Size()); err != nil {
		return err
	}
	if !confirm(fmt.Sprintf("保留现有配置，从原版 %s 迁移至 %s 并重启 dun 服务？", current.tag(), target.tag()), false) {
		return nil
	}
	if err := u.backups.cleanStages(); err != nil {
		return err
	}
	unlockState, err := lockUpgradeState()
	if err != nil {
		return err
	}
	defer unlockState()
	if err := checkCurrentUpstreamMigrationFiles(); err != nil {
		return err
	}
	st, _, _, err := readUpgradeData()
	if err != nil {
		return err
	}
	if err := checkUpstreamMigrationConfig(st); err != nil {
		return err
	}
	if err := checkUpstreamMigrationHealth(); err != nil {
		return err
	}
	stage, err := u.backups.newStage()
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	_, _, copyErr := hashUpgradeFile(stage, src, info.Size(), maxUpgradeBinarySize)
	if err := errors.Join(copyErr, stage.Sync(), stage.Close()); err != nil {
		return err
	}
	if err := u.switchBinary(stage.Name(), target, current, currentUpgradeManifest(target.String())); err != nil {
		return err
	}
	ok("已迁移到 %s，服务和现有节点监听检查通过", target.tag())
	return nil
}

func checkUpstreamMigrationConfig(st *State) error {
	if st.needTLS() && st.TLS == nil {
		return errors.New("原版节点缺少 TLS 配置，无法安全迁移")
	}
	want, _, err := marshalSBConfig(st, nil, time.Time{})
	if err != nil {
		return err
	}
	f, stat, err := openUpgradeRegular(sbConf)
	if err != nil {
		return err
	}
	defer f.Close()
	if stat.Size() > upgradeBackupFileMax || !sameUpstreamConfig(io.LimitReader(f, upgradeBackupFileMax+1), bytes.NewReader(want)) {
		return errors.New("现有 sing-box 配置与原版状态生成结果不同，无法确认迁移后能保留现有入站和分流")
	}
	return checkUserSingBoxConfig(sbConf)
}

func sameUpstreamConfig(left, right io.Reader) bool {
	var a, b any
	decode := func(r io.Reader, dst *any) bool {
		d := json.NewDecoder(r)
		d.UseNumber()
		return d.Decode(dst) == nil && d.Decode(new(any)) == io.EOF
	}
	return decode(left, &a) && decode(right, &b) && reflect.DeepEqual(a, b)
}

func checkUpstreamMigrationHealth() error {
	if err := checkUpgradeHealth(false); err != nil {
		return err
	}
	st, err := loadStateStrict()
	if err != nil {
		return err
	}
	for range 12 {
		if upstreamMigrationListenersReady(st, portOwner, udpOwner) {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("现有代理或伪装站监听未恢复")
}

func upstreamMigrationListenersReady(st *State, tcp, udp func(int) string) bool {
	return (st.Reality == nil || tcp(st.Reality.Port) == "ours" && tcp(st.Reality.Fallback) == "ours") &&
		(st.WS == nil || tcp(st.WS.Port) == "ours" && tcp(st.WS.Inner) == "ours") &&
		(st.AnyTLS == nil || tcp(st.AnyTLS.Port) == "ours") &&
		(st.Hy2 == nil || udp(st.Hy2.Port) == "ours")
}
