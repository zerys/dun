package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	userAPIPath        = "/api/v1/users"
	userAPIDigestFile  = baseDir + "/user-api.sha256"
	userAPIBodyLimit   = 8 << 10
	userAPIMaxInFlight = 2
	userAPIBurst       = 12
)

var errUserAPIUnauthorized = errors.New("管理 API 认证失败")

func readUserAPIDigest(filename string) ([32]byte, bool, error) {
	var digest [32]byte
	file, err := readNATOriginFile(filename, true)
	if err != nil {
		return digest, false, errors.New("管理 API 摘要文件无法读取或权限不正确")
	}
	if !file.Present {
		return digest, false, nil
	}
	if len(file.Data) != hex.EncodedLen(len(digest))+1 || file.Data[len(file.Data)-1] != '\n' {
		return digest, false, errors.New("管理 API 摘要文件格式无效")
	}
	if _, err := hex.Decode(digest[:], file.Data[:len(file.Data)-1]); err != nil {
		return digest, false, errors.New("管理 API 摘要文件格式无效")
	}
	return digest, true, nil
}

func checkUserAPIDigest(digest [32]byte) bool {
	saved, enabled, err := readUserAPIDigest(userAPIDigestFile)
	return err == nil && enabled && subtle.ConstantTimeCompare(saved[:], digest[:]) == 1
}

func userAPICredentialStatus() (bool, error) {
	_, enabled, err := readUserAPIDigest(userAPIDigestFile)
	return enabled, err
}

func checkUserAPIDisabled() error {
	enabled, err := userAPICredentialStatus()
	if err != nil {
		return err
	}
	if enabled {
		return errors.New("请先执行 dun api disable 停用远程管理 API")
	}
	return nil
}

func generateUserAPIToken(filename string) (string, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", errors.New("无法生成管理 API Token")
	}
	token := hex.EncodeToString(random[:])
	digest := sha256.Sum256([]byte(token))
	if err := writeNATOriginFile(filename, []byte(hex.EncodeToString(digest[:])+"\n"), 0600); err != nil {
		return "", errors.New("无法保存管理 API Token 摘要")
	}
	return token, nil
}

func userAPICommand(args []string) error {
	if len(args) == 0 || len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		fmt.Println("dun api status | enable | disable | rotate | help")
		fmt.Printf("管理请求 HTTPS POST %s，使用 Authorization: Bearer <API_TOKEN>\n", userAPIPath)
		fmt.Println("配置 /etc/dun/user-api-https.json 可使用独立 HTTPS，已有 Cloudflare NAT HTTPS 接入也可继续使用")
		fmt.Println("使用 action=help 查看请求格式；写请求需提供唯一 request_id 或 Idempotency-Key")
		return nil
	}
	if len(args) != 1 {
		return errors.New("用法可见 dun api help")
	}
	command := args[0]
	if command == "status" {
		enabled, err := userAPICredentialStatus()
		if err != nil {
			return err
		}
		if !enabled {
			cfg, err := loadUserAPIHTTPSConfig()
			if err != nil {
				return err
			}
			fmt.Println("远程管理 API 已停用")
			if cfg != nil {
				fmt.Printf("独立 HTTPS 已配置，启用后的入口为 %s%s\n", cfg.url(), userAPIPath)
			}
			return nil
		}
		endpoint, mode, err := checkCurrentUserAPIEndpoint((*userAPIHTTPSConfig).verify)
		if err != nil {
			return fmt.Errorf("管理 API 已配置，HTTPS 接入检查失败：%w", err)
		}
		fmt.Printf("远程管理 API 已启用，%s，入口为 %s\n", mode, endpoint)
		return nil
	}
	if command != "enable" && command != "disable" && command != "rotate" {
		return errors.New("未知 API 命令，用法可见 dun api help")
	}
	unlock, err := lockDunConfig()
	if err != nil {
		return err
	}
	defer unlock()
	unlockNAT, err := lockNATOrigin()
	if err != nil {
		return errUserBusy
	}
	defer unlockNAT()
	if err := checkInstalledUserBinary(); err != nil {
		return err
	}
	if command == "disable" {
		if err := removeNATOriginFile(userAPIDigestFile); err != nil {
			return errors.New("无法停用管理 API")
		}
		if svcActive(svcWeb) {
			if err := signalUserAPIHTTPSService(); err != nil {
				fmt.Printf("管理凭据已撤销，%v\n", err)
			}
		}
		fmt.Println("远程管理 API 已停用")
		return nil
	}
	enabled, err := userAPICredentialStatus()
	if err != nil {
		return err
	}
	var direct *userAPIHTTPSConfig
	if command == "enable" {
		if enabled {
			return errors.New("管理 API 已启用，需要新 Token 时使用 dun api rotate")
		}
		if _, _, err := checkCurrentUserAPIEndpoint(func(cfg *userAPIHTTPSConfig) error {
			direct = cfg
			_, _, err := cfg.certificate()
			return err
		}); err != nil {
			return err
		}
	} else if !enabled {
		return errors.New("管理 API 已停用，请先启用")
	}
	token, err := generateUserAPIToken(userAPIDigestFile)
	if direct != nil && err == nil {
		err = confirmUserAPIActivation(userAPIDigestFile, signalUserAPIHTTPSService, direct.awaitStart)
	}
	if err != nil {
		return err
	}
	fmt.Printf("管理 API Token（仅显示一次，请安全保存）\n%s\n", token)
	return nil
}

