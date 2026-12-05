package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"

	storedb "github.com/codeskyblue/gohttpserver/internal/store"
	"github.com/codeskyblue/gohttpserver/internal/util"
)

// loginProviderName 用于在会话中区分用户名密码登录与 OpenID/oauth2-proxy。
const loginProviderName = "login"

func init() {
	gob.Register(&LoginUser{})
}

// LoginUser 是内置 --login 流程登录后存入会话的用户值。
type LoginUser struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
}

// loginCredentials 对应 login_credentials 表的单例行（id=1）。
type loginCredentials struct {
	Username      string `json:"username"`
	PasswordSHA   string `json:"password_sha256"` // bcrypt 哈希；旧版本可能存十六进制 SHA-256
	CreatedAtUnix int64  `json:"created_at"`
	UpdatedAtUnix int64  `json:"updated_at"`
}

const (
	defaultUsername         = "admin"
	maxLoginAttemptsEntries = 10000 // loginAttempts 映射的硬上限
)

// 默认密码判定缓存（defaultPwdKnown 字段）的三态值。
const (
	defaultPwdUnknown int32 = iota // 尚未计算，需做一次 bcrypt
	defaultPwdTrue                 // 当前凭据仍是 admin/admin
	defaultPwdFalse                // 已确认不是默认密码
)

// LoginState 持有由互斥锁保护的内存登录凭据。
type LoginState struct {
	mu     sync.RWMutex
	creds  *loginCredentials
	db     *sql.DB
	dbPath string // 保留供测试重开同一数据库验证持久化

	// defaultPwdKnown 缓存 isDefaultPassword 的判定结果，凭据变化即失效。
	defaultPwdKnown atomic.Int32
	// credVersion 在每次凭据失效时递增；isDefaultPassword 只在版本未变时写回，
	// 避免「快照→bcrypt→Store」与并发改密交错时把过期结果永久写入缓存。
	credVersion atomic.Uint64

	rateLimitMu       sync.Mutex
	loginAttempts     map[string]*loginAttempt // 键为客户端 IP
	rateLimitEnabled  bool
	maxAttempts       int
	lockoutDuration   time.Duration
	maxAttemptEntries int
}

type loginAttempt struct {
	count       int
	inflight    int // 已通过检查、正在执行 bcrypt 的并发请求数，防止 check-then-act 绕过
	lastFail    time.Time
	lockedUntil time.Time
}

func LoadLoginCredentials(db *sql.DB) *LoginState {
	return LoadLoginCredentialsAt(db, "")
}

// LoadLoginCredentialsAt 记录数据库路径供测试验证持久化。
func LoadLoginCredentialsAt(db *sql.DB, path string) *LoginState {
	st := &LoginState{
		db:                db,
		dbPath:            path,
		loginAttempts:     make(map[string]*loginAttempt),
		rateLimitEnabled:  true,
		maxAttempts:       5,
		lockoutDuration:   15 * time.Minute,
		maxAttemptEntries: maxLoginAttemptsEntries,
	}
	st.startCleanupLoop()
	if db == nil {
		st.creds = defaultLoginCredentials()
		log.Println("login: database is nil; using in-memory default credentials (admin/admin)")
		return st
	}
	var c loginCredentials
	err := db.QueryRow(
		"SELECT username, password_sha256, created_at, updated_at FROM login_credentials WHERE id = 1",
	).Scan(&c.Username, &c.PasswordSHA, &c.CreatedAtUnix, &c.UpdatedAtUnix)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 全新数据库：还没有凭据行，使用默认口令并提示修改。
			st.creds = defaultLoginCredentials()
			log.Printf("login: no stored credentials; using in-memory default credentials (admin/admin). " +
				"Change the password via PUT /-/api/auth/password to persist a new one.")
			return st
		}
		// SECURITY(P3): 凭据库读取异常（损坏/被锁）时 fail-closed——凭据不可验证即拒绝
		// 登录，绝不回退到已知默认口令 admin/admin，否则任何能造成读取错误的攻击者
		// 都等于拿到了管理员凭据。修复数据库后重启即可恢复。
		st.creds = lockedLoginCredentials()
		log.Printf("login: failed to read credentials (%v); login is LOCKED until the database is repaired", err)
		return st
	}
	if c.Username == "" || c.PasswordSHA == "" {
		// 行存在但字段为空属于数据损坏，与读取异常同样 fail-closed。
		st.creds = lockedLoginCredentials()
		log.Printf("login: stored credentials missing username or password; login is LOCKED until the credentials are repaired")
		return st
	}
	st.creds = &c
	return st
}

