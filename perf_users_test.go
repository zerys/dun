package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var perfUserCounts = []int{0, 10, 50, 100}

type perfUserFixture struct {
	store             userStore
	subscriptions     subscriptionUserCache
	dir, lock, digest string
	state             *State
	reg               persistedUsers
	now               time.Time
	checks, restarts  int
}

func makePerfUserFixture(tb testing.TB, count int) *perfUserFixture {
	tb.Helper()
	f := &perfUserFixture{dir: tb.TempDir(), now: time.Now().UTC().Truncate(time.Second)}
	f.state = &State{
		IP4: "192.0.2.1", TLS: &TLSHost{Host: "node.example.org"},
		Reality: &Reality{Port: 7443, PubPort: 7443, Fallback: 7442, UUID: perfUserUUID(900), ShortID: "01abcd23"},
		AnyTLS:  &AnyTLS{Port: 8443, PubPort: 8443, Password: perfUserHex(901)},
		Hy2:     &Hy2{Port: 9443, PubPort: 9443, Password: perfUserHex(902), Obfs: perfUserHex(903)},
	}
	f.lock = filepath.Join(f.dir, "config.lock")
	f.digest = filepath.Join(f.dir, "api.sha256")
	statePath := filepath.Join(f.dir, "state.json")
	stateJSON, err := json.Marshal(f.state)
	if err != nil {
		tb.Fatal(err)
	}
	perfWrite(tb, statePath, stateJSON)
	f.store = userStore{
		registry: filepath.Join(f.dir, "users.json"), config: filepath.Join(f.dir, "sing-box.json"),
		journal: filepath.Join(f.dir, "users-transaction.json"), expiryStop: filepath.Join(f.dir, "users-expiry-stop"),
		loadState: func() (*State, error) {
			data, err := os.ReadFile(statePath)
			if err != nil {
				return nil, err
			}
			var state State
			return &state, json.Unmarshal(data, &state)
		},
		validate: func(string) error { f.checks++; return nil }, active: func() bool { return true },
		restart: func(*State) error { f.restarts++; return nil },
		stop:    func() error { return nil },
	}
	for i := 1; i <= count; i++ {
		expiry := f.now.Add(24 * time.Hour)
		f.reg.Users = append(f.reg.Users, ManagedUser{
			ID: perfUserUUID(i), Name: fmt.Sprintf("person-%03d", i), Enabled: true, ExpiresAt: &expiry,
			Protocols: []string{"reality", "anytls", "hy2"}, SubscriptionToken: perfUserHex(1000 + i),
			RealityUUID: perfUserUUID(2000 + i), WSUUID: perfUserUUID(3000 + i),
			AnyTLSPassword: perfUserHex(4000 + i), Hy2Password: perfUserHex(5000 + i),
		})
	}
	if count > 0 {
		perfWrite(tb, f.store.registry, f.registryJSON(tb))
	}
	perfWrite(tb, f.digest, []byte(f.tokenDigest()+"\n"))
	return f
}

func perfWrite(tb testing.TB, name string, p []byte) {
	tb.Helper()
	if err := os.WriteFile(name, p, 0600); err != nil {
		tb.Fatal(err)
	}
}