func confirmUserAPIActivation(digestFile string, notify, verify func() error) error {
	err := notify()
	if err == nil {
		err = verify()
	}
	if err == nil {
		return nil
	}
	if removeErr := removeNATOriginFile(digestFile); removeErr != nil {
		return fmt.Errorf("独立 HTTPS 启用失败，无法撤销新凭据，请立即运行 dun api disable：%w", err)
	}
	// The failed probe might have reached a server that has already bound the port.
	_ = notify()
	return fmt.Errorf("独立 HTTPS 启用失败，已撤销新凭据：%w", err)
}

func checkCurrentUserAPIEndpoint(verify func(*userAPIHTTPSConfig) error) (string, string, error) {
	st, err := loadStateStrict()
	if err != nil {
		return "", "", err
	}
	cfg, err := loadUserAPIHTTPSConfig()
	if err != nil {
		return "", "", err
	}
	return checkUserAPIEndpoint(st, cfg, verify, checkUserAPIOrigin)
}

func checkUserAPIEndpoint(st *State, cfg *userAPIHTTPSConfig, verifyDirect func(*userAPIHTTPSConfig) error, verifyNAT func(*State) error) (string, string, error) {
	if cfg != nil {
		if st == nil || !st.installed() {
			return "", "", errors.New("管理 API 需要已安装的 dun 入站协议")
		}
		if err := verifyDirect(cfg); err != nil {
			return "", "", fmt.Errorf("独立 HTTPS 检查失败，请核对配置、重启 dun 服务后重试：%w", err)
		}
		return cfg.url() + userAPIPath, "独立 HTTPS 监听已核验", nil
	}
	if err := verifyNAT(st); err != nil {
		return "", "", err
	}
	return "https://" + st.WS.Host + userAPIPath, "本地 HTTPS 和 Cloudflare Full (strict) 已核验", nil
}

func checkUserAPIOrigin(st *State) error {
	if !hasNATOriginWS(st) || !validNATOriginHostname(st.WS.Host) || !natCFID.MatchString(st.Zone.ID) {
		return errors.New("暂无可用管理 API 接入，请配置独立 HTTPS 或检查既有 Cloudflare NAT HTTPS 回源，详见 dun api help")
	}
	detectOS()
	if !serviceManagerReady() {
		return errors.New("管理 API 需要运行中的 systemd 或 OpenRC HTTPS 回源服务")
	}
	local := defaultNATOriginLocalPaths()
	snapshot, err := captureNATOriginLocal(local)
	if err != nil {
		return err
	}
	settings, err := inspectNATOriginLocal(local, snapshot, st.WS.Host)
	if err != nil {
		return err
	}
	if settings == nil || settings.Token == "" || !natOriginServiceConfigured(local, snapshot.DropIn) {
		return errors.New("管理 API 仅能通过已启用的 Cloudflare NAT HTTPS 回源访问")
	}
	if !svcActive(svcWeb) {
		return errors.New("dun 服务尚未运行")
	}
	if err := checkNATOriginService(natOriginEnvironment(local, settings.Gateway, settings.Token)); err != nil {
		return err
	}
	if err := verifyNATOriginTLS(st, settings.TLS); err != nil {
		return err
	}
	c := cfLoad()
	if c == nil {
		return errors.New("无法读取现有 Cloudflare 凭据以核对严格回源规则")
	}
	plan := natCFPlan{ZoneID: st.Zone.ID, Host: strings.ToLower(st.WS.Host)}
	return plan.CheckStrict(c)
}

func isUserAPIPath(p string) bool {
	p = strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
	if p == userAPIPath || strings.HasPrefix(p, userAPIPath+"/") {
		return true
	}
	cleaned := path.Clean(p)
	return cleaned == userAPIPath || strings.HasPrefix(cleaned, userAPIPath+"/")
}