// LoginFromDB 打开 path 处的数据库并加载凭据。
func LoginFromDB(path string) (*LoginState, error) {
	db, err := storedb.OpenDB(path)
	if err != nil {
		return nil, err
	}
	return LoadLoginCredentialsAt(db, path), nil
}

// defaultLoginCredentials 返回 admin/admin（bcrypt）。
func defaultLoginCredentials() *loginCredentials {
	now := time.Now().Unix()
	hash, err := Generate(defaultPassword)
	if err != nil {
		log.Fatalf("login: failed to generate default password hash: %v", err)
	}
	return &loginCredentials{
		Username:      defaultUsername,
		PasswordSHA:   hash,
		CreatedAtUnix: now,
		UpdatedAtUnix: now,
	}
}

// lockedLoginCredentials 返回不可能通过验证的凭据：密码哈希为随机 64 位十六进制串
// （走 legacy SHA-256 比较路径），任何口令都无法匹配。用于凭据库读取异常时
// fail-closed（P3），避免回退到已知默认口令。
func lockedLoginCredentials() *loginCredentials {
	now := time.Now().Unix()
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		// 系统随机源失败时退化为时间派生值；仍不可匹配，仅失去随机性。
		buf = []byte("locked:" + time.Now().String())
	}
	sum := sha256.Sum256(buf)
	return &loginCredentials{
		Username:      defaultUsername,
		PasswordSHA:   hex.EncodeToString(sum[:]),
		CreatedAtUnix: now,
		UpdatedAtUnix: now,
	}
}

// dummyLoginPasswordHash 是随机口令的合法 bcrypt 哈希，仅用于用户名错误时
// 消耗与真实校验相当的时间；任何输入都不会匹配。
const dummyLoginPasswordHash = "$2a$10$1BR0aCkd9ZCDDvzGHotGw.MlJZudjokYFd/dG8KGP3lUP6l7N.ypC"

func (s *LoginState) verify(username, password string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.creds == nil {
		return false
	}

	if username != s.creds.Username {
		// 用户名错误也执行一次完整 bcrypt，避免响应时间泄露改名后的管理员用户名。
		_ = NewPasswordHashFromStored(dummyLoginPasswordHash).Verify(password, nil)
		return false
	}

	ph := NewPasswordHashFromStored(s.creds.PasswordSHA)
	return ph.Verify(password, func(newHash string) {
		go s.upgradePasswordHash(newHash)
	})
}

func (s *LoginState) upgradePasswordHash(newHash string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// 再次确认仍是旧哈希（可能已被并发修改）
	if !isLegacySHA256Hash(s.creds.PasswordSHA) {
		return
	}

	s.creds.PasswordSHA = newHash
	s.creds.UpdatedAtUnix = time.Now().Unix()
	if err := s.saveLocked(); err != nil {
		log.Printf("login: failed to save upgraded password hash: %v", err)
		return
	}
	s.invalidateDefaultPasswordCache()
	log.Println("login: successfully upgraded password hash from SHA-256 to bcrypt")
}

// isDefaultPassword 判断当前凭据是否仍是 admin/admin。
// 判定结果按凭据缓存，命中零 bcrypt；未命中时锁内只快照，bcrypt 在锁外执行。
func (s *LoginState) isDefaultPassword() bool {
	switch s.defaultPwdKnown.Load() {
	case defaultPwdTrue:
		return true
	case defaultPwdFalse:
		return false
	}

	version := s.credVersion.Load()
	s.mu.RLock()
	var username, storedHash string
	if s.creds != nil {
		username, storedHash = s.creds.Username, s.creds.PasswordSHA
	}
	s.mu.RUnlock()
	if username == "" {
		return false
	}

	result := false
	if username == defaultUsername {
		ph := NewPasswordHashFromStored(storedHash)
		result = ph.IsDefaultPassword()
	}
	// 判定期间凭据若已变化（version 改变），丢弃本次结果，交由下一次请求重算。
	if s.credVersion.Load() != version {
		return result
	}
	if result {
		s.defaultPwdKnown.Store(defaultPwdTrue)
	} else {
		s.defaultPwdKnown.Store(defaultPwdFalse)
	}
	return result
}

