package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUserStoreRetriesPersistAcrossRestart(t *testing.T) {
	t.Parallel()
	store, st, runtime := testUserStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	add := UserRequest{Action: "add", RequestID: "add-1", Expires: "1"}
	first, err := store.request(add, now)
	if err != nil || first.User == nil || first.User.Name == "" {
		t.Fatalf("first request: %v", err)
	}
	if user := first.User; user.ExpiresAt == nil || !user.ExpiresAt.Equal(now.AddDate(0, 0, 1)) {
		t.Fatal("unexpected initial expiry")
	}
	copyOfStore := store
	second, err := copyOfStore.request(add, now.Add(time.Second))
	if err != nil || second.User.ID != first.User.ID || runtime.restarts != 1 {
		t.Fatalf("retried create was not reused: %v, restarts %d", err, runtime.restarts)
	}
	add.Name = "different"
	if _, err := store.request(add, now); !errors.Is(err, errUserConflict) {
		t.Fatalf("same ID with different request: %v", err)
	}
	change := UserRequest{Action: "set_expire", User: first.User.ID, Expires: "+30", RequestID: "renew-1"}
	for _, clock := range []time.Time{now, now.Add(time.Minute)} {
		reply, err := copyOfStore.request(change, clock)
		if err != nil || !reply.User.ExpiresAt.Equal(now.AddDate(0, 0, 31)) {
			t.Fatalf("relative renewal was not reused: %v", err)
		}
	}
	if runtime.restarts != 1 {
		t.Fatalf("metadata-only expiry change restarted sing-box: %d", runtime.restarts)
	}
	private, _ := store.readUsers()
	public, err := store.request(UserRequest{Action: "status"}, now)
	encoded, _ := json.Marshal(public)
	if err != nil || len(public.Users) != 2 || bytes.Contains(encoded, []byte(private.Users[0].WSUUID)) || bytes.Contains(encoded, []byte(private.Users[0].SubscriptionToken)) {
		t.Fatal("status lost the default account or leaked credentials")
	}
	if !bytes.Contains(runtime.applied, []byte(st.WS.UUID)) {
		t.Fatal("existing default WS account was changed")
	}
}

func TestUserStoreRollsBackFailedActivation(t *testing.T) {
	t.Parallel()
	store, _, runtime := testUserStore(t)
	now := time.Now().UTC()
	baseline := append([]byte(nil), runtime.applied...)
	runtime.rejectRestarts = 1
	if _, err := store.request(UserRequest{Action: "add", Name: "new-user", RequestID: "activate-1"}, now); err == nil {
		t.Fatal("failed restart reported successful activation")
	}
	data, err := store.readUsers()
	conf, readErr := os.ReadFile(store.config)
	if err != nil || readErr != nil || len(data.Users) != 0 || len(data.Receipts) != 0 || !bytes.Equal(baseline, runtime.applied) || !bytes.Equal(baseline, conf) || store.checkJournal() != nil {
		t.Fatal("failed activation left user, receipt, config or journal behind")
	}
	if _, err := store.request(UserRequest{Action: "add", Name: "new-user", RequestID: "activate-1"}, now); err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
}

