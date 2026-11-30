package main

import (
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
)

const userSubscriptionPrefix = "/subscriptions"

var errUserInactive = errors.New("用户已禁用或到期")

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