func perfUserHex(id int) string  { return fmt.Sprintf("%064x", id) }
func perfUserUUID(id int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", id) }

func (f *perfUserFixture) registryJSON(tb testing.TB) []byte {
	tb.Helper()
	data, err := json.MarshalIndent(f.reg, "", "  ")
	if err != nil {
		tb.Fatal(err)
	}
	return data
}

func (f *perfUserFixture) tokenDigest() string {
	digest := sha256.Sum256([]byte(perfUserHex(9999)))
	return hex.EncodeToString(digest[:])
}

func (f *perfUserFixture) authenticate(digest [32]byte) bool {
	saved, active, err := readUserAPIDigest(f.digest)
	return err == nil && active && subtle.ConstantTimeCompare(saved[:], digest[:]) == 1
}

func (f *perfUserFixture) apiHandler() *userAPIHandler {
	api := newUserAPIHandler(f.authenticate, func(req UserRequest, digest [32]byte) (UserResponse, error) {
		unlock, err := lockConfigFile(f.lock)
		if err != nil {
			return UserResponse{}, err
		}
		defer unlock()
		if !f.authenticate(digest) {
			return UserResponse{}, errUserAPIUnauthorized
		}
		return f.store.request(req, f.now)
	})
	api.configured = func() (bool, error) {
		_, active, err := readUserAPIDigest(f.digest)
		return active, err
	}
	return api
}

func perfAPIRequest(api *userAPIHandler, token string, replenish bool) int {
	if replenish {
		// Keep the admitted path reproducible for microbenchmarks. The request
		// still exercises the real admission and concurrent request limits.
		api.mu.Lock()
		api.available = userAPIBurst
		api.mu.Unlock()
	}
	r := httptest.NewRequest(http.MethodPost, userAPIPath, strings.NewReader(`{"action":"status"}`))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	api.ServeHTTP(w, r)
	return w.Code
}

func BenchmarkPerfUserRegistry(b *testing.B) {
	for _, count := range perfUserCounts {
		b.Run(fmt.Sprintf("users_%d", count), func(b *testing.B) {
			f := makePerfUserFixture(b, count)
			data := f.registryJSON(b)
			b.Run("file_only", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := readNATOriginFile(f.store.registry, true); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("decode_validate", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var reg persistedUsers
					if err := json.Unmarshal(data, &reg); err != nil {
						b.Fatal(err)
					}
					if err := reg.validate(); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("read_users", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := f.store.readUsers(); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
	b.Run("lock_uncontended", func(b *testing.B) {
		path := filepath.Join(b.TempDir(), "config.lock")
		b.ReportAllocs()
		for b.Loop() {
			unlock, err := lockConfigFile(path)
			if err != nil {
				b.Fatal(err)
			}
			unlock()
		}
	})
}

func (f *perfUserFixture) reconcile() error {
	unlock, err := lockConfigFile(f.lock)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = f.store.reconcile(f.now)
	return err
}

func BenchmarkPerfUserExpiry(b *testing.B) {
	b.Run("off_no_registry", func(b *testing.B) {
		f := makePerfUserFixture(b, 0)
		b.ReportAllocs()
		for b.Loop() {
			if exists(f.store.registry) || exists(f.store.journal) || exists(f.store.expiryStop) {
				b.Fatal("unexpected file in disabled expiry path")
			}
		}
	})
	for _, count := range perfUserCounts[1:] {
		b.Run(fmt.Sprintf("users_%d", count), func(b *testing.B) {
			for _, mode := range []string{"idle_future", "expired_already_applied", "expire_batch"} {
				b.Run(mode, func(b *testing.B) {
					f := makePerfUserFixture(b, count)
					before, _, err := marshalSBConfig(f.state, &f.reg.UserRegistry, f.now)
					if err != nil {
						b.Fatal(err)
					}
					if mode != "idle_future" {
						f.now = f.now.Add(25 * time.Hour)
					}
					applied, _, err := marshalSBConfig(f.state, &f.reg.UserRegistry, f.now)
					if err != nil {
						b.Fatal(err)
					}
					perfWrite(b, f.store.config, applied)
					b.ReportAllocs()
					for b.Loop() {
						if mode == "expire_batch" {
							b.StopTimer()
							perfWrite(b, f.store.config, before)
							b.StartTimer()
						}
						if err := f.reconcile(); err != nil {
							b.Fatal(err)
						}
					}
					want := 0
					if mode == "expire_batch" {
						want = b.N
					}
					if f.checks != want || f.restarts != want {
						b.Fatalf("checks=%d restarts=%d want %d", f.checks, f.restarts, want)
					}
					b.ReportMetric(float64(f.checks)/float64(b.N), "checks/op")
					b.ReportMetric(float64(f.restarts)/float64(b.N), "restarts/op")
				})
			}
		})
	}
}

func BenchmarkPerfUserAPI(b *testing.B) {
	for _, count := range perfUserCounts {
		b.Run(fmt.Sprintf("users_%d", count), func(b *testing.B) {
			for _, mode := range []string{"status_serial", "status_parallel_2", "status_parallel_4", "denied_wrong_token", "denied_wrong_token_parallel_4", "denied_rate_limit"} {
				b.Run(mode, func(b *testing.B) {
					f, token := makePerfUserFixture(b, count), perfUserHex(9999)
					api := f.apiHandler()
					want := http.StatusOK
					if strings.HasPrefix(mode, "denied_wrong_token") {
						token, want = perfUserHex(9998), http.StatusUnauthorized
					} else if mode == "denied_rate_limit" {
						want = http.StatusTooManyRequests
						api.available = 0
						// Test the rate-denied path without waiting for wall clock refill.
						api.updated = time.Now().Add(time.Hour)
					}
					b.ReportAllocs()
					if !strings.Contains(mode, "parallel") {
						for b.Loop() {
							if got := perfAPIRequest(api, token, want == http.StatusOK); got != want {
								b.Fatalf("HTTP %d, want %d", got, want)
							}
						}
						return
					}
					var admitted, rejected atomic.Int64
					if strings.HasSuffix(mode, "_4") {
						b.SetParallelism(2) // four workers when run with -cpu 2
					}
					b.ResetTimer()
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							switch got := perfAPIRequest(api, token, want == http.StatusOK); got {
							case want:
								admitted.Add(1)
							case http.StatusTooManyRequests:
								rejected.Add(1)
							default:
								b.Errorf("unexpected HTTP %d", got)
							}
						}
					})
					b.ReportMetric(100*float64(admitted.Load())/float64(b.N), "expected_%")
					b.ReportMetric(100*float64(rejected.Load())/float64(b.N), "HTTP429_%")
				})
			}
		})
	}
}

func (f *perfUserFixture) lookupSubscription(token string) (*State, *ManagedUser, error) {
	return f.subscriptions.lookup(f.store, f.lock, token)
}

func (f *perfUserFixture) lookupSubscriptionBefore(token string) (*State, *ManagedUser, error) {
	unlock, err := lockConfigFile(f.lock)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	if err := f.store.checkJournal(); err != nil {
		return nil, nil, err
	}
	data, err := f.store.readUsers()
	if err != nil {
		return nil, nil, err
	}
	for i := range data.Users {
		u := &data.Users[i]
		if subtle.ConstantTimeCompare([]byte(u.SubscriptionToken), []byte(token)) == 1 && u.active(time.Now()) {
			st, err := f.store.loadState()
			return st, u, err
		}
	}
	return nil, nil, errUserNotFound
}

func (f *perfUserFixture) subscription(format, token string) int {
	return perfSubscriptionRequest(f.lookupSubscription, format, token)
}

func perfSubscriptionRequest(lookup func(string) (*State, *ManagedUser, error), format, token string) int {
	r := httptest.NewRequest(http.MethodGet, userSubscriptionPrefix+"/"+token+"/"+format, nil)
	w := httptest.NewRecorder()
	userSubscriptionHandler(w, r, lookup)
	return w.Code
}

func BenchmarkPerfUserSubscription(b *testing.B) {
	for _, count := range perfUserCounts {
		b.Run(fmt.Sprintf("users_%d", count), func(b *testing.B) {
			f := makePerfUserFixture(b, count)
			for _, mode := range []string{"v2ray_hit", "clash_hit", "missing_token"} {
				if count == 0 && mode != "missing_token" {
					continue
				}
				b.Run(mode, func(b *testing.B) {
					token, format, want := perfUserHex(9998), "sub", http.StatusNotFound
					if mode != "missing_token" {
						token, want = f.reg.Users[len(f.reg.Users)-1].SubscriptionToken, http.StatusOK
					}
					if mode == "clash_hit" {
						format = "clash"
					}
					cases := []struct {
						name   string
						lookup func(string) (*State, *ManagedUser, error)
					}{
						{"before", f.lookupSubscriptionBefore},
						{"after", f.lookupSubscription},
					}
					for _, tc := range cases {
						b.Run(tc.name, func(b *testing.B) {
							b.ReportAllocs()
							for b.Loop() {
								if got := perfSubscriptionRequest(tc.lookup, format, token); got != want {
									b.Fatalf("HTTP %d, want %d", got, want)
								}
							}
						})
					}
				})
			}
		})
	}
}

func TestPerfUserResources(t *testing.T) {
	if os.Getenv("DUN_PERF_USER_RESOURCES") != "1" {
		t.Skip("set DUN_PERF_USER_RESOURCES=1 for the isolated resource audit")
	}
	f := makePerfUserFixture(t, 100)
	api := f.apiHandler()
	token := f.reg.Users[len(f.reg.Users)-1].SubscriptionToken
	cycle := func(repeat int) {
		for range repeat {
			if got := perfAPIRequest(api, perfUserHex(9999), true); got != http.StatusOK {
				t.Fatalf("API status HTTP %d", got)
			}
			if got := perfAPIRequest(api, perfUserHex(9998), false); got != http.StatusUnauthorized {
				t.Fatalf("API auth failure HTTP %d", got)
			}
			if got := f.subscription("clash", token); got != http.StatusOK {
				t.Fatalf("Clash HTTP %d", got)
			}
			if err := f.reconcile(); err != nil {
				t.Fatal(err)
			}
		}
	}
	snapshot := func(label string) (int, int, uint64) {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		goroutines := runtime.NumGoroutine()
		t.Logf("%s goroutines=%d fd=%d retained_heap=%d B", label, goroutines, len(fds), m.HeapAlloc)
		return goroutines, len(fds), m.HeapAlloc
	}
	cycle(100)
	g0, f0, h0 := snapshot("warm")
	cycle(2000)
	g1, f1, h1 := snapshot("after 2,000 cycles")
	cycle(2000)
	g2, f2, h2 := snapshot("after 4,000 cycles")
	if g0 != g1 || g1 != g2 || f0 != f1 || f1 != f2 || h2 > h1+256<<10 || h2 > h0+256<<10 || f.restarts != 0 {
		t.Fatalf("resources did not settle or an idle path restarted: goroutines %d/%d/%d FD %d/%d/%d heap %d/%d/%d restarts %d", g0, g1, g2, f0, f1, f2, h0, h1, h2, f.restarts)
	}
}

func TestPerfUserMutationRestarts(t *testing.T) {
	cases := []struct {
		name                            string
		request                         UserRequest
		disabled, expired, replay       bool
		wantRegistryChange, wantRestart bool
	}{
		{name: "active_expiry_extension", request: UserRequest{Action: "set_expire", Expires: "+30"}, wantRegistryChange: true},
		{name: "expire_now", request: UserRequest{Action: "set_expire", Expires: "-2"}, wantRegistryChange: true, wantRestart: true},
		{name: "renew_expired", request: UserRequest{Action: "set_expire", Expires: "+30"}, expired: true, wantRegistryChange: true, wantRestart: true},
		{name: "renew_disabled", request: UserRequest{Action: "set_expire", Expires: "+30"}, disabled: true, wantRegistryChange: true},
		{name: "disable_active", request: UserRequest{Action: "disable"}, wantRegistryChange: true, wantRestart: true},
		{name: "disable_already_disabled", request: UserRequest{Action: "disable"}, disabled: true},
		{name: "enable_disabled", request: UserRequest{Action: "enable"}, disabled: true, wantRegistryChange: true, wantRestart: true},
		{name: "enable_expired", request: UserRequest{Action: "enable"}, disabled: true, expired: true, wantRegistryChange: true},
		{name: "change_active_protocols", request: UserRequest{Action: "set_protocols", Protocols: []string{"reality"}}, wantRegistryChange: true, wantRestart: true},
		{name: "change_disabled_protocols", request: UserRequest{Action: "set_protocols", Protocols: []string{"reality"}}, disabled: true, wantRegistryChange: true},
		{name: "equivalent_protocol_list", request: UserRequest{Action: "set_protocols", Protocols: []string{"hysteria2", "anytls", "reality"}}},
		{name: "create_user", request: UserRequest{Action: "add", Name: "new-person"}, wantRegistryChange: true, wantRestart: true},
		{name: "delete_active", request: UserRequest{Action: "delete"}, wantRegistryChange: true, wantRestart: true},
		{name: "delete_disabled", request: UserRequest{Action: "delete"}, disabled: true, wantRegistryChange: true},
		{name: "replay_disable", request: UserRequest{Action: "disable", RequestID: "perf-replay-disable"}, replay: true},
		{name: "replay_renewal", request: UserRequest{Action: "set_expire", Expires: "+30", RequestID: "perf-replay-renewal"}, replay: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := makePerfUserFixture(t, 100)
			user := &f.reg.Users[0]
			user.Enabled = !tc.disabled
			if tc.expired {
				past := f.now.Add(-time.Hour)
				user.ExpiresAt = &past
			}
			if tc.request.Action != "add" {
				tc.request.User = user.Name
			}
			perfWrite(t, f.store.registry, f.registryJSON(t))
			initial, _, err := marshalSBConfig(f.state, &f.reg.UserRegistry, f.now)
			if err != nil {
				t.Fatal(err)
			}
			perfWrite(t, f.store.config, initial)
			request := func() {
				unlock, err := lockConfigFile(f.lock)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
				if _, err := f.store.request(tc.request, f.now); err != nil {
					t.Fatal(err)
				}
			}
			if tc.replay {
				request()
				wantFirst := 0
				if tc.request.Action == "disable" {
					wantFirst = 1
				}
				if f.checks != wantFirst || f.restarts != wantFirst {
					t.Fatalf("initial request: checks=%d restarts=%d want %d", f.checks, f.restarts, wantFirst)
				}
				f.checks, f.restarts = 0, 0
			}
			read := func(path string) []byte {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			beforeRegistry, beforeConfig := read(f.store.registry), read(f.store.config)
			request()
			registryChanged := !bytes.Equal(beforeRegistry, read(f.store.registry))
			config := read(f.store.config)
			configChanged := !bytes.Equal(beforeConfig, config)
			wantCalls := 0
			if tc.wantRestart {
				wantCalls = 1
			}
			t.Logf("registry_changed=%t config_changed=%t checks=%d restarts=%d", registryChanged, configChanged, f.checks, f.restarts)
			if registryChanged != tc.wantRegistryChange || configChanged != tc.wantRestart || f.checks != wantCalls || f.restarts != wantCalls {
				t.Fatalf("want registry change=%t config change=%t checks/restarts=%d", tc.wantRegistryChange, tc.wantRestart, wantCalls)
			}
			if err := f.store.checkJournal(); err != nil {
				t.Fatal(err)
			}
			saved, err := f.store.readUsers()
			if err != nil {
				t.Fatal(err)
			}
			wantConfig, _, err := marshalSBConfig(f.state, &saved.UserRegistry, f.now)
			if err != nil || !bytes.Equal(config, wantConfig) {
				t.Fatal("runtime configuration differs from the persisted users")
			}
		})
	}
}

func BenchmarkPerfUserDirectAPIDigest(b *testing.B) {
	const host = "api.example.org"
	cfg := userAPIHTTPSConfig{Host: host}
	cases := []struct {
		name, body, token            string
		wantStatus, wantDigestChecks int
		removeDigest                 bool
	}{
		{"disabled", `{"action":"status"}`, perfUserHex(9999), http.StatusNotFound, 1, true},
		{"no_header", `{"action":"status"}`, "", http.StatusUnauthorized, 1, false},
		{"malformed_bearer", `{"action":"status"}`, "bad", http.StatusUnauthorized, 1, false},
		{"wrong_token", `{"action":"status"}`, perfUserHex(9998), http.StatusUnauthorized, 2, false},
		{"valid_help", `{"action":"help"}`, perfUserHex(9999), http.StatusOK, 2, false},
		{"valid_status", `{"action":"status"}`, perfUserHex(9999), http.StatusOK, 3, false},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			f := makePerfUserFixture(b, 100)
			if tc.removeDigest {
				if err := os.Remove(f.digest); err != nil {
					b.Fatal(err)
				}
			}
			api := f.apiHandler()
			// These callbacks use the real protected digest lookup. The fixture
			// also repeats that lookup inside dispatch while holding the lock.
			configured, authenticate, dispatch := api.configured, api.authenticate, api.dispatch
			var digestChecks int
			api.configured = func() (bool, error) {
				digestChecks++
				return configured()
			}
			api.authenticate = func(digest [32]byte) bool {
				digestChecks++
				return authenticate(digest)
			}
			api.dispatch = func(req UserRequest, digest [32]byte) (UserResponse, error) {
				digestChecks++
				return dispatch(req, digest)
			}
			handler := cfg.handler(api)
			b.ReportAllocs()
			for b.Loop() {
				if tc.wantStatus == http.StatusOK {
					api.available = userAPIBurst // No parallel requests in this benchmark.
				}
				r := httptest.NewRequest(http.MethodPost, userAPIPath, strings.NewReader(tc.body))
				r.Host, r.TLS = host, &tls.ConnectionState{ServerName: host}
				r.Header.Set("Content-Type", "application/json")
				if tc.token != "" {
					r.Header.Set("Authorization", "Bearer "+tc.token)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != tc.wantStatus {
					b.Fatalf("HTTP %d, want %d", w.Code, tc.wantStatus)
				}
			}
			if digestChecks != b.N*tc.wantDigestChecks {
				b.Fatalf("digest checks=%d, want %d", digestChecks, b.N*tc.wantDigestChecks)
			}
			b.ReportMetric(float64(digestChecks)/float64(b.N), "digest-checks/op")
		})
	}
}