func TestUserStoreRecoversInterruptedTransaction(t *testing.T) {
	t.Parallel()
	store, _, runtime := testUserStore(t)
	now := time.Now().UTC()
	_, err := store.request(UserRequest{Action: "add", Name: "restart-user"}, now)
	if err != nil {
		t.Fatal(err)
	}
	oldRegistry, _ := readNATOriginFile(store.registry, true)
	oldConfig, _ := readNATOriginFile(store.config, true)
	journal, _ := json.Marshal(userTransaction{oldRegistry, oldConfig})
	if err := writeNATOriginFile(store.journal, journal, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeNATOriginFile(store.registry, []byte(`{"users":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeNATOriginFile(store.config, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.request(UserRequest{Action: "status"}, now); err == nil {
		t.Fatal("read exposed a partially committed registry")
	}
	if restarted, err := store.reconcile(now); err != nil || !restarted {
		t.Fatalf("recovery should report a confirmed restart: %v", err)
	}
	if !bytes.Equal(runtime.applied, oldConfig.Data) || store.checkJournal() != nil || runtime.restarts != 2 {
		t.Fatal("startup recovery failed to restore the previously committed configuration")
	}
}

func TestUserStoreExpiryRevokesAndDoesNotRestartRepeatedly(t *testing.T) {
	t.Parallel()
	store, _, runtime := testUserStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	for _, name := range []string{"expires-a", "expires-b"} {
		if _, err := store.request(UserRequest{Action: "add", Name: name, Expires: "1"}, now); err != nil {
			t.Fatal(err)
		}
	}
	data, err := store.readUsers()
	if err != nil || len(data.Users) != 2 {
		t.Fatal("missing added users")
	}
	for _, user := range data.Users {
		if !bytes.Contains(runtime.applied, []byte(user.WSUUID)) {
			t.Fatal("new credential not applied")
		}
	}
	clock := now.AddDate(0, 0, 1)
	if restarted, err := store.reconcile(clock); err != nil || !restarted {
		t.Fatalf("expiry should report a confirmed restart: %v", err)
	}
	if restarted, err := store.reconcile(clock); err != nil || restarted || runtime.restarts != 3 {
		t.Fatalf("expiry was not batched or restarted again: %v/%d", err, runtime.restarts)
	}
	for _, user := range data.Users {
		if bytes.Contains(runtime.applied, []byte(user.WSUUID)) {
			t.Fatal("expired credential still applied")
		}
	}
}

func TestUserStoreFailedExpiryStopsAndRecovers(t *testing.T) {
	t.Parallel()
	store, _, runtime := testUserStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := store.request(UserRequest{Action: "add", Name: "past-due", Expires: "1"}, now); err != nil {
		t.Fatal(err)
	}
	runtime.rejectRestarts = 1
	clock := now.AddDate(0, 0, 1)
	if restarted, err := store.reconcile(clock); err == nil || restarted || runtime.active || runtime.stops != 1 {
		t.Fatalf("failed expiry did not stop old runtime: %v", err)
	}
	if _, err := store.request(UserRequest{Action: "disable", User: "past-due"}, clock); err == nil {
		t.Fatal("mutation succeeded during an unconfirmed revocation")
	}
	if restarted, err := store.reconcile(clock); err != nil || !restarted || !runtime.active || bytes.Contains(runtime.applied, []byte(`"name": "past-due"`)) {
		t.Fatalf("failed expiry recovery: %v", err)
	}
}

func TestParseUserCLI(t *testing.T) {
	t.Parallel()
	add, err := parseUserCLI([]string{"add", "--protocols", "reality,ws", "some-user", "--expires", "30"})
	if err != nil || add.Name != "some-user" || add.Expires != "30" || strings.Join(add.Protocols, ",") != "reality,ws" {
		t.Fatalf("parsed add incorrectly: %+v, %v", add, err)
	}
	if _, err := parseUserCLI([]string{"set-expire", "person", "30", "extra"}); !errors.Is(err, errUserInvalid) {
		t.Fatalf("extra arguments: %v", err)
	}
}

func TestUserStoreConfigLockSerializesCompetingRequests(t *testing.T) {
	t.Parallel()
	store, _, runtime := testUserStore(t)
	lock := filepath.Join(filepath.Dir(store.registry), "config.lock")
	now := time.Now().UTC()
	results := make(chan UserResponse, 8)
	var workers sync.WaitGroup
	for i := 0; i < cap(results); i++ {
		workers.Go(func() {
			unlock, err := lockConfigFile(lock)
			if err != nil {
				t.Errorf("lock: %v", err)
				return
			}
			defer unlock()
			if i%2 == 0 {
				resp, err := store.request(UserRequest{Action: "add", Name: "retried-user", RequestID: "same-id"}, now)
				if err != nil {
					t.Errorf("retried create: %v", err)
					return
				}
				results <- resp
			} else {
				_, err := store.request(UserRequest{Action: "add"}, now)
				if err != nil {
					t.Errorf("parallel create: %v", err)
				}
			}
		})
	}
	workers.Wait()
	close(results)
	if len(results) != 4 {
		t.Fatalf("got %d retried results", len(results))
	}
	var id string
	for result := range results {
		if id == "" {
			id = result.User.ID
		}
		if result.User.ID != id {
			t.Fatal("repeated request created multiple users")
		}
	}
	data, err := store.readUsers()
	if err != nil || len(data.Users) != 5 || runtime.restarts != 5 {
		t.Fatalf("concurrent operations lost changes: %v (%d restarts)", err, runtime.restarts)
	}
}

type userTestRuntime struct {
	active                          bool
	applied                         []byte
	restarts, rejectRestarts, stops int
}

func testUserStore(t *testing.T) (userStore, *State, *userTestRuntime) {
	t.Helper()
	dir := t.TempDir()
	st := &State{WS: &WS{Host: "ws.example.org", Path: "/socket", Port: 8443, PubPort: 8443, Inner: 8000, UUID: "11111111-1111-4111-8111-111111111111"}}
	data, _, err := marshalSBConfig(st, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	runtime := &userTestRuntime{active: true, applied: data}
	store := userStore{
		registry: filepath.Join(dir, "users.json"), config: filepath.Join(dir, "sing-box.json"), journal: filepath.Join(dir, "journal.json"), expiryStop: filepath.Join(dir, "expiry-stop"),
		loadState: func() (*State, error) { return st, nil }, active: func() bool { return runtime.active },
		validate: func(path string) error {
			blob, err := os.ReadFile(path)
			if err != nil || !json.Valid(blob) {
				return errors.New("candidate is not valid JSON")
			}
			return nil
		}, stop: func() error { runtime.stops++; runtime.active = false; return nil },
	}
	store.restart = func(*State) error {
		runtime.restarts++
		if runtime.rejectRestarts > 0 {
			runtime.rejectRestarts--
			return errors.New("simulated restart failure")
		}
		var err error
		runtime.applied, err = os.ReadFile(store.config)
		runtime.active = err == nil
		return err
	}
	if err := writeNATOriginFile(store.config, data, 0600); err != nil {
		t.Fatal(err)
	}
	return store, st, runtime
}