func hasUserAPIBearer(r *http.Request, authenticate func([32]byte) bool) bool {
	for _, value := range r.Header.Values("Authorization") {
		if digest, ok := userAPIBearerDigest(value); ok && authenticate(digest) {
			return true
		}
	}
	return false
}

func userAPIBearerDigest(value string) ([32]byte, bool) {
	method, token, ok := strings.Cut(value, " ")
	if !ok || !strings.EqualFold(method, "Bearer") || !validNATOriginToken(token) {
		return [32]byte{}, false
	}
	return sha256.Sum256([]byte(token)), true
}

func userAPIHTTPSHost(r *http.Request, host string) bool {
	if r.TLS == nil || host == "" {
		return false
	}
	authority := r.Host
	if name, port, err := net.SplitHostPort(authority); err == nil {
		if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
			return false
		}
		authority = name
	}
	return strings.EqualFold(authority, host) && strings.EqualFold(r.TLS.ServerName, host)
}

type userAPIHandler struct {
	authenticate func([32]byte) bool
	dispatch     func(UserRequest, [32]byte) (UserResponse, error)
	configured   func() (bool, error)
	inFlight     chan struct{}
	mu           sync.Mutex
	available    float64
	updated      time.Time
}

func newUserAPIHandler(check func([32]byte) bool, dispatch func(UserRequest, [32]byte) (UserResponse, error)) *userAPIHandler {
	return &userAPIHandler{authenticate: check, dispatch: dispatch, inFlight: make(chan struct{}, userAPIMaxInFlight),
		available: userAPIBurst, updated: time.Now()}
}

func (h *userAPIHandler) admit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	h.available = min(userAPIBurst, h.available+now.Sub(h.updated).Seconds())
	h.updated = now
	if h.available < 1 {
		return false
	}
	h.available--
	return true
}

func (h *userAPIHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(5 * time.Second))
	_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
	userAPIHeaders(w)
	w.Header().Set("Connection", "close")
	select {
	case h.inFlight <- struct{}{}:
		defer func() { <-h.inFlight }()
	default:
		userAPIRateLimited(w)
		return
	}
	if h.configured != nil {
		enabled, err := h.configured()
		if !enabled || err != nil {
			userAPIUnavailable(w)
			return
		}
	}
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		userAPIUnauthorized(w)
		return
	}
	digest, ok := userAPIBearerDigest(values[0])
	if !ok || !h.authenticate(digest) {
		userAPIUnauthorized(w)
		return
	}
	if !h.admit() {
		userAPIRateLimited(w)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeUserAPIResponse(w, http.StatusMethodNotAllowed, userAPIResponse{Error: "管理 API 仅支持 POST"})
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeUserAPIResponse(w, http.StatusBadRequest, userAPIResponse{Error: "请在 JSON 请求体传参"})
		return
	}
	if r.ContentLength == 0 {
		writeUserAPIResponse(w, http.StatusBadRequest, userAPIHelp("缺少 action"))
		return
	}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if contentType != "application/json" {
		writeUserAPIResponse(w, http.StatusUnsupportedMediaType, userAPIResponse{Error: "需要 application/json 请求体"})
		return
	}
	if r.ContentLength > userAPIBodyLimit {
		writeUserAPIResponse(w, http.StatusRequestEntityTooLarge, userAPIResponse{Error: "请求体超过 8 KiB"})
		return
	}
	reader := http.MaxBytesReader(w, r.Body, userAPIBodyLimit)
	defer reader.Close()
	d := json.NewDecoder(reader)
	d.DisallowUnknownFields()
	var req *UserRequest
	err := d.Decode(&req)
	if err == nil {
		var extra json.RawMessage
		if next := d.Decode(&extra); next != io.EOF {
			if next == nil {
				next = errors.New("多个 JSON 值")
			}
			err = next
		}
	}
	var big *http.MaxBytesError
	switch {
	case errors.As(err, &big):
		writeUserAPIResponse(w, http.StatusRequestEntityTooLarge, userAPIResponse{Error: "请求体超过 8 KiB"})
		return
	case err != nil || req == nil:
		writeUserAPIResponse(w, http.StatusBadRequest, userAPIResponse{Error: "请求体须为单个有效 JSON 对象"})
		return
	}
	switch req.Action {
	case "help":
		writeUserAPIResponse(w, http.StatusOK, userAPIHelp(""))
		return
	case "status", "links":
	case "add", "disable", "enable", "delete", "set_expire", "set_protocols":
		ids := r.Header.Values("Idempotency-Key")
		if len(ids) == 1 && req.RequestID == "" {
			req.RequestID = ids[0]
		}
		if len(ids) > 1 || len(ids) == 1 && req.RequestID != ids[0] || req.RequestID == "" {
			writeUserAPIResponse(w, http.StatusBadRequest, userAPIResponse{Error: "写操作需要唯一 request_id 或 Idempotency-Key，两者同时设置时须一致"})
			return
		}
	default:
		writeUserAPIResponse(w, http.StatusBadRequest, userAPIHelp("缺少 action 或 action 无效"))
		return
	}
	result, err := h.dispatch(*req, digest)
	if err != nil {
		writeUserAPIError(w, err)
		return
	}
	status := http.StatusOK
	if req.Action == "add" {
		status = http.StatusCreated
	}
	writeUserAPIResponse(w, status, userAPIResponse{OK: true, UserResponse: result})
}

