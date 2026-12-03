package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestSubscriptionCacheTracksUserChanges(t *testing.T) {
	t.Parallel()
	store, _, _ := testUserStore(t)
	lockPath := filepath.Join(filepath.Dir(store.registry), "config.lock")
	var cache subscriptionUserCache
	request := func(req UserRequest) {
		t.Helper()
		unlock, err := lockConfigFile(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if _, err := store.request(req, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	request(UserRequest{Action: "add", Name: "snapshot-test"})
	persisted, err := store.readUsers()
	if err != nil || len(persisted.Users) != 1 {
		t.Fatalf("read fixture: %v", err)
	}
	original := persisted.Users[0].SubscriptionToken
	check := func(token string, found bool, protocols ...string) {
		t.Helper()
		_, user, err := cache.lookup(store, lockPath, token)
		if !found && !errors.Is(err, errUserNotFound) {
			t.Fatalf("revoked token returned %v", err)
		}
		if found && (err != nil || user == nil || !slices.Equal(user.Protocols, protocols)) {
			t.Fatalf("lookup failed or returned old protocol grants: %v", err)
		}
	}
	check(original, true, "ws")

	unlock, err := lockConfigFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	// A subscription racing a writer must wait for the committed registry.
	lookupErr := make(chan error, 1)
	go func() {
		_, _, err := cache.lookup(store, lockPath, original)
		lookupErr <- err
	}()
	_, disableErr := store.request(UserRequest{Action: "disable", User: "snapshot-test"}, time.Now())
	unlock()
	if disableErr != nil {
		t.Fatal(disableErr)
	}
	if err := <-lookupErr; !errors.Is(err, errUserNotFound) {
		t.Fatalf("subscription used the pre-commit authorization: %v", err)
	}
	request(UserRequest{Action: "enable", User: "snapshot-test"})
	check(original, true, "ws")
	request(UserRequest{Action: "set_protocols", User: "snapshot-test", Protocols: []string{}})
	check(original, true)

	// An atomic replacement with the same size and mtime still invalidates the snapshot.
	info, err := os.Stat(store.registry)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err = store.readUsers()
	if err != nil {
		t.Fatal(err)
	}
	rotated := randHex(32)
	persisted.Users[0].SubscriptionToken = rotated
	blob, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil || int64(len(blob)) != info.Size() {
		t.Fatalf("fixture registry size changed: %v", err)
	}
	if err := writeNATOriginFile(store.registry, blob, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(store.registry, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	check(original, false)
	check(rotated, true)
	request(UserRequest{Action: "delete", User: "snapshot-test"})
	check(rotated, false)
}

func TestSubscriptionCacheRejectsInvalidRegistry(t *testing.T) {
	t.Parallel()
	store, _, _ := testUserStore(t)
	lockPath := filepath.Join(filepath.Dir(store.registry), "config.lock")
	var cache subscriptionUserCache
	if _, err := store.request(UserRequest{Action: "add", Name: "snapshot-test"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	persisted, err := store.readUsers()
	if err != nil {
		t.Fatal(err)
	}
	token := persisted.Users[0].SubscriptionToken
	check := func(valid bool) {
		t.Helper()
		_, user, err := cache.lookup(store, lockPath, token)
		if valid != (err == nil && user != nil) || (!valid && user != nil) {
			t.Fatalf("lookup validity %v, want %v", err == nil && user != nil, valid)
		}
	}
	check(true)
	if err := os.WriteFile(store.journal, []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.Remove(store.journal); err != nil {
		t.Fatal(err)
	}
	check(true)

	original, err := os.ReadFile(store.registry)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(store.registry)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := slices.Clone(original)
	corrupt[0] = '!'
	if err := os.WriteFile(store.registry, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(store.registry, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	check(false)
	check(false)
	if err := writeNATOriginFile(store.registry, original, 0600); err != nil {
		t.Fatal(err)
	}
	check(true)

	if err := os.Chmod(store.registry, 0644); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.Chmod(store.registry, 0600); err != nil {
		t.Fatal(err)
	}
	check(true)
	moved := store.registry + ".moved"
	if err := os.Rename(store.registry, moved); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.Symlink(moved, store.registry); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestSubscriptionCacheChecksExpiryOnEveryLookup(t *testing.T) {
	t.Parallel()
	store, _, _ := testUserStore(t)
	lockPath := filepath.Join(filepath.Dir(store.registry), "config.lock")
	var cache subscriptionUserCache
	now := time.Now()
	expires := now.Add(time.Second)
	if _, err := store.request(UserRequest{Action: "add", Name: "snapshot-test", Expires: expires.UTC().Format(time.RFC3339Nano)}, now); err != nil {
		t.Fatal(err)
	}
	persisted, err := store.readUsers()
	if err != nil {
		t.Fatal(err)
	}
	token := persisted.Users[0].SubscriptionToken
	if _, _, err := cache.lookup(store, lockPath, token); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(expires))
	if _, _, err := cache.lookup(store, lockPath, token); !errors.Is(err, errUserNotFound) {
		t.Fatalf("expired user returned %v", err)
	}
}