// invalidateDefaultPasswordCache 在凭据变化后丢弃缓存的默认密码判定。
func (s *LoginState) invalidateDefaultPasswordCache() {
	// 先递增版本再清空：在途的旧判定看到版本不一致就不会把结果写回。
	s.credVersion.Add(1)
	s.defaultPwdKnown.Store(defaultPwdUnknown)
}

func (s *LoginState) changePassword(old, new string) error {
	if err := ValidatePassword(new); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.creds == nil {
		return errors.New("login: no credentials loaded")
	}

	ph := NewPasswordHashFromStored(s.creds.PasswordSHA)
	if !ph.Verify(old, nil) {
		return errors.New("invalid current password")
	}

	newHash, err := Generate(new)
	if err != nil {
		return errors.New("failed to hash password")
	}

	s.creds.PasswordSHA = newHash
	s.creds.UpdatedAtUnix = time.Now().Unix()
	if err := s.saveLocked(); err != nil {
		return err
	}
	s.invalidateDefaultPasswordCache()
	return nil
}

// ChangeUsername 更新存储的用户名；oldName 用于防御会话与磁盘状态不一致时误改他人账号。
func (s *LoginState) ChangeUsername(oldName, newName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.creds == nil {
		return errors.New("login: no credentials loaded")
	}
	if s.creds.Username != oldName {
		return errors.New("login: username changed concurrently; refusing rename")
	}
	s.creds.Username = newName
	s.creds.UpdatedAtUnix = time.Now().Unix()
	if err := s.saveLocked(); err != nil {
		return err
	}
	s.invalidateDefaultPasswordCache()
	return nil
}

func (s *LoginState) credsUsername() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.creds == nil {
		return "admin"
	}
	return s.creds.Username
}

// saveLocked upsert 单行凭据；调用方必须持有 s.mu。
func (s *LoginState) saveLocked() error {
	if s.creds == nil {
		return errors.New("login: no credentials loaded")
	}
	_, err := s.db.Exec(
		`INSERT INTO login_credentials (id, username, password_sha256, created_at, updated_at)
		 VALUES (1, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   username = excluded.username,
		   password_sha256 = excluded.password_sha256,
		   created_at = excluded.created_at,
		   updated_at = excluded.updated_at`,
		s.creds.Username, s.creds.PasswordSHA, s.creds.CreatedAtUnix, s.creds.UpdatedAtUnix,
	)
	return err
}

// checkRateLimit 在未锁定（或锁定已过期）时返回 true。
func (s *LoginState) checkRateLimit(ip string) bool {
	if !s.rateLimitEnabled {
		return true
	}

	s.rateLimitMu.Lock()
	defer s.rateLimitMu.Unlock()

	attempt, exists := s.loginAttempts[ip]
	if !exists {
		return true
	}

	if !attempt.lockedUntil.IsZero() && time.Now().After(attempt.lockedUntil) {
		// 锁定已过期，重置计数
		delete(s.loginAttempts, ip)
		return true
	}

	if !attempt.lockedUntil.IsZero() && time.Now().Before(attempt.lockedUntil) {
		return false
	}

	return true
}

func (s *LoginState) recordFailedLogin(ip string) {
	if !s.rateLimitEnabled {
		return
	}

	s.rateLimitMu.Lock()
	defer s.rateLimitMu.Unlock()

	attempt, exists := s.loginAttempts[ip]
	if !exists {
		// 硬上限：满时淘汰 lastFail 最旧的条目腾位后正常记录，否则新 IP 的失败
		// 不被记录而限流对新 IP 失效（fail-open）。
		if len(s.loginAttempts) >= s.maxAttemptEntries {
			s.evictOldestAttemptLocked()
			log.Printf("login: rate limit map full (%d entries), evicted oldest entry for new IP %s",
				s.maxAttemptEntries, ip)
		}
		attempt = &loginAttempt{
			count:    0,
			lastFail: time.Now(),
		}
		s.loginAttempts[ip] = attempt
	}

	s.recordFailureLocked(attempt, ip)
}