type userAPIResponse struct {
	OK           bool              `json:"ok"`
	Error        string            `json:"error,omitempty"`
	ValidActions []string          `json:"valid_actions,omitempty"`
	Actions      map[string]string `json:"actions,omitempty"`
	Retry        string            `json:"retry,omitempty"`
	UserResponse
}

func userAPIHelp(message string) userAPIResponse {
	return userAPIResponse{
		OK: message == "", Error: message,
		ValidActions: []string{"status", "add", "disable", "enable", "delete", "set_expire", "set_protocols", "links", "help"},
		Actions: map[string]string{
			"status":        "省略 user 列出用户，指定 user 获取详情；返回不含凭据",
			"add":           "可选 name 或 user（省略则自动命名）、days 或 expires、protocols（省略则选全部已安装协议）",
			"disable":       "指定 user，禁用用户；保留账号与到期时间",
			"enable":        "指定 user，解除手动禁用；过期账号亦需更新有效期",
			"delete":        "指定 user，删除用户；保护默认用户",
			"set_expire":    "指定 user，以及 days 或 expires（永久、天数或 RFC3339）",
			"set_protocols": "指定 user 及 protocols 列表，可选 reality、ws、anytls、hy2",
			"links":         "指定 user，返回该用户的节点及订阅；结果含凭据，请安全保存",
			"help":          "查看接口帮助",
		},
		Retry: "写操作须提供唯一 request_id 或 Idempotency-Key；超时重试应重用同一个 ID 及相同请求",
	}
}

func userAPIHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store, max-age=0")
	w.Header().Set("CDN-Cache-Control", "no-store")
	w.Header().Set("Vary", "Authorization")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func writeUserAPIResponse(w http.ResponseWriter, status int, body userAPIResponse) {
	userAPIHeaders(w)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func userAPIUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="dun-user-management"`)
	writeUserAPIResponse(w, http.StatusUnauthorized, userAPIResponse{Error: "管理 API 认证失败"})
}

func userAPIUnavailable(w http.ResponseWriter) {
	writeUserAPIResponse(w, http.StatusNotFound, userAPIResponse{Error: "此处无可用的管理 API"})
}

func userAPIRateLimited(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeUserAPIResponse(w, http.StatusTooManyRequests, userAPIResponse{Error: "管理 API 请求过多，请稍后重试"})
}

func writeUserAPIError(w http.ResponseWriter, err error) {
	status, message := http.StatusServiceUnavailable, "暂无法应用用户配置，请在服务端检查状态"
	switch {
	case errors.Is(err, errUserAPIUnauthorized):
		userAPIUnauthorized(w)
		return
	case errors.Is(err, errUserInvalid):
		status, message = http.StatusBadRequest, "用户请求参数无效，请查看帮助"
	case errors.Is(err, errUserNotFound):
		status, message = http.StatusNotFound, "用户不存在"
	case errors.Is(err, errUserExists):
		status, message = http.StatusConflict, "用户名已存在"
	case errors.Is(err, errUserProtected):
		status, message = http.StatusForbidden, "默认用户受到保护"
	case errors.Is(err, errUserInactive):
		status, message = http.StatusForbidden, "用户已停用或到期"
	case errors.Is(err, errUserLimit):
		status, message = http.StatusConflict, "已达到用户数量上限"
	case errors.Is(err, errUserBusy):
		w.Header().Set("Retry-After", "1")
		message = "用户配置正忙，请使用同一请求 ID 重试"
	case errors.Is(err, errUserConflict):
		status, message = http.StatusConflict, "请求 ID 已被不同的操作使用"
	}
	writeUserAPIResponse(w, status, userAPIResponse{Error: message})
}
