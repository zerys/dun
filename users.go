package main

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultUserName = "dun"
	maxManagedUsers = 256
	maxValidityDays = 36500
)

var (
	errUserInvalid   = errors.New("用户参数无效")
	errUserNotFound  = errors.New("用户不存在")
	errUserExists    = errors.New("用户名已存在")
	errUserProtected = errors.New("默认 dun 用户受到保护")
	errUserLimit     = errors.New("已达到额外用户数上限")

	userNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,47}$`)
	userUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	userKeyPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	userProtocols   = []string{"reality", "ws", "anytls", "hy2"}
)

type ManagedUser struct {
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	Enabled           bool       `json:"enabled"`
	ExpiresAt         *time.Time `json:"expires_at"`
	Protocols         []string   `json:"protocols"`
	SubscriptionToken string     `json:"subscription_token"`
	RealityUUID       string     `json:"reality_uuid"`
	WSUUID            string     `json:"ws_uuid"`
	AnyTLSPassword    string     `json:"anytls_password"`
	Hy2Password       string     `json:"hy2_password"`
}

type UserRegistry struct {
	Users []ManagedUser `json:"users"`
}

type UserRequest struct {
	Action    string   `json:"action"`
	User      string   `json:"user,omitempty"`
	Name      string   `json:"name,omitempty"`
	Days      *int     `json:"days,omitempty"`
	Expires   string   `json:"expires,omitempty"`
	Protocols []string `json:"protocols"`
	RequestID string   `json:"request_id,omitempty"`
}

// UserInfo is safe to return from status or write acknowledgements.
type UserInfo struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Enabled   bool       `json:"enabled"`
	Status    string     `json:"status"`
	ExpiresAt *time.Time `json:"expires_at"`
	Protocols []string   `json:"protocols"`
	Protected bool       `json:"protected"`
}

func userIsDefault(ref string) bool {
	return strings.EqualFold(ref, defaultUserName) || strings.EqualFold(ref, "default")
}

func (u *ManagedUser) active(now time.Time) bool {
	return u != nil && u.Enabled && (u.ExpiresAt == nil || now.Before(*u.ExpiresAt))
}

func (u *ManagedUser) allows(protocol string, now time.Time) bool {
	return u.active(now) && slices.Contains(u.Protocols, protocol)
}

func (reg *UserRegistry) findUser(ref string) (*ManagedUser, error) {
	if reg != nil {
		for i := range reg.Users {
			u := &reg.Users[i]
			if u.ID == ref || strings.EqualFold(u.Name, ref) {
				return u, nil
			}
		}
	}
	return nil, errUserNotFound
}

func (reg *UserRegistry) validate() error {
	if reg == nil || len(reg.Users) > maxManagedUsers {
		return errors.New("用户数据库无效")
	}
	identities := make(map[string]bool, 2*len(reg.Users))
	credentials := make(map[string]bool, 5*len(reg.Users))
	for i := range reg.Users {
		u := &reg.Users[i]
		name := strings.ToLower(u.Name)
		if !userUUIDPattern.MatchString(u.ID) || !validManagedUserName(u.Name) || identities[u.ID] || identities[name] {
			return errors.New("用户数据库包含无效或重复的用户标识")
		}
		identities[u.ID], identities[name] = true, true
		if !userUUIDPattern.MatchString(u.RealityUUID) || !userUUIDPattern.MatchString(u.WSUUID) ||
			!userKeyPattern.MatchString(u.AnyTLSPassword) || !userKeyPattern.MatchString(u.Hy2Password) || !userKeyPattern.MatchString(u.SubscriptionToken) {
			return errors.New("用户数据库包含无效的认证凭据")
		}
		for _, secret := range []string{u.RealityUUID, u.WSUUID, u.AnyTLSPassword, u.Hy2Password, u.SubscriptionToken} {
			if credentials[secret] {
				return errors.New("用户数据库包含重复的认证凭据")
			}
			credentials[secret] = true
		}
		seen := make(map[string]bool, len(userProtocols))
		for _, protocol := range u.Protocols {
			if !slices.Contains(userProtocols, protocol) || seen[protocol] {
				return errors.New("用户数据库包含无效或重复的协议")
			}
			seen[protocol] = true
		}
		if u.ExpiresAt != nil {
			if !validUserTime(*u.ExpiresAt) {
				return errors.New("用户数据库包含无效的到期时间")
			}
			at := u.ExpiresAt.UTC()
			u.ExpiresAt = &at
		}
	}
	return nil
}

func validManagedUserName(name string) bool {
	return userNamePattern.MatchString(name) && !userIsDefault(name) && !userUUIDPattern.MatchString(strings.ToLower(name))
}

func installedUserProtocols(st *State) []string {
	protocols := make([]string, 0, len(userProtocols))
	if st == nil {
		return protocols
	}
	if st.Reality != nil {
		protocols = append(protocols, "reality")
	}
	if st.WS != nil {
		protocols = append(protocols, "ws")
	}
	if st.AnyTLS != nil {
		protocols = append(protocols, "anytls")
	}
	if st.Hy2 != nil {
		protocols = append(protocols, "hy2")
	}
	return protocols
}

func requestedUserProtocols(requested, available []string) ([]string, error) {
	if len(requested) == 1 && strings.EqualFold(strings.TrimSpace(requested[0]), "all") {
		return available, nil
	}
	seen := make(map[string]bool, len(userProtocols))
	for _, protocol := range requested {
		key := strings.ToLower(strings.TrimSpace(protocol))
		if key == "hysteria2" {
			key = "hy2"
		}
		if seen[key] || !slices.Contains(available, key) {
			return nil, fmt.Errorf("%w：请选择不重复的已安装协议", errUserInvalid)
		}
		seen[key] = true
	}
	protocols := make([]string, 0, len(seen))
	for _, key := range available {
		if seen[key] {
			protocols = append(protocols, key)
		}
	}
	return protocols, nil
}

func parseUserExpiry(expires string, days *int, previous *time.Time, now time.Time) (*time.Time, error) {
	expires = strings.TrimSpace(expires)
	if days != nil {
		if expires != "" {
			return nil, fmt.Errorf("%w：请只填写 days 或 expires", errUserInvalid)
		}
		expires = strconv.Itoa(*days)
	}
	if expires == "0" || strings.EqualFold(expires, "permanent") {
		return nil, nil
	}
	if n, err := strconv.Atoi(expires); err == nil {
		if n == 0 || n < -maxValidityDays || n > maxValidityDays {
			return nil, fmt.Errorf("%w：天数须在 ±%d 内，0 表示永久", errUserInvalid, maxValidityDays)
		}
		base := now.UTC()
		switch expires[0] {
		case '+', '-':
			if previous == nil {
				return nil, fmt.Errorf("%w：永久账号请先指定到期时间", errUserInvalid)
			}
			if n < 0 || previous.After(base) {
				base = previous.UTC()
			}
		}
		at := base.AddDate(0, 0, n)
		if validUserTime(at) {
			return &at, nil
		}
	}
	for _, layout := range []string{time.RFC3339, time.DateOnly} {
		if at, err := time.Parse(layout, expires); err == nil && validUserTime(at.UTC()) {
			utc := at.UTC()
			return &utc, nil
		}
	}
	return nil, fmt.Errorf("%w：到期时间请填写 permanent、天数或 UTC 日期 / RFC3339 时间", errUserInvalid)
}

func validUserTime(at time.Time) bool {
	return !at.IsZero() && at.Year() >= 1 && at.Year() <= 9999
}

func mutateUsers(reg *UserRegistry, st *State, req UserRequest, now time.Time) (*ManagedUser, error) {
	if req.Action == "add" {
		return addManagedUser(reg, st, req, now)
	}
	if userIsDefault(req.User) {
		return nil, errUserProtected
	}
	if req.User == "" {
		return nil, fmt.Errorf("%w：请指定用户 ID 或用户名", errUserInvalid)
	}
	u, err := reg.findUser(req.User)
	if err != nil {
		return nil, err
	}
	switch req.Action {
	case "disable":
		u.Enabled = false
	case "enable":
		u.Enabled = true
	case "delete":
		deleted := *u
		reg.Users = slices.DeleteFunc(reg.Users, func(user ManagedUser) bool { return user.ID == deleted.ID })
		return &deleted, nil
	case "set_expire":
		at, err := parseUserExpiry(req.Expires, req.Days, u.ExpiresAt, now)
		if err != nil {
			return nil, err
		}
		u.ExpiresAt = at
	case "set_protocols":
		if req.Protocols == nil {
			return nil, fmt.Errorf("%w：请指定协议列表", errUserInvalid)
		}
		protocols, err := requestedUserProtocols(req.Protocols, installedUserProtocols(st))
		if err != nil {
			return nil, err
		}
		u.Protocols = protocols
	default:
		return nil, fmt.Errorf("%w：未知用户操作", errUserInvalid)
	}
	return u, nil
}

func addManagedUser(reg *UserRegistry, st *State, req UserRequest, now time.Time) (*ManagedUser, error) {
	if len(reg.Users) >= maxManagedUsers {
		return nil, errUserLimit
	}
	name := req.Name
	if name == "" {
		name = req.User
	} else if req.User != "" && !strings.EqualFold(name, req.User) {
		return nil, fmt.Errorf("%w：name 与 user 须指同一用户名", errUserInvalid)
	}
	if name == "" {
		for {
			name = "user-" + randHex(6)
			if _, err := reg.findUser(name); errors.Is(err, errUserNotFound) {
				break
			}
		}
	}
	if userIsDefault(name) {
		return nil, errUserProtected
	}
	if !validManagedUserName(name) {
		return nil, fmt.Errorf("%w：用户名须以字母或数字开头，最多 48 位，可用英文字母、数字、连字符和下划线", errUserInvalid)
	}
	if _, err := reg.findUser(name); err == nil {
		return nil, errUserExists
	}
	protocols := installedUserProtocols(st)
	if req.Protocols != nil {
		var err error
		protocols, err = requestedUserProtocols(req.Protocols, protocols)
		if err != nil {
			return nil, err
		}
	}
	if len(protocols) == 0 {
		return nil, fmt.Errorf("%w：新增用户至少需要一个已安装协议", errUserInvalid)
	}
	var at *time.Time
	if req.Expires != "" || req.Days != nil {
		var err error
		at, err = parseUserExpiry(req.Expires, req.Days, nil, now)
		if err != nil {
			return nil, err
		}
	}
	reg.Users = append(reg.Users, ManagedUser{
		ID: newUUID(), Name: name, Enabled: true, ExpiresAt: at, Protocols: protocols,
		SubscriptionToken: randHex(32), RealityUUID: newUUID(), WSUUID: newUUID(), AnyTLSPassword: randHex(32), Hy2Password: randHex(32),
	})
	return &reg.Users[len(reg.Users)-1], nil
}

func managedUserInfo(u *ManagedUser, now time.Time) UserInfo {
	info := UserInfo{ID: u.ID, Name: u.Name, Enabled: u.Enabled, Status: "active", Protocols: append([]string{}, u.Protocols...)}
	if u.ExpiresAt != nil {
		at := u.ExpiresAt.UTC()
		info.ExpiresAt = &at
	}
	if !u.Enabled {
		info.Status = "disabled"
	} else if !u.active(now) {
		info.Status = "expired"
	}
	return info
}

func defaultUserInfo(st *State) UserInfo {
	return UserInfo{ID: defaultUserName, Name: defaultUserName, Enabled: true, Status: "active", Protocols: installedUserProtocols(st), Protected: true}
}

func (reg *UserRegistry) userInfo(st *State, ref string, now time.Time) (UserInfo, error) {
	if userIsDefault(ref) {
		return defaultUserInfo(st), nil
	}
	u, err := reg.findUser(ref)
	if err != nil {
		return UserInfo{}, err
	}
	return managedUserInfo(u, now), nil
}

func (reg *UserRegistry) userList(st *State, now time.Time) []UserInfo {
	users := []UserInfo{defaultUserInfo(st)}
	if reg != nil {
		for i := range reg.Users {
			users = append(users, managedUserInfo(&reg.Users[i], now))
		}
	}
	return users
}

func managedInboundUsers(reg *UserRegistry, protocol, fallback string, now time.Time) []any {
	users := []any{inboundUser(protocol, defaultUserName, fallback)}
	if reg != nil {
		for i := range reg.Users {
			u := &reg.Users[i]
			if !u.allows(protocol, now) {
				continue
			}
			var credential string
			switch protocol {
			case "reality":
				credential = u.RealityUUID
			case "ws":
				credential = u.WSUUID
			case "anytls":
				credential = u.AnyTLSPassword
			case "hy2":
				credential = u.Hy2Password
			}
			users = append(users, inboundUser(protocol, u.Name, credential))
		}
	}
	return users
}

func inboundUser(protocol, name, credential string) map[string]any {
	user := map[string]any{"name": name}
	switch protocol {
	case "reality":
		user["flow"], user["uuid"] = "xtls-rprx-vision", credential
	case "ws":
		user["uuid"] = credential
	default:
		user["password"] = credential
	}
	return user
}
