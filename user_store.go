package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

var (
	errUserBusy     = errors.New("配置正在更新，请稍后重试")
	errUserConflict = errors.New("请求 ID 已用于不同操作")
)

type UserResponse struct {
	Users []UserInfo        `json:"users,omitempty"`
	User  *UserInfo         `json:"user,omitempty"`
	Links *ManagedUserLinks `json:"links,omitempty"`
}

type userReceipt struct {
	ID     string       `json:"id"`
	Digest string       `json:"digest"`
	Reply  UserResponse `json:"reply"`
	At     time.Time    `json:"at"`
}

type persistedUsers struct {
	UserRegistry
	Receipts []userReceipt `json:"receipts,omitempty"`
}

const (
	userRegistryPath    = baseDir + "/users.json"
	userTransactionPath = baseDir + "/users-transaction.json"
	userExpiryStopPath  = baseDir + "/users-expiry-stop"
	maxUserReceipts     = 256
	userReceiptTTL      = 24 * time.Hour
)

type userStore struct {
	registry, config, journal, expiryStop string
	loadState                             func() (*State, error)
	validate                              func(string) error
	active                                func() bool
	restart                               func(*State) error
	stop                                  func() error
}

type userTransaction struct {
	Registry natOriginLocalFile `json:"registry"`
	Config   natOriginLocalFile `json:"config"`
}

func systemUserStore() userStore {
	return userStore{
		registry: userRegistryPath, config: sbConf, journal: userTransactionPath, expiryStop: userExpiryStopPath,
		loadState: loadStateStrict, validate: checkUserSingBoxConfig,
		active: func() bool { return svcActive(svcBox) }, restart: restartUserSingBox,
		stop: func() error { return svcDo("stop", svcBox) },
	}
}

func lockDunConfig() (func(), error) {
	return lockConfigFile(filepath.Join(baseDir, ".config.lock"))
}

