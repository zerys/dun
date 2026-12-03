package main

import (
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const userSubscriptionPrefix = "/subscriptions"

var errUserInactive = errors.New("用户已禁用或到期")

var subscriptionUsers subscriptionUserCache

type subscriptionRegistryStamp struct {
	present    bool
	dev, inode uint64
	size       int64
	mtime      unix.Timespec
	ctime      unix.Timespec
}

type subscriptionUserCache struct {
	mu    sync.Mutex
	stamp subscriptionRegistryStamp
	users []ManagedUser
}

func loadUserSubscription(token string) (*State, *ManagedUser, error) {
	return subscriptionUsers.lookup(systemUserStore(), dunConfigLockPath, token)
}

func (c *subscriptionUserCache) lookup(store userStore, lockPath, token string) (*State, *ManagedUser, error) {
	// Keep readers mutually exclusive with each other as well as with writers.
	// Overlapping shared readers can indefinitely postpone a waiting revocation.
	unlock, err := lockConfigFile(lockPath)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	if err := store.checkJournal(); err != nil {
		return nil, nil, err
	}
	users, err := c.read(store)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	for i := range users {
		user := &users[i]
		if subtle.ConstantTimeCompare([]byte(user.SubscriptionToken), []byte(token)) == 1 && user.active(now) {
			st, err := store.loadState()
			return st, user, err
		}
	}
	return nil, nil, errUserNotFound
}

// The caller holds the configuration lock. Publish only validated data
// and leave it immutable so other requests can keep reading it during a refresh.
func (c *subscriptionUserCache) read(store userStore) ([]ManagedUser, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	stamp, err := statSubscriptionRegistry(store.registry)
	if err == nil && stamp == c.stamp {
		return c.users, nil
	}
	c.stamp, c.users = subscriptionRegistryStamp{}, nil
	if err != nil || !stamp.present {
		return nil, err
	}
	data, err := store.readUsers()
	if err != nil {
		return nil, err
	}
	if current, err := statSubscriptionRegistry(store.registry); err != nil || current != stamp {
		return nil, errors.New("读取期间用户配置已变更")
	}
	c.stamp, c.users = stamp, data.Users
	return c.users, nil
}

func statSubscriptionRegistry(path string) (subscriptionRegistryStamp, error) {
	var st unix.Stat_t
	err := unix.Lstat(path, &st)
	if errors.Is(err, unix.ENOENT) {
		return subscriptionRegistryStamp{}, nil
	}
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0777 != 0600 || st.Uid != uint32(os.Geteuid()) {
		return subscriptionRegistryStamp{}, errors.New("无法读取受保护的用户配置")
	}
	// Linux ctime also changes on in-place writes that preserve size and mtime.
	return subscriptionRegistryStamp{present: true, dev: uint64(st.Dev), inode: uint64(st.Ino), size: st.Size, mtime: st.Mtim, ctime: st.Ctim}, nil
}

type ManagedUserLinks struct {
	Links []string `json:"links"`
	V2Ray string   `json:"v2ray_subscription,omitempty"`
	Clash string   `json:"clash_subscription,omitempty"`
}

// The projection only changes user credentials and protocol visibility. Shared listener and TLS settings stay untouched.
func managedUserSubscriptionState(st *State, user *ManagedUser, now time.Time) *State {
	view := *st
	view.Token = ""
	view.Reality, view.WS, view.AnyTLS, view.Hy2 = nil, nil, nil, nil
	if st.Reality != nil && st.TLS != nil && user.allows("reality", now) {
		reality := *st.Reality
		reality.UUID = user.RealityUUID
		view.Reality = &reality
	}
	if st.WS != nil && user.allows("ws", now) {
		ws := *st.WS
		ws.UUID = user.WSUUID
		view.WS = &ws
	}
	if st.AnyTLS != nil && st.TLS != nil && user.allows("anytls", now) {
		anyTLS := *st.AnyTLS
		anyTLS.Password = user.AnyTLSPassword
		view.AnyTLS = &anyTLS
	}
	if st.Hy2 != nil && st.TLS != nil && user.allows("hy2", now) {
		hy2 := *st.Hy2
		hy2.Password = user.Hy2Password
		view.Hy2 = &hy2
	}
	return &view
}

func managedUserLinks(st *State, user *ManagedUser, now time.Time) (*ManagedUserLinks, error) {
	if user == nil || !user.active(now) {
		return nil, errUserInactive
	}
	base := ""
	if origin := subscriptionOrigin(st); origin != "" {
		base = origin + userSubscriptionPrefix + "/" + user.SubscriptionToken
	}
	return managedUserLinksFromNodes(buildNodes(managedUserSubscriptionState(st, user, now)), base), nil
}

func defaultManagedUserLinks(st *State) *ManagedUserLinks {
	return managedUserLinksFromNodes(buildNodes(st), subBase(st))
}

func managedUserLinksFromNodes(nodes []node, base string) *ManagedUserLinks {
	links := &ManagedUserLinks{Links: make([]string, 0, len(nodes))}
	for _, entry := range nodes {
		links.Links = append(links.Links, entry.link)
	}
	if base != "" {
		links.V2Ray = base + "/sub"
		links.Clash = base + "/clash"
	}
	return links
}

func isUserSubscriptionPath(p string) bool {
	p = strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
	if p == userSubscriptionPrefix || strings.HasPrefix(p, userSubscriptionPrefix+"/") {
		return true
	}
	normalized := path.Clean(p)
	return normalized == userSubscriptionPrefix || strings.HasPrefix(normalized, userSubscriptionPrefix+"/")
}

func serveUserSubscription(w http.ResponseWriter, r *http.Request) {
	userSubscriptionHandler(w, r, loadUserSubscription)
}

func userSubscriptionHandler(w http.ResponseWriter, r *http.Request, lookup func(string) (*State, *ManagedUser, error)) {
	h := w.Header()
	h.Set("Cache-Control", "private, no-store")
	h.Set("Referrer-Policy", "no-referrer")
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) != 4 || parts[0] != "" || "/"+parts[1] != userSubscriptionPrefix || !userKeyPattern.MatchString(parts[2]) ||
		(parts[3] != "sub" && parts[3] != "clash") || r.URL.EscapedPath() != r.URL.Path {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	st, user, err := lookup(parts[2])
	now := time.Now()
	if err != nil || st == nil || user == nil || !user.active(now) {
		http.NotFound(w, r)
		return
	}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Profile-Update-Interval", "6")
	if parts[3] == "clash" {
		h.Set("Content-Disposition", "attachment; filename*=UTF-8''dun")
	}
	if r.Method == http.MethodHead {
		return
	}
	view := managedUserSubscriptionState(st, user, now)
	if parts[3] == "clash" {
		io.WriteString(w, subClash(view))
		return
	}
	io.WriteString(w, subV2ray(view))
}