// recordFailureLocked 累加一次失败并视情况锁定；调用方必须持有 rateLimitMu。
func (s *LoginState) recordFailureLocked(attempt *loginAttempt, ip string) {
	attempt.count++
	attempt.lastFail = time.Now()

	if attempt.count >= s.maxAttempts {
		attempt.lockedUntil = time.Now().Add(s.lockoutDuration)
		log.Printf("login: IP %s locked out for %v after %d failed attempts",
			ip, s.lockoutDuration, attempt.count)
	}
}

// beginLoginAttempt 在 bcrypt 之前原子占位。checkRateLimit 只读不占位，
// 并发请求会同时通过检查并各自执行一次昂贵的哈希（在线爆破 + CPU DoS）；
// 这里把「已通过检查但尚未结算」的请求也计入上限。
func (s *LoginState) beginLoginAttempt(ip string) bool {
	if !s.rateLimitEnabled {
		return true
	}

	s.rateLimitMu.Lock()
	defer s.rateLimitMu.Unlock()

	now := time.Now()
	attempt, exists := s.loginAttempts[ip]
	if exists && !attempt.lockedUntil.IsZero() && now.After(attempt.lockedUntil) {
		delete(s.loginAttempts, ip)
		attempt, exists = nil, false
	}
	if exists && !attempt.lockedUntil.IsZero() {
		return false
	}
	if !exists {
		if len(s.loginAttempts) >= s.maxAttemptEntries {
			s.evictOldestAttemptLocked()
			log.Printf("login: rate limit map full (%d entries), evicted oldest entry for new IP %s",
				s.maxAttemptEntries, ip)
		}
		attempt = &loginAttempt{lastFail: now}
		s.loginAttempts[ip] = attempt
	}
	if attempt.count+attempt.inflight >= s.maxAttempts {
		return false
	}
	attempt.inflight++
	return true
}

// finishLoginAttempt 结算 beginLoginAttempt 的占位：成功清空记录，失败累加一次。
func (s *LoginState) finishLoginAttempt(ip string, success bool) {
	if !s.rateLimitEnabled {
		return
	}

	s.rateLimitMu.Lock()
	defer s.rateLimitMu.Unlock()

	attempt := s.loginAttempts[ip]
	if attempt == nil {
		return
	}
	if attempt.inflight > 0 {
		attempt.inflight--
	}
	if success {
		delete(s.loginAttempts, ip)
		return
	}
	s.recordFailureLocked(attempt, ip)
}

func (s *LoginState) recordSuccessfulLogin(ip string) {
	if !s.rateLimitEnabled {
		return
	}

	s.rateLimitMu.Lock()
	defer s.rateLimitMu.Unlock()

	delete(s.loginAttempts, ip)
}

// evictOldestAttemptLocked 删除 lastFail 最旧的条目；调用方必须持有 rateLimitMu。
func (s *LoginState) evictOldestAttemptLocked() {
	var oldestIP string
	var oldest time.Time
	first := true
	for ip, attempt := range s.loginAttempts {
		if first || attempt.lastFail.Before(oldest) {
			oldestIP, oldest, first = ip, attempt.lastFail, false
		}
	}
	if !first {
		delete(s.loginAttempts, oldestIP)
	}
}

func (s *LoginState) getRemainingAttempts(ip string) int {
	if !s.rateLimitEnabled {
		return s.maxAttempts
	}

	s.rateLimitMu.Lock()
	defer s.rateLimitMu.Unlock()

	attempt, exists := s.loginAttempts[ip]
	if !exists {
		return s.maxAttempts
	}

	remaining := s.maxAttempts - attempt.count
	if remaining < 0 {
		remaining = 0
	}
	return remaining
}

// startCleanupLoop 定期清理过期条目，防止 loginAttempts 无界增长。
func (s *LoginState) startCleanupLoop() {
	go func() {
		ticker := time.NewTicker(15 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			s.rateLimitMu.Lock()
			now := time.Now()
			for ip, attempt := range s.loginAttempts {
				if !attempt.lockedUntil.IsZero() && now.After(attempt.lockedUntil) {
					delete(s.loginAttempts, ip)
					continue
				}
				if now.Sub(attempt.lastFail) > 2*time.Hour {
					delete(s.loginAttempts, ip)
				}
			}
			s.rateLimitMu.Unlock()
		}
	}()
}