func lockConfigFile(path string) (func(), error) {
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_RDWR, 0600)
	if err != nil {
		return nil, errors.New("无法锁定 dun 配置目录")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { _ = unix.Close(fd) }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(deadline) {
			_ = unix.Close(fd)
			return nil, errUserBusy
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func (s userStore) readUsers() (*persistedUsers, error) {
	file, err := readNATOriginFile(s.registry, true)
	if err != nil {
		return nil, errors.New("无法读取受保护的用户配置")
	}
	data := &persistedUsers{}
	if !file.Present {
		return data, nil
	}
	if json.Unmarshal(file.Data, data) != nil || data.UserRegistry.validate() != nil || len(data.Receipts) > maxUserReceipts {
		return nil, errors.New("用户配置无效，请检查备份和文件权限")
	}
	return data, nil
}

func userRegistryFromDisk() (*UserRegistry, error) {
	data, err := systemUserStore().readUsers()
	if err != nil {
		return nil, err
	}
	return &data.UserRegistry, nil
}

func loadUserSubscription(token string) (*State, *ManagedUser, error) {
	unlock, err := lockDunConfig()
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	store := systemUserStore()
	if err := store.checkJournal(); err != nil {
		return nil, nil, err
	}
	data, err := store.readUsers()
	if err != nil {
		return nil, nil, err
	}
	for i := range data.Users {
		user := &data.Users[i]
		if subtle.ConstantTimeCompare([]byte(user.SubscriptionToken), []byte(token)) == 1 && user.active(time.Now()) {
			st, err := store.loadState()
			return st, user, err
		}
	}
	return nil, nil, errUserNotFound
}

func runUserRequest(req UserRequest) (UserResponse, error) {
	return lockedUserRequest(req, nil)
}

func runAPIUserRequest(req UserRequest, digest [32]byte) (UserResponse, error) {
	return lockedUserRequest(req, &digest)
}

func lockedUserRequest(req UserRequest, digest *[32]byte) (UserResponse, error) {
	unlock, err := lockDunConfig()
	if err != nil {
		return UserResponse{}, err
	}
	defer unlock()
	if digest != nil && !checkUserAPIDigest(*digest) {
		return UserResponse{}, errUserAPIUnauthorized
	}
	if req.Action != "status" && req.Action != "links" {
		unlockNAT, err := lockNATOrigin()
		if err != nil {
			return UserResponse{}, errUserBusy
		}
		defer unlockNAT()
		if err := checkInstalledUserBinary(); err != nil {
			return UserResponse{}, err
		}
	}
	return systemUserStore().request(req, time.Now().UTC())
}

func checkInstalledUserBinary() error {
	current, currentErr := os.Stat("/proc/self/exe")
	installed, installedErr := os.Stat(selfPath)
	if currentErr != nil || installedErr != nil || !os.SameFile(current, installed) {
		return errors.New("dun 二进制已更换或未安装，请使用已安装版本并检查服务状态")
	}
	return nil
}

func (s userStore) request(req UserRequest, now time.Time) (UserResponse, error) {
	if err := s.checkJournal(); err != nil {
		return UserResponse{}, err
	}
	if req.Action != "status" && req.Action != "links" {
		if _, err := os.Lstat(s.expiryStop); !errors.Is(err, os.ErrNotExist) {
			return UserResponse{}, errors.New("用户到期撤销尚待恢复")
		}
	}
	st, err := s.loadState()
	if err != nil {
		return UserResponse{}, err
	}
	data, err := s.readUsers()
	if err != nil {
		return UserResponse{}, err
	}
	switch req.Action {
	case "status":
		if req.User == "" {
			return UserResponse{Users: data.userList(st, now)}, nil
		}
		user, err := data.userInfo(st, req.User, now)
		return UserResponse{User: &user}, err
	case "links":
		if userIsDefault(req.User) {
			return UserResponse{Links: defaultManagedUserLinks(st)}, nil
		}
		user, err := data.findUser(req.User)
		if err != nil {
			return UserResponse{}, err
		}
		links, err := managedUserLinks(st, user, now)
		return UserResponse{Links: links}, err
	}

	index := 0
	for _, receipt := range data.Receipts {
		if receipt.At.After(now.Add(-userReceiptTTL)) {
			data.Receipts[index] = receipt
			index++
		}
	}
	data.Receipts = data.Receipts[:index]
	id := req.RequestID
	var digest string
	if id != "" {
		if !validUserRequestID(id) {
			return UserResponse{}, fmt.Errorf("%w：request_id 仅支持 1–64 位字母、数字、点、下划线或连字符", errUserInvalid)
		}
		key := sha256.Sum256([]byte(id))
		id = hex.EncodeToString(key[:])
		req.RequestID = ""
		body, _ := json.Marshal(req)
		sum := sha256.Sum256(body)
		digest = hex.EncodeToString(sum[:])
		for _, receipt := range data.Receipts {
			if receipt.ID != id {
				continue
			}
			if receipt.Digest != digest {
				return UserResponse{}, errUserConflict
			}
			return receipt.Reply, nil
		}
		if len(data.Receipts) >= maxUserReceipts {
			return UserResponse{}, errors.New("近 24 小时的请求记录已满，请稍后重试")
		}
	}

	user, err := mutateUsers(&data.UserRegistry, st, req, now)
	if err != nil {
		return UserResponse{}, err
	}
	public := managedUserInfo(user, now)
	response := UserResponse{User: &public}
	if id != "" {
		data.Receipts = append(data.Receipts, userReceipt{ID: id, Digest: digest, Reply: response, At: now})
	}
	if err := s.commit(st, data, now); err != nil {
		return UserResponse{}, err
	}
	return response, nil
}

func validUserRequestID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func (s userStore) checkJournal() error {
	if _, err := os.Lstat(s.journal); !errors.Is(err, os.ErrNotExist) {
		return errors.New("用户事务尚待恢复，请先检查 dun 服务日志")
	}
	return nil
}

func (s userStore) commit(st *State, data *persistedUsers, now time.Time) (err error) {
	registry, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return errors.New("无法生成用户配置")
	}
	previous, err := readNATOriginFile(s.registry, true)
	if err != nil {
		return errors.New("无法备份用户配置")
	}
	oldConfig, err := readNATOriginFile(s.config, true)
	if err != nil {
		return errors.New("无法备份 sing-box 配置")
	}
	gen, n, err := marshalSBConfig(st, &data.UserRegistry, now)
	if err != nil {
		return err
	}
	if bytes.Equal(oldConfig.Data, gen) {
		if bytes.Equal(previous.Data, registry) {
			return nil
		}
		if err := writeNATOriginFile(s.registry, registry, 0600); err != nil {
			return errors.New("无法保存用户配置")
		}
		return nil
	}
	if n == 0 {
		return errors.New("无可用协议，请先安装至少一种入站协议")
	}
	if !s.active() {
		return errors.New("sing-box 服务未运行，用户认证变更尚未应用")
	}
	if err := s.check(gen); err != nil {
		return err
	}
	backup, err := json.Marshal(userTransaction{Registry: previous, Config: oldConfig})
	if err != nil || writeNATOriginFile(s.journal, backup, 0600) != nil {
		return errors.New("无法保存用户事务回滚备份")
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.recover(st))
		}
	}()
	if err := writeNATOriginFile(s.config, gen, 0600); err != nil {
		return errors.New("无法写入 sing-box 候选配置")
	}
	if err := s.restart(st); err != nil {
		return err
	}
	if err := writeNATOriginFile(s.registry, registry, 0600); err != nil {
		return errors.New("无法提交用户配置")
	}
	return removeNATOriginFile(s.journal)
}

