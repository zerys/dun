package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

const upgradeHelp = `dun upgrade                         打开 dun-helper 升级菜单
dun upgrade check                   查看当前版本和最新正式发行版
dun upgrade latest                  确认后升级至最新正式发行版
dun upgrade install VERSION         确认后安装指定版本（含测试版）
dun upgrade list                    列出本地回滚备份
dun upgrade rollback [BACKUP-ID]     确认后从本地备份回滚
dun update                          更新 sing-box`

func upgradeCommand(args []string) error {
	if len(args) == 0 {
		upgradeMenu()
		return nil
	}
	switch args[0] {
	case "help", "--help", "-h":
		if len(args) == 1 {
			fmt.Println(upgradeHelp)
			return nil
		}
	case "manifest":
		if len(args) == 1 {
			return json.NewEncoder(os.Stdout).Encode(currentUpgradeManifest(version))
		}
	case "verify-data":
		if len(args) == 1 {
			detectOS()
			if _, _, _, err := readUpgradeData(); err != nil {
				return err
			}
			fmt.Println("dun upgrade data OK")
			return nil
		}
	case "migrate-upstream":
		if len(args) == 1 {
			return migrateUpstreamDun()
		}
	case "check", "latest", "list":
		if len(args) != 1 {
			break
		}
		_, err := runUpgradeAction(args[0], "")
		return err
	case "install":
		if len(args) != 2 {
			break
		}
		_, err := runUpgradeAction("install", args[1])
		return err
	case "rollback":
		if len(args) > 2 {
			break
		}
		id := ""
		if len(args) == 2 {
			id = args[1]
		}
		_, err := runUpgradeAction("rollback", id)
		return err
	}
	return errors.New("升级命令参数无效，请运行 dun upgrade help")
}

func upgradeMenu() bool {
	for {
		hr()
		info("dun-helper 升级")
		i := choose([]string{"检查更新", "更新至最新正式版", "更新至指定版本", "查看备份", "安全回滚", "返回主菜单"}, 6)
		if i == -1 || i == 5 {
			return false
		}
		command := []string{"check", "latest", "install", "list", "rollback"}[i]
		value := ""
		if command == "install" {
			value = ask("定制版本标签（0 返回）", "0")
			if value == "0" {
				continue
			}
		}
		changed, err := runUpgradeAction(command, value)
		if err != nil {
			warn("%v", err)
		}
		if changed {
			return true
		}
	}
}

func runUpgradeAction(action, value string) (bool, error) {
	switch action {
	case "check":
		current, err := runningUpgradeVersion(selfPath)
		if err != nil {
			return false, err
		}
		release, err := fetchUpgradeRelease(nil)
		if err != nil {
			return false, err
		}
		if !release.Version.helper {
			info("已安装 %s，暂无 helper 正式版，迁移版本为 %s", current.tag(), release.Version.tag())
			return false, nil
		}
		info("已安装 %s，可用版本 %s", current.tag(), release.Version.tag())
		return false, nil
	case "list":
		items, err := systemUpgradeBackups().list()
		if err != nil {
			return false, err
		}
		if len(items) == 0 {
			info("暂无定制版升级备份")
		}
		for _, item := range items {
			fmt.Printf("%s  %s  %s\n", item.ID, item.Tag, item.Created.Local().Format("2006-01-02 15:04:05"))
		}
		return false, nil
	}
	unlock, err := prepareDunUpgrade()
	if err != nil {
		return false, err
	}
	defer unlock()
	u := systemDunUpdater()
	if err := u.backups.cleanStages(); err != nil {
		return false, err
	}
	if action == "rollback" {
		return runDunRollback(u, value)
	}
	var requested *upgradeVersion
	if action == "install" {
		ver, err := parseUpgradeVersion(value)
		if err != nil {
			return false, err
		}
		requested = &ver
	}
	if p, err := u.pending(); err != nil || p != nil {
		return false, errors.Join(err, errors.New("有未完成的升级，请先执行 dun upgrade rollback"))
	}
	current, err := u.current()
	if err != nil {
		return false, err
	}
	release, err := fetchUpgradeRelease(requested)
	if err != nil {
		return false, err
	}
	if cmp := release.Version.compare(current); cmp <= 0 {
		if cmp == 0 {
			info("已安装 %s", current.tag())
			return false, nil
		}
		if requested == nil {
			info("已安装 %s，暂无更新的正式版", current.tag())
			return false, nil
		}
		return false, errors.New("禁止通过下载旧版本降级，请使用本地兼容备份回滚")
	}
	if err := u.backups.checkSpace(release.BinarySize); err != nil {
		return false, err
	}
	if !confirm(fmt.Sprintf("从 %s 升级到 %s 并重启 dun 服务？", current.tag(), release.Version.tag()), false) {
		return false, nil
	}
	file, err := u.backups.newStage()
	if err != nil {
		return false, err
	}
	stage := file.Name()
	defer os.Remove(stage)
	manifest, downloadErr := downloadUpgradeRelease(release, file)
	if err := errors.Join(downloadErr, file.Sync(), file.Close()); err != nil {
		return false, err
	}
	unlockState, err := lockUpgradeState()
	if err != nil {
		return false, err
	}
	defer unlockState()
	if _, _, _, err := readUpgradeData(); err != nil {
		return false, err
	}
	if _, err := checkUpgradeServiceIdentity(); err != nil {
		return false, err
	}
	if err := u.switchBinary(stage, release.Version, current, manifest); err != nil {
		return false, err
	}
	ok("已升级到 %s，服务和数据检查通过", release.Version.tag())
	return true, nil
}