// loginWhitelist 列出启用 --login 时免认证的路径。
var loginWhitelist = []string{
	"/-/login",
	"/-/logout",
	"/-/user",
	"/-/sysinfo",
	"/-/api/auth/status",
	"/-/api/auth/password",
	"/-/frontend/",
	"/favicon.ico",
	"/favicon.png",
	// WebDAV 使用独立的 HTTP Basic Auth，不依赖会话 cookie。
	"/dav/",
}

func isLoginWhitelisted(path string) bool {
	// "/dav" 精确匹配：部分客户端（如 GNOME/gvfs）会在探测阶段访问它。
	if path == "/dav" {
		return true
	}
	for _, p := range loginWhitelist {
		// SECURITY: 精确名整串比较，目录型条目（以 "/" 结尾）才按前缀匹配；
		// 否则 "/-/login" 会放行 "/-/loginX" 等任意后缀路径穿透闸门。
		if path == p {
			return true
		}
		if strings.HasSuffix(p, "/") && strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// loginWantsJSON 判断是否应返回 401 JSON 而非 302 重定向。
func loginWantsJSON(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	if strings.Contains(accept, "application/json") {
		return true
	}
	if accept != "" && !strings.Contains(accept, "text/html") {
		return true
	}
	if accept == "" {
		return true
	}
	return false
}

// LoginAuthMiddleware 在启用 --login 时对所有请求做会话校验。
func LoginAuthMiddleware(prefix string, state *LoginState, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 同一请求内的会话校验与后续管理/文件处理器共享一次解码结果。
		r = WithSessionCache(r)
		checkPath := strings.TrimPrefix(r.URL.Path, prefix)
		if isLoginWhitelisted(checkPath) {
			next.ServeHTTP(w, r)
			return
		}

		if UserFromLoginSession(r) != nil {
			next.ServeHTTP(w, r)
			return
		}

		// 未认证：浏览器重定向，程序化客户端返回 401 JSON。
		if loginWantsJSON(r) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized","login_required":true}`))
			return
		}

		nextURL := safeNextURL(r, r.URL.RequestURI())
		// mux 的子路由只做前缀拼接、不改写 r.URL.Path，因此登录端点实际位于
		// prefix 之下；写死 "/-/login" 会让 --prefix 部署 302 到无路由的地址。
		loginURL := prefix + "/-/login?next=" + url.QueryEscape(nextURL)
		http.Redirect(w, r, loginURL, http.StatusFound)
	})
}

// UserFromLoginSession 从会话 cookie 中取出 *LoginUser；未认证或伪造请求返回 nil。
func UserFromLoginSession(r *http.Request) *LoginUser {
	session, _ := requestSession(r)
	val := session.Values["user"]
	if val == nil {
		return nil
	}
	u, ok := val.(*LoginUser)
	if !ok {
		return nil
	}
	return u
}

// siteRoot 返回部署根路径：未配置 prefix 时为 "/"，否则为 prefix+"/"。
func siteRoot(prefix string) string {
	if prefix == "" {
		return "/"
	}
	return prefix + "/"
}

// withPrefix 把默认根跳转补上 prefix；其他路径（通常已带 prefix）原样返回。
func withPrefix(prefix, path string) string {
	if path == "/" {
		return siteRoot(prefix)
	}
	return path
}

