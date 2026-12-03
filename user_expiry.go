package main

import (
	"bytes"
	"errors"
	"log"
	"os"
	"time"
)

func userExpiryLoop() {
	previous := ""
	for {
		if err := maintainUsers(); err != nil && !errors.Is(err, errUserBusy) {
			if previous != err.Error() {
				log.Printf("用户配置维护失败：%v", err)
				previous = err.Error()
			}
		} else if err == nil {
			previous = ""
		}
		time.Sleep(30 * time.Second)
	}
}

func maintainUsers() error {
	store := systemUserStore()
	if !exists(store.registry) && !exists(store.journal) && !exists(store.expiryStop) {
		return nil
	}
	unlock, err := lockDunConfig()
	if err != nil {
		return err
	}
	defer unlock()
	_, err = store.reconcile(time.Now().UTC())
	return err
}

func (s userStore) reconcile(now time.Time) (restarted bool, err error) {
	st, err := s.loadState()
	if err != nil {
		return false, err
	}
	restarted, err = s.recover(st)
	if err != nil {
		return restarted, err
	}
	data, err := s.readUsers()
	if err != nil {
		return restarted, s.failExpiry(err)
	}
	marker, err := readNATOriginFile(s.expiryStop, true)
	if err != nil {
		return restarted, errors.New("无法读取用户到期恢复标记")
	}
	due := marker.Present
	for i := range data.Users {
		user := &data.Users[i]
		if user.Enabled && user.ExpiresAt != nil && !user.active(now) {
			due = true
			break
		}
	}
	if !st.installed() {
		if marker.Present {
			if s.active() && (s.stop() != nil || s.active()) {
				return restarted, errors.New("无法停止已移除所有入站的 sing-box，标记仍保留")
			}
			return restarted, removeNATOriginFile(s.expiryStop)
		}
		return restarted, nil
	}
	if !due {
		return restarted, nil
	}
	gen, _, err := marshalSBConfig(st, &data.UserRegistry, now)
	if err != nil {
		return restarted, s.failExpiry(err)
	}
	old, err := readNATOriginFile(s.config, true)
	if err != nil {
		return restarted, s.failExpiry(errors.New("无法读取 sing-box 配置"))
	}
	changed := !bytes.Equal(old.Data, gen)
	if !changed && !marker.Present {
		return restarted, nil
	}
	if err := s.check(gen); err != nil {
		return restarted, s.failExpiry(err)
	}
	running := s.active()
	if running && !marker.Present {
		if err := writeNATOriginFile(s.expiryStop, []byte("restart\n"), 0600); err != nil {
			return restarted, s.failExpiry(errors.New("无法保存到期恢复标记"))
		}
	}
	if changed {
		if err := writeNATOriginFile(s.config, gen, 0600); err != nil {
			return restarted, s.failExpiry(errors.New("无法保存删除过期凭据后的 sing-box 配置"))
		}
	}
	if running || marker.Present {
		if err := s.restart(st); err != nil {
			return restarted, s.failExpiry(err)
		}
		restarted = true
	}
	return restarted, removeNATOriginFile(s.expiryStop)
}

// Never restore credentials known to have expired after a failed reload.
func (s userStore) failExpiry(cause error) error {
	if !s.active() {
		return cause
	}
	markErr := writeNATOriginFile(s.expiryStop, []byte("restart\n"), 0600)
	if s.stop() != nil || s.active() {
		return errors.Join(cause, errors.New("无法确认 sing-box 已停止，过期凭据撤销失败"))
	}
	if markErr != nil {
		return errors.Join(cause, errors.New("已停止 sing-box，修复磁盘或权限后请手动检查并恢复服务"))
	}
	return errors.Join(cause, errors.New("已停止 sing-box，防止过期凭据继续生效"))
}

func checkUserDowngrade(st *State) error {
	store := systemUserStore()
	if err := store.checkJournal(); err != nil {
		return err
	}
	if _, err := os.Lstat(store.expiryStop); !errors.Is(err, os.ErrNotExist) {
		return errors.New("用户到期撤销尚待恢复")
	}
	data, err := store.readUsers()
	if err != nil {
		return err
	}
	if len(data.Users) != 0 {
		return errors.New("仍有额外用户，请先逐个删除并确认服务应用后再降级")
	}
	if err := checkUserAPIDisabled(); err != nil {
		return err
	}
	if _, err := os.Lstat(userAPIHTTPSPath); !errors.Is(err, os.ErrNotExist) {
		return errors.New("请先撤下独立管理 API HTTPS 配置并重启 dun")
	}
	if !exists(store.registry) {
		return nil
	}
	if st.installed() {
		expected, _, err := marshalSBConfig(st, nil, time.Now().UTC())
		if err != nil {
			return err
		}
		conf, err := readNATOriginFile(store.config, true)
		if err != nil || !conf.Present || !bytes.Equal(conf.Data, expected) {
			return errors.New("当前 sing-box 配置尚未同默认用户设置同步，请先检查服务配置")
		}
	}
	return nil
}

func verifyUserDowngrade() error {
	unlock, err := lockDunConfig()
	if err != nil {
		return err
	}
	defer unlock()
	st, err := loadStateStrict()
	if err != nil {
		return err
	}
	return checkUserDowngrade(st)
}

func restartExistingBox() {
	unlock, err := lockDunConfig()
	if err != nil {
		return
	}
	defer unlock()
	if restarted, err := systemUserStore().reconcile(time.Now().UTC()); err == nil && !restarted {
		_ = svcDo("restart", svcBox)
	}
}

func serviceAction(action string) error {
	unlock, err := lockDunConfig()
	if err != nil {
		warn("%v", err)
		return err
	}
	defer unlock()
	restarted := false
	if action != "stop" {
		restarted, err = systemUserStore().reconcile(time.Now().UTC())
		if err != nil {
			warn("%v", err)
			return err
		}
	}
	for _, service := range activeSvcs() {
		if service == svcBox && restarted {
			continue
		}
		if svcDo(action, service) != nil {
			err = errors.New("服务操作失败，请检查服务状态和日志")
			warn("无法 %s 服务 %s", action, service)
		}
	}
	return err
}