func runDunRollback(u dunUpdater, id string) (bool, error) {
	items, err := u.backups.list()
	if err != nil {
		return false, err
	}
	pending, err := u.pending()
	if err != nil {
		return false, err
	}
	if pending != nil {
		if id != "" && id != pending.BackupID {
			return false, errors.New("未完成的升级只能从该次事务的备份恢复")
		}
		id = pending.BackupID
	}
	var chosen *upgradeBackup
	for i := range items {
		if id == "" || items[i].ID == id {
			chosen = &items[i]
			break
		}
	}
	if chosen == nil {
		return false, errors.New("没有找到可以回滚的本地备份")
	}
	target, err := parseUpgradeBackupVersion(chosen.Tag)
	if err != nil {
		return false, err
	}
	var current upgradeVersion
	if pending == nil {
		current, err = u.current()
		if err != nil {
			return false, err
		}
		if target.compare(current) == 0 {
			info("当前已使用 %s", chosen.Tag)
			return false, nil
		}
		if err := checkUpgradeBackupVersion(target, current, items); err != nil {
			return false, err
		}
	}
	if !confirm(fmt.Sprintf("用本地备份 %s 回滚到 %s 并重启 dun 服务？", chosen.ID, chosen.Tag), false) {
		return false, nil
	}
	unlockState, err := lockUpgradeState()
	if err != nil {
		return false, err
	}
	defer unlockState()
	if _, _, _, err := readUpgradeData(); err != nil {
		return false, err
	}
	if pending != nil {
		if target.upstream {
			u.rollbackHealth = checkUpstreamMigrationHealth
		}
		if err := u.restoreInterrupted(chosen); err != nil {
			return false, err
		}
		if err := u.backups.discard(chosen.ID); err != nil {
			warn("已恢复原版本，未能清理本次临时备份")
		}
		ok("已恢复未完成升级前的版本 %s", chosen.Tag)
		return true, nil
	}
	if target.upstream {
		if err := checkCurrentUpstreamMigrationFiles(); err != nil {
			return false, err
		}
		if err := u.backups.verifyDataUnchanged(chosen); err != nil {
			return false, errors.New("初次迁移后的配置已变化，无法安全切回原版，请保留当前配置和迁移备份")
		}
		u.health = checkUpstreamMigrationHealth
	}
	if err := u.backups.checkSpace(chosen.Size); err != nil {
		return false, err
	}
	stage, err := chosen.stage(u.backups)
	if err != nil {
		return false, err
	}
	defer os.Remove(stage)
	if err := u.switchBinary(stage, target, current, currentUpgradeManifest(target.String())); err != nil {
		return false, err
	}
	ok("已切换到本地版本 %s，沿用当前配置和用户数据", chosen.Tag)
	return true, nil
}