func handleLoginUI(prefix string, w http.ResponseWriter, r *http.Request) {
	if UserFromLoginSession(r) != nil {
		http.Redirect(w, r, siteRoot(prefix), http.StatusFound)
		return
	}
	data, err := FrontendFS.ReadFile("frontend/dist/index.html")
	if err != nil {
		http.Error(w, "login page unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data)
}

func handleLoginSubmit(state *LoginState, prefix string, w http.ResponseWriter, r *http.Request) {
	// 只给登录读取请求体设置截止时间：匿名慢速 body 不应长期占用连接，
	// 而文件上传等长耗时请求不能套用固定 ReadTimeout。处理完必须清空，
	// 否则同一 keep-alive 连接上空闲超过 30 秒后的下一个请求会读超时。
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()

	// SECURITY: 先限流请求体再解析表单，未认证客户端不能借 multipart 解析把数据缓冲到磁盘。
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	// ParseMultipartForm 同时兼容 multipart 与 url-encoded 表单。
	if err := r.ParseMultipartForm(32 << 20); err != nil && err != http.ErrNotMultipart {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	next := safeNextURL(r, r.FormValue("next"))

	if username == "" || password == "" {
		redirectToLoginWithError(prefix, w, r, next, "missing_credentials")
		return
	}

	clientIP := util.GetClientIP(r)
	// 先占位再校验：只读的 checkRateLimit 会让并发请求同时进入 bcrypt。
	if !state.beginLoginAttempt(clientIP) {
		log.Printf("login: rate limit exceeded for IP %s", util.SanitizeLogInput(clientIP))
		redirectToLoginWithError(prefix, w, r, next, "rate_limit_exceeded")
		return
	}

	ok := state.verify(username, password)
	state.finishLoginAttempt(clientIP, ok)
	if !ok {
		remaining := state.getRemainingAttempts(clientIP)
		log.Printf("login: failed login attempt from %s (remaining attempts: %d)", util.SanitizeLogInput(clientIP), remaining)
		redirectToLoginWithError(prefix, w, r, next, "invalid_credentials")
		return
	}

	// cookie 无法解码时 Store.Get 仍返回可用的空会话，故忽略错误直接写入新会话。
	session, _ := Store.Get(r, DefaultSessionName)
	session.Values["user"] = &LoginUser{
		Name:     username,
		Provider: loginProviderName,
	}
	if err := session.Save(r, w); err != nil {
		log.Printf("login: session save failed: %v", err)
		http.Error(w, "Session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, withPrefix(prefix, next), http.StatusFound)
}

func redirectToLoginWithError(prefix string, w http.ResponseWriter, r *http.Request, next, code string) {
	q := url.Values{}
	q.Set("next", next)
	q.Set("error", code)
	http.Redirect(w, r, prefix+"/-/login?"+q.Encode(), http.StatusFound)
}

// handleLoginLogout 清除会话中的 user 并重定向到 next（默认 /）；无会话时为空操作。
func handleLoginLogout(prefix string, w http.ResponseWriter, r *http.Request) {
	session, err := Store.Get(r, DefaultSessionName)
	if err == nil {
		delete(session.Values, "user")
		session.Options.MaxAge = -1
		_ = session.Save(r, w)
	}
	next := safeNextURL(r, r.FormValue("next"))
	http.Redirect(w, r, withPrefix(prefix, next), http.StatusFound)
}

// handleAuthStatus 返回登录是否启用以及当前请求是否已认证。
func handleAuthStatus(loginEnabled bool, state *LoginState) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		user := UserFromLoginSession(r)
		status := map[string]any{
			"login_enabled": loginEnabled,
		}
		if loginEnabled && user != nil {
			status["authenticated"] = true
			status["name"] = user.Name
			if state != nil && state.isDefaultPassword() {
				status["using_default_password"] = true
			}
		} else if loginEnabled {
			status["authenticated"] = false
		}
		_ = json.NewEncoder(w).Encode(status)
	})
}

// HandleChangePassword 接收 JSON {old, new}，认证通过且旧密码匹配时更新密码。
func HandleChangePassword(state *LoginState, w http.ResponseWriter, r *http.Request) {
	if UserFromLoginSession(r) == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	if err != nil {
		http.Error(w, "Body too large or unreadable", http.StatusBadRequest)
		return
	}
	var req struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}
	if err := state.changePassword(req.Old, req.New); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write([]byte(`{"success":true}`))
}

// RegisterLoginRoutes 在去掉前缀后的子路由上注册 --login 相关端点；/-/login 必须先于受保护的 / 兜底路由注册。
func RegisterLoginRoutes(router *mux.Router, state *LoginState, loginEnabled bool, prefix string) {
	router.HandleFunc("/-/login", func(w http.ResponseWriter, r *http.Request) {
		handleLoginUI(prefix, w, r)
	}).Methods("GET")
	router.HandleFunc("/-/login", func(w http.ResponseWriter, r *http.Request) {
		handleLoginSubmit(state, prefix, w, r)
	}).Methods("POST")

	router.HandleFunc("/-/logout", func(w http.ResponseWriter, r *http.Request) {
		handleLoginLogout(prefix, w, r)
	}).Methods("GET")
	router.HandleFunc("/-/api/auth/status", handleAuthStatus(loginEnabled, state).ServeHTTP).Methods("GET")
	router.HandleFunc("/-/api/auth/password", func(w http.ResponseWriter, r *http.Request) {
		HandleChangePassword(state, w, r)
	}).Methods("PUT")
}