func (s userStore) check(gen []byte) error {
	f, err := os.CreateTemp(filepath.Dir(s.config), ".users-check-*")
	if err != nil {
		return errors.New("无法创建 sing-box 配置验证文件")
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(gen)
	if errors.Join(writeErr, f.Close()) != nil {
		return errors.New("无法写入 sing-box 配置验证文件")
	}
	return s.validate(f.Name())
}

func (s userStore) recover(st *State) error {
	file, err := readNATOriginFile(s.journal, true)
	if err != nil {
		return errors.New("无法读取用户事务备份")
	}
	if !file.Present {
		return nil
	}
	var tx userTransaction
	if json.Unmarshal(file.Data, &tx) != nil {
		return errors.New("用户事务备份无效")
	}
	// Recompute the old account set at recovery time, so an account that expired
	// during the transaction cannot be reintroduced by its previous config.
	var data persistedUsers
	if tx.Registry.Present && (json.Unmarshal(tx.Registry.Data, &data) != nil || data.UserRegistry.validate() != nil) {
		return errors.New("用户事务中的旧用户配置无效")
	}
	currentConfig, n, err := marshalSBConfig(st, &data.UserRegistry, time.Now().UTC())
	if err == nil && n > 0 {
		if err = s.check(currentConfig); err == nil {
			err = writeNATOriginFile(s.config, currentConfig, 0600)
		}
	} else if err == nil {
		err = restoreUserFile(s.config, tx.Config)
	}
	if err == nil {
		err = restoreUserFile(s.registry, tx.Registry)
	}
	if err == nil && n > 0 {
		err = s.restart(st)
	}
	if err != nil {
		stopErr := s.stop()
		if stopErr != nil || s.active() {
			return errors.New("回滚未完成且无法确认 sing-box 已停止，备份仍保留")
		}
		return errors.New("回滚未完成，已停止 sing-box 防止旧凭据生效，备份仍保留")
	}
	return removeNATOriginFile(s.journal)
}

func restoreUserFile(path string, file natOriginLocalFile) error {
	if !file.Present {
		return removeNATOriginFile(path)
	}
	return writeNATOriginFile(path, file.Data, 0600)
}

func marshalSBConfig(st *State, users *UserRegistry, now time.Time) ([]byte, int, error) {
	config, n := sbConfigWithUsers(st, users, now)
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return nil, 0, errors.New("无法生成 sing-box 配置")
	}
	return data, n, nil
}

func checkUserSingBoxConfig(path string) error {
	if err := run(sbBin, "check", "-c", path); err != nil {
		return errors.New("sing-box 拒绝候选配置，用户变更未应用")
	}
	return nil
}

func restartUserSingBox(st *State) error {
	if err := svcDo("restart", svcBox); err != nil {
		return errors.New("重启 sing-box 失败，认证变更未确认")
	}
	var ports []int
	if st.Reality != nil {
		ports = append(ports, st.Reality.Port)
	}
	if st.AnyTLS != nil {
		ports = append(ports, st.AnyTLS.Port)
	}
	if st.WS != nil {
		ports = append(ports, st.WS.Inner)
	}
	for attempt := 0; attempt < 15; attempt++ {
		time.Sleep(200 * time.Millisecond)
		if attempt >= 3 && svcActive(svcBox) && userListenPortsReady(ports) && (st.Hy2 == nil || udpOwner(st.Hy2.Port) == "ours") {
			return nil
		}
	}
	return errors.New("sing-box 未恢复运行或入站监听未就绪")
}

func userListenPortsReady(ports []int) bool {
	for _, port := range ports {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 150*time.Millisecond)
		if err != nil {
			conn, err = net.DialTimeout("tcp", net.JoinHostPort("::1", strconv.Itoa(port)), 150*time.Millisecond)
		}
		if err != nil {
			return false
		}
		_ = conn.Close()
	}
	return true
}
