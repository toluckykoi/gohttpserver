package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"

	"github.com/alecthomas/kingpin"
	"github.com/goji/httpauth"
	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
	proxyproto "github.com/pires/go-proxyproto"
	"gopkg.in/yaml.v3"

	"github.com/codeskyblue/gohttpserver/internal/admin"
	"github.com/codeskyblue/gohttpserver/internal/auth"
	"github.com/codeskyblue/gohttpserver/internal/frp"
	"github.com/codeskyblue/gohttpserver/internal/server"
	"github.com/codeskyblue/gohttpserver/internal/store"
	"github.com/codeskyblue/gohttpserver/internal/update"
	"github.com/codeskyblue/gohttpserver/internal/util"
	"github.com/codeskyblue/gohttpserver/internal/webdav"
	"github.com/codeskyblue/gohttpserver/internal/zipx"
	"github.com/gorilla/securecookie"
)

type Configure struct {
	Conf            *os.File `yaml:"-"`
	Addr            string   `yaml:"addr"`
	Port            int      `yaml:"port"`
	Root            string   `yaml:"root"`
	Prefix          string   `yaml:"prefix"`
	HTTPAuth        string   `yaml:"httpauth"`
	Cert            string   `yaml:"cert"`
	Key             string   `yaml:"key"`
	Theme           string   `yaml:"theme"`
	XHeaders        bool     `yaml:"xheaders"`
	Upload          bool     `yaml:"upload"`
	Delete          bool     `yaml:"delete"`
	Edit            bool     `yaml:"edit"`
	PlistProxy      string   `yaml:"plistproxy"`
	Title           string   `yaml:"title"`
	Debug           bool     `yaml:"debug"`
	GoogleTrackerID string   `yaml:"google-tracker-id"`
	Auth            struct {
		Type   string   `yaml:"type"`
		OpenID string   `yaml:"openid"`
		HTTP   []string `yaml:"http"`
		ID     string   `yaml:"id"`     // for oauth2
		Secret string   `yaml:"secret"` // for oauth2
	} `yaml:"auth"`
	DeepPathMaxDepth   int           `yaml:"deep-path-max-depth"`
	NoIndex            bool          `yaml:"no-index"`
	CORSOrigins        []string      `yaml:"cors-origins"`
	AllowPublicOauth2  bool          `yaml:"allow-public-oauth2"`
	PublicMetrics      bool          `yaml:"public-metrics"`
	Login              bool          `yaml:"login"`
	DB                 string        `yaml:"db"`
	SessionTTL         time.Duration `yaml:"session-ttl"`
	NetworkWaitTimeout time.Duration `yaml:"network-wait-timeout"`
	FRP                struct {
		Enabled    bool   `yaml:"enabled"`
		ServerAddr string `yaml:"serverAddr"`
		ServerPort int    `yaml:"serverPort"`
		AuthToken  string `yaml:"authToken"`
		ProxyName  string `yaml:"proxyName"`
		ProxyType  string `yaml:"proxyType"`
		LocalIP    string `yaml:"localIP"`
		LocalPort  int    `yaml:"localPort"`
		RemotePort int    `yaml:"remotePort"`
	} `yaml:"frp"`
	LogLevel  string `yaml:"log-level"`  // debug, info, warn, error
	LogFormat string `yaml:"log-format"` // json, text
}

var (
	defaultPlistProxy = "https://plistproxy.herokuapp.com/plist"
	defaultOpenID     = "https://login.netease.com/openid"
	gcfg              = Configure{}

	VERSION   = "unknown"
	BUILDTIME = "unknown time"
	GITCOMMIT = "unknown git commit"
	SITE      = "https://github.com/codeskyblue/gohttpserver"
)

// updateServerConfig 是内置的自我更新配置；Bearer 令牌可经 GHS_UPDATE_TOKEN 注入，BaseURL 置空则禁用更新。
// 更新源同时支持 http/https（明文 HTTP 启动时仅告警）；有条件时建议换成 https:// 以
// 消除包与 SHA-256 被链路中间人同时替换的风险。
var updateServerConfig = update.Options{
	BaseURL: "http://update.toluckykoi.com:50003/",
	App:     "gohttpserver",
	Channel: "stable",
	// package_type 必须与 update_core 后台登记一致，否则拿不到包。
	PackageTypes: map[string]string{
		"windows": "exe",
		"linux":   "bin",
		"macos":   "bin",
	},
	Interval: 12 * time.Hour, // 后台复查间隔；0 = 仅启动时检查
}

func versionMessage() string {
	t := template.Must(template.New("version").Parse(`GoHTTPServer
  Version:        {{.Version}}
  Go version:     {{.GoVersion}}
  OS/Arch:        {{.OSArch}}
  Git commit:     {{.GitCommit}}
  Built:          {{.Built}}
  Site:           {{.Site}}`))
	buf := bytes.NewBuffer(nil)
	t.Execute(buf, map[string]any{
		"Version":   VERSION,
		"GoVersion": runtime.Version(),
		"OSArch":    runtime.GOOS + "/" + runtime.GOARCH,
		"GitCommit": GITCOMMIT,
		"Built":     BUILDTIME,
		"Site":      SITE,
	})
	return buf.String()
}

func parseFlags() error {
	gcfg.Root = "./"
	gcfg.Port = 8000
	gcfg.Addr = ""
	gcfg.Theme = "black"
	gcfg.PlistProxy = defaultPlistProxy
	gcfg.Auth.OpenID = defaultOpenID
	gcfg.GoogleTrackerID = ""
	gcfg.Title = "Go HTTP File Server"
	gcfg.DeepPathMaxDepth = 5
	gcfg.NoIndex = false
	gcfg.NetworkWaitTimeout = 60 * time.Second

	kingpin.HelpFlag.Short('h')
	kingpin.Version(versionMessage())
	kingpin.Flag("conf", "config file path, yaml format").FileVar(&gcfg.Conf)
	kingpin.Flag("root", "root directory, default ./").Short('r').StringVar(&gcfg.Root)
	kingpin.Flag("prefix", "url prefix, eg /foo").StringVar(&gcfg.Prefix)
	kingpin.Flag("port", "listen port, default 8000").IntVar(&gcfg.Port)
	kingpin.Flag("addr", "listen address, eg 127.0.0.1:8000").Short('a').StringVar(&gcfg.Addr)
	kingpin.Flag("cert", "tls cert.pem path").StringVar(&gcfg.Cert)
	kingpin.Flag("key", "tls key.pem path").StringVar(&gcfg.Key)
	kingpin.Flag("auth-type", "Auth type <http|openid>").StringVar(&gcfg.Auth.Type)
	kingpin.Flag("auth-http", "HTTP basic auth (ex: user:pass)").StringsVar(&gcfg.Auth.HTTP)
	kingpin.Flag("auth-openid", "OpenID auth identity url").StringVar(&gcfg.Auth.OpenID)
	kingpin.Flag("theme", "web theme, one of <black|green>").StringVar(&gcfg.Theme)
	kingpin.Flag("upload", "enable upload support").BoolVar(&gcfg.Upload)
	kingpin.Flag("delete", "enable delete support").BoolVar(&gcfg.Delete)
	kingpin.Flag("edit", "enable file edit support").BoolVar(&gcfg.Edit)
	kingpin.Flag("xheaders", "used when behide nginx").BoolVar(&gcfg.XHeaders)
	kingpin.Flag("debug", "enable debug mode").BoolVar(&gcfg.Debug)
	kingpin.Flag("plistproxy", "plist proxy when server is not https").Short('p').StringVar(&gcfg.PlistProxy)
	kingpin.Flag("title", "server title").StringVar(&gcfg.Title)
	kingpin.Flag("google-tracker-id", "set to empty to disable it").StringVar(&gcfg.GoogleTrackerID)
	kingpin.Flag("deep-path-max-depth", "set to -1 to not combine dirs").IntVar(&gcfg.DeepPathMaxDepth)
	kingpin.Flag("no-index", "disable indexing").BoolVar(&gcfg.NoIndex)
	kingpin.Flag("cors-origins", "allowed CORS origins (repeatable; empty = no CORS, '*' = allow all [insecure])").StringsVar(&gcfg.CORSOrigins)
	kingpin.Flag("allow-public-oauth2", "allow oauth2-proxy mode on a non-loopback bind (insecure: only use behind a proxy that strips X-Auth-Request-*)").BoolVar(&gcfg.AllowPublicOauth2)
	kingpin.Flag("public-metrics", "expose /metrics and /-/sysinfo to non-loopback clients (default: localhost only). Required when Prometheus scrapes from another host.").BoolVar(&gcfg.PublicMetrics)
	kingpin.Flag("login", "enable username/password login gate (independent of --auth-type). When enabled, upload/delete/edit are automatically enabled too. Default credentials: admin/admin.").BoolVar(&gcfg.Login)
	kingpin.Flag("db", "path to the SQLite database file (default: ./gohttpserver.db in the working directory). Only used when --login is enabled.").StringVar(&gcfg.DB)
	kingpin.Flag("session-ttl", "how long a logged-in session stays valid before requiring re-login (default 12h). Set to 0 for browser-session cookies (expire when the browser closes).").Default("12h").DurationVar(&gcfg.SessionTTL)
	kingpin.Flag("network-wait-timeout", "wait up to this long at startup for a usable network interface before listening/starting FRP (0 disables, default 60s)").DurationVar(&gcfg.NetworkWaitTimeout)
	kingpin.Flag("log-level", "log level (debug, info, warn, error)").Default("info").StringVar(&gcfg.LogLevel)
	kingpin.Flag("log-format", "log output format (json, text)").Default("json").StringVar(&gcfg.LogFormat)

	kingpin.Parse() // 先解析一次，取出 conf 文件路径

	if gcfg.Conf != nil {
		defer func() {
			kingpin.Parse() // 再解析一次，命令行优先级高于配置文件
		}()
		ymlData, err := os.ReadFile(gcfg.Conf.Name())
		if err != nil {
			return err
		}
		return yaml.Unmarshal(ymlData, &gcfg)
	}
	return nil
}

func fixPrefix(prefix string) string {
	prefix = regexp.MustCompile(`/*$`).ReplaceAllString(prefix, "")
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	if prefix == "/" {
		prefix = ""
	}
	return prefix
}

// cors 按 --cors-origins 应用策略：未设置=仅同源，'*'=允许所有，否则只回显列出的 origin。
// OPTIONS 预检直接应答，不经过认证链。
func cors(allowedOrigins []string) func(http.Handler) http.Handler {
	allowAll := false
	allowSet := make(map[string]bool, len(allowedOrigins))
	for _, o := range allowedOrigins {
		if o == "*" {
			allowAll = true
		}
		allowSet[o] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origin != "" {
				switch {
				case allowAll:
					w.Header().Set("Access-Control-Allow-Origin", "*")
				case allowSet[origin]:
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Vary", "Origin")
				}
			}
			if allowAll || allowSet[origin] {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
				// 只允许应用实际用到的头，不使用 "*"
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Token, Authorization")
				w.Header().Set("Access-Control-Max-Age", "600")
			}
			if r.Method == "OPTIONS" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func multiBasicAuth(auths []string) func(http.Handler) http.Handler {
	userPassMap := make(map[string]string)
	for _, auth := range auths {
		userpass := strings.SplitN(auth, ":", 2)
		if len(userpass) == 2 {
			userPassMap[userpass[0]] = userpass[1]
		}
	}
	return httpauth.BasicAuth(httpauth.AuthOptions{
		Realm: "Restricted",
		AuthFunc: func(user, pass string, request *http.Request) bool {
			password, ok := userPassMap[user]
			if !ok {
				return false
			}
			givenPass := sha256.Sum256([]byte(pass))
			requiredPass := sha256.Sum256([]byte(password))
			return subtle.ConstantTimeCompare(givenPass[:], requiredPass[:]) == 1
		},
	})
}

func main() {
	if err := parseFlags(); err != nil {
		util.InitLogger(&slog.HandlerOptions{Level: slog.LevelInfo})
		slog.Error("parse flags failed", util.ErrorAttr(err))
		os.Exit(1)
	}

	util.InitLoggerWithConfig(util.LoggerConfig{
		Level:  util.LogLevel(gcfg.LogLevel),
		Format: util.LogFormat(gcfg.LogFormat),
	})
	// 开机自启时网卡/DHCP 往往晚于进程启动；先等待拿到可用单播地址，避免
	// 在只有 APIPA/链路本地地址时启动 FRP 与监听，也让 GetLocalIP 得到真实地址。
	if gcfg.NetworkWaitTimeout > 0 && !util.NetworkReady() {
		start := time.Now()
		slog.Info("waiting for network to become ready",
			slog.String("timeout", gcfg.NetworkWaitTimeout.String()))
		if util.WaitForNetwork(gcfg.NetworkWaitTimeout) {
			slog.Info("network is ready", slog.String("waited", time.Since(start).String()))
		} else {
			slog.Warn("network wait timed out; continuing startup (FRP will keep retrying)",
				slog.String("waited", time.Since(start).String()))
		}
	}

	// --login 隐含开启上传/删除/编辑，`--login --no-upload` 仍可写；只读服务请用其它 auth-type。
	if gcfg.Login {
		gcfg.Upload = true
		gcfg.Delete = true
		gcfg.Edit = true
	}
	if gcfg.Debug {
		debugCfg := gcfg
		debugCfg.Auth.HTTP = nil
		debugCfg.Auth.Secret = ""
		data, _ := yaml.Marshal(debugCfg)
		slog.Debug("config (secrets redacted)", slog.String("config", string(data)))
	}

	gcfg.Prefix = fixPrefix(gcfg.Prefix)
	if gcfg.Prefix != "" {
		slog.Info("url prefix configured", slog.String("prefix", gcfg.Prefix))
	}

	// TLS 参数必须成对：只给 --cert 或 --key 时旧逻辑静默按明文 HTTP 启动，
	// 运维会误以为已启用加密而把凭据与文件暴露在网络上。
	if (gcfg.Cert == "") != (gcfg.Key == "") {
		slog.Error("TLS requires both --cert and --key; refusing to start with TLS half-configured",
			slog.String("cert", gcfg.Cert), slog.String("key", gcfg.Key))
		os.Exit(1)
	}

	// Root 统一转绝对路径：相对 root（默认 ./）时 insideRoot 的前缀比较会误判全部
	// 子路径（Join("./","x")="x" 与 Clean 后的 "." 不构成前缀关系），文件 GET/上传/
	// 删除一律 400/403；绝对化同时保证 WebDAV chroot 与日志路径口径一致。
	absRoot, err := filepath.Abs(gcfg.Root)
	if err != nil {
		slog.Error("invalid --root path (cannot be made absolute)", util.ErrorAttr(err), slog.String("root", gcfg.Root))
		os.Exit(1)
	}
	gcfg.Root = absRoot

	ss := server.NewHTTPStaticServer(gcfg.Root, gcfg.NoIndex)
	ss.Assets = FrontendAssets
	ss.Prefix = gcfg.Prefix
	ss.Theme = gcfg.Theme
	ss.Title = gcfg.Title
	ss.GoogleTrackerID = gcfg.GoogleTrackerID
	ss.Upload = gcfg.Upload
	ss.Delete = gcfg.Delete
	ss.Edit = gcfg.Edit
	ss.AuthType = gcfg.Auth.Type
	ss.DeepPathMaxDepth = gcfg.DeepPathMaxDepth

	if gcfg.PlistProxy != "" {
		u, err := url.Parse(gcfg.PlistProxy)
		if err != nil {
			slog.Error("invalid plistproxy url", util.ErrorAttr(err))
			os.Exit(1)
		}
		u.Scheme = "https"
		ss.PlistProxy = u.String()
	}
	if ss.PlistProxy != "" {
		slog.Info("plistproxy configured", slog.String("url", ss.PlistProxy))
	}

	var hdlr http.Handler = ss

	hdlr = cors(gcfg.CORSOrigins)(hdlr)

	if gcfg.XHeaders {
		hdlr = handlers.ProxyHeaders(hdlr)
		// 仅在 --xheaders 时信任代理转发头，否则伪造 X-Forwarded-For 可绕过登录限流
		util.SetTrustProxyHeaders(true)
	}

	mainRouter := mux.NewRouter()

	mainRouter.Use(util.RequestIDMiddleware)

	// CSRF 纵深防御：拒绝带跨站 Origin 的写请求，挂在 mainRouter 上覆盖全部通道。
	mainRouter.Use(util.OriginCheckMiddleware)

	mainRouter.Use(util.LoggingMiddleware(util.Logger()))

	mainRouter.HandleFunc("/healthz", util.HealthCheckHandler(VERSION)).Methods("GET")
	mainRouter.HandleFunc("/-/healthz", util.HealthCheckHandler(VERSION)).Methods("GET")

	// 指标路径注册在 prefix 之前，抓取端不受 --prefix 影响。
	// SECURITY: 版本/指标默认仅 loopback 可见；远端抓取需显式 --public-metrics。
	metricsHandler := util.RestrictToLocalhost(gcfg.PublicMetrics, util.MetricsHandler(VERSION))
	mainRouter.Handle("/metrics", metricsHandler).Methods("GET", "HEAD")
	mainRouter.Handle("/-/metrics", metricsHandler).Methods("GET", "HEAD")

	router := mainRouter
	if gcfg.Prefix != "" {
		router = mainRouter.PathPrefix(gcfg.Prefix).Subrouter()
		// SECURITY(H1): 精确 prefix 路径（如 "/files" 不带尾斜杠）不被子路由的
		// PathPrefix("/") 命中，必须等全部认证中间件包装完成后再用最终 hdlr 注册
		//（见下方 PathPrefix("/") 之前）；若在此处提前注册，会以未认证的裸 handler
		// 抢先匹配，造成未认证目录列表/打包下载/上传。
		if gcfg.Prefix != "/" {
			mainRouter.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, gcfg.Prefix, http.StatusTemporaryRedirect)
			})
		}
	}

	if gcfg.Addr == "" {
		gcfg.Addr = fmt.Sprintf(":%d", gcfg.Port)
	}
	if !strings.Contains(gcfg.Addr, ":") {
		gcfg.Addr = ":" + gcfg.Addr
	}

	// 解析 FRP 本地地址：绑定通配地址时探测真实局域网 IP，绑定具体 IP 时仅私网段才采用，
	// 避免管理面板展示不可达地址。
	localIP := "127.0.0.1"
	localPort := gcfg.Port
	if gcfg.Addr != "" {
		if host, portStr, err := net.SplitHostPort(gcfg.Addr); err == nil {
			if host == "" || host == "0.0.0.0" || host == "::" {
				if lanIP := util.GetLocalIP(); lanIP != "" {
					localIP = lanIP
				}
			} else if parsed := net.ParseIP(host); parsed != nil && util.IsLANAddress(parsed) {
				localIP = host
			} else if lanIP := util.GetLocalIP(); lanIP != "" {
				localIP = lanIP
			}
			if p, err := strconv.Atoi(portStr); err == nil {
				localPort = p
			}
		}
	}

	// DB 放在工作目录而非 gcfg.Root：root 会被 HTTP 对外服务，放进去一次 GET 就能拿到密码哈希。
	dbPath := gcfg.DB
	if dbPath == "" {
		dbPath = "gohttpserver.db"
	}
	if absDB, absErr := filepath.Abs(dbPath); absErr == nil {
		dbPath = absDB
	}
	// 自定义 --db 文件名不在内置保护名单内，若落在对外服务的 root 下可被一次 GET 拿走；
	// 注册进 server/zipx/webdav 名单后与默认 DB 受同样的名字变体拦截。
	if gcfg.DB != "" {
		base := filepath.Base(filepath.ToSlash(filepath.Clean(dbPath)))
		server.RegisterServerStateName(base)
		zipx.RegisterServerStateName(base)
		webdav.RegisterServerStateName(base)
	}
	db, err := store.OpenDB(dbPath)
	if err != nil {
		slog.Error("open database failed", util.ErrorAttr(err), slog.String("path", dbPath))
		os.Exit(1)
	}
	slog.Info("database opened", slog.String("path", dbPath))
	// 自定义 --db 文件名可能是任意扩展名，通用 8.3 判定无法覆盖；Windows 上把
	// 实际生成的短名也加入保护名单，防止经 GOHTTP~1.BIN 一类别名读取凭据库。
	if gcfg.DB != "" && runtime.GOOS == "windows" {
		for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
			if short := util.WindowsShortPathName(p); short != "" {
				base := filepath.Base(short)
				server.RegisterServerStateName(base)
				zipx.RegisterServerStateName(base)
				webdav.RegisterServerStateName(base)
			}
		}
	}

	frpClient := frp.NewFRPClient(db)
	// 密钥与数据库同目录：服务重启/工作目录变化时不会生成新密钥导致历史密文无法解密。
	frpClient.SetEncryptionKeyPath(filepath.Join(filepath.Dir(dbPath), "frp-encryption.key"))

	dbFRPCfg, dbFRPEnabled, err := frpClient.LoadFromDB()
	if err != nil {
		slog.Error("FRP load config from DB failed", util.ErrorAttr(err))
	}

	// 用监听地址补齐 LocalIP/LocalPort

	frpLocalIP := gcfg.FRP.LocalIP
	if frpLocalIP == "" || frpLocalIP == "127.0.0.1" {
		frpLocalIP = localIP
	}
	frpLocalPort := gcfg.FRP.LocalPort
	if frpLocalPort == 0 {
		frpLocalPort = localPort
	}

	// 配置文件优先于数据库

	var frpCfg *frp.FRPConfig
	var frpEnabled bool
	frpFromFile := false

	if gcfg.FRP.Enabled || gcfg.FRP.ServerAddr != "" {
		frpFromFile = true
		frpCfg = &frp.FRPConfig{
			ServerAddr: gcfg.FRP.ServerAddr,
			ServerPort: gcfg.FRP.ServerPort,
			AuthToken:  gcfg.FRP.AuthToken,
			ProxyName:  gcfg.FRP.ProxyName,
			ProxyType:  gcfg.FRP.ProxyType,
			LocalIP:    frpLocalIP,
			LocalPort:  frpLocalPort,
			RemotePort: gcfg.FRP.RemotePort,
		}
		frpEnabled = gcfg.FRP.Enabled
	} else if dbFRPCfg != nil {
		frpCfg = dbFRPCfg
		frpEnabled = dbFRPEnabled
		// LocalIP/LocalPort 可在管理面板编辑，只在 DB 中尚无值时补齐，避免覆盖手动设置
		if frpCfg.LocalIP == "" || frpCfg.LocalIP == "127.0.0.1" {
			frpCfg.LocalIP = localIP
		}
		if frpCfg.LocalPort == 0 {
			frpCfg.LocalPort = localPort
		}
	}

	// SECURITY: FRP 隧道把服务整体发布到公网，隧道侧请求可伪造 X-Auth-Request-* 头获得会话，
	// 与 oauth2-proxy 同时启用等于裸奔到公网，拒绝启动并要求运维择一（或改用 --login）。
	if frpEnabled && frpCfg != nil && gcfg.Auth.Type == "oauth2-proxy" {
		slog.Error("refusing to start: FRP tunnel together with auth-type=oauth2-proxy is insecure",
			slog.String("reason", "clients reaching the service through the FRP tunnel can forge X-Auth-Request-* headers and gain a session; use --login instead or disable one of the two"))
		os.Exit(1)
	}

	if frpCfg != nil {
		// 先只应用并持久化配置/启用状态；真正 Start 放到 HTTP 监听成功之后。
		if frpFromFile {
			if err := frpClient.Configure(frpCfg, frpEnabled); err != nil {
				slog.Error("FRP config error", util.ErrorAttr(err))
				frpClient.AttachConfig(frpCfg, frpEnabled)
			}
		} else {
			frpClient.AttachConfig(frpCfg, frpEnabled)
		}
		slog.Info("FRP configuration loaded",
			slog.Bool("enabled", frpEnabled),
			slog.String("server", fmt.Sprintf("%s:%d", frpCfg.ServerAddr, frpCfg.ServerPort)),
			slog.Int("remote_port", frpCfg.RemotePort))
		if frpEnabled && frpCfg.ProxyProtocolVersion == "" {
			slog.Warn("FRP Proxy Protocol is disabled: tunneled requests will use the local proxy address, " +
				"so real client IPs, login/WebDAV rate limits and localhost-only endpoint checks are degraded; " +
				"enable Proxy Protocol v2 in the admin panel")
		}
	}

	// 登录闸门安装在其它 auth-type 之前，使其同样覆盖被包装的 handler；
	// 更新的"立即重启"经 restartCh 触发优雅停机，后台检查循环在 shutdownMgr 就绪后才启动。
	restartCh := make(chan struct{}, 1)
	var updSvc *update.Service
	var loginStateObj *auth.LoginState
	if gcfg.Login {
		auth.FrontendFS = frontendDistFS
		loginStateObj = auth.LoadLoginCredentials(db)
		// 登录路由必须在 catch-all 之前注册，否则 mux 不会把 /-/login 交给它
		auth.RegisterLoginRoutes(router, loginStateObj, true, gcfg.Prefix)
		hdlr = auth.LoginAuthMiddleware(gcfg.Prefix, loginStateObj, hdlr)

		// WebDAV 与管理 API 都依赖 loginStateObj，共用同一个 SQLite 句柄
		webdavState := webdav.LoadWebdavAccounts(db)
		usageStateObj := webdav.LoadUsageState(db)

		// 仅当用量表为空（全新 DB 或迁移）时才从磁盘播种，管理接口可强制刷新
		if usageStateObj.IsEmpty() {
			for _, acc := range webdavState.List() {
				full := filepath.Join(gcfg.Root, acc.RootPath)
				if err := usageStateObj.Recalculate(full, acc.ID); err != nil {
					slog.Error("webdav quota startup recalculate failed", util.ErrorAttr(err), slog.String("account_id", acc.ID))
				}
			}
		}

		webdavSrv := webdav.NewWebdavServer(gcfg.Root, webdavState, usageStateObj)
		slog.Info("WebDAV routes registered",
			slog.Bool("enabled", webdavState.IsEnabled()),
			slog.Int("accounts", len(webdavState.List())))
		// mux 的子路由只做同步匹配、不改写 r.URL.Path；--prefix 部署时 WebDAV 内部
		// 硬编码的 "/dav/" 判断与 x/net/webdav 的 Prefix 都必须看到去掉 prefix 的路径。
		var webdavHandler http.Handler = webdavSrv
		if gcfg.Prefix != "" {
			webdavHandler = http.StripPrefix(gcfg.Prefix, webdavSrv)
		}
		// 挂到子路由上让各动词共用 handler；PathPrefix 已含开头 "/dav/"，尾部通配是隐式的。
		router.PathPrefix("/dav/").Handler(webdavHandler)
		// gvfs 在发现阶段会不带尾斜杠探测该 collection
		router.Handle("/dav", webdavHandler)
		// 管理 API 位于登录闸门之后，未认证请求会重定向到 /-/login
		admin.RegisterRoutes(router, &admin.API{
			Login:     loginStateObj,
			Webdav:    webdavState,
			Usage:     usageStateObj,
			Root:      gcfg.Root,
			LocalAddr: gcfg.Addr,
			Prefix:    gcfg.Prefix,
			FRP:       frpClient,
			Version:   VERSION,
		})

		// 自我更新仅 --login 模式注册：下载并替换二进制是特权操作，不能暴露给匿名访客。
		if updateServerConfig.BaseURL != "" {
			opts := updateServerConfig // 拷贝一份，避免共享可变的 map/字段
			opts.CurrentVersion = VERSION
			opts.Restart = func() {
				select {
				case restartCh <- struct{}{}:
				default:
				}
			}
			if envToken := os.Getenv("GHS_UPDATE_TOKEN"); envToken != "" {
				opts.Token = envToken
			}
			svc, err := update.NewService(opts)
			if err != nil {
				// 配置非法只禁用更新功能，不影响文件服务正常启动。
				slog.Error("update service disabled", util.ErrorAttr(err))
			} else {
				update.RegisterRoutes(router, svc)
				updSvc = svc
			}
		}
	} else {
		// SECURITY: --login 关闭时不注册管理 API：非 login 会话会使 api.Login 为 nil 的代码
		// panic，不注册同时消除可发现的 401 攻击面。
	}

	var userHandlerRegistered bool
	switch gcfg.Auth.Type {
	case "http":
		hdlr = multiBasicAuth(gcfg.Auth.HTTP)(hdlr)
	case "openid":
		auth.HandleOpenID(router, gcfg.Auth.OpenID, false) // FIXME(ssx): set secure default to false
		userHandlerRegistered = true
		// case "github":
		// 	handleOAuth2ID(router, gcfg.Auth.Type, gcfg.Auth.ID, gcfg.Auth.Secret) // FIXME(ssx): set secure default to false
	case "oauth2-proxy":
		// 先把代理注入的身份头写入 session 再做下游鉴权，否则 .ghs.yml 按用户规则永不匹配
		hdlr = auth.Oauth2ProxyMiddleware(hdlr)
		auth.HandleOauth2(router)
		userHandlerRegistered = true
	}

	// 未注册认证模块时 /-/user 的默认实现：返回 session 中的用户，
	// 避免前端把已认证状态覆盖成 null 并退回登录页。
	if !userHandlerRegistered {
		router.HandleFunc("/-/user", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			if u := auth.UserFromLoginSession(r); u != nil {
				data, _ := json.Marshal(map[string]any{
					"name":     u.Name,
					"provider": u.Provider,
				})
				w.Write(data)
				return
			}
			w.Write([]byte("null"))
		}).Methods("GET")
	}

	// 内嵌 SPA 走 util.StaticAssets，为带哈希的资源提供 gzip 与 immutable 缓存
	router.PathPrefix("/-/frontend/").Handler(util.StaticAssets(
		http.StripPrefix(gcfg.Prefix+"/-/frontend/", http.FileServer(FrontendAssets))))

	// SECURITY: sysinfo 暴露版本号，默认仅 loopback 可见，与 /metrics 同策略。
	router.Handle("/-/sysinfo", util.RestrictToLocalhost(gcfg.PublicMetrics, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := json.Marshal(map[string]any{
			"version": VERSION,
			// 前端据此禁用更新入口：未注册时 POST 会落到文件上传 handler 返回难懂的 400
			"update_enabled": updSvc != nil,
		})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		w.Write(data)
	})))
	// SECURITY(H1): 精确 prefix 路径用包装完认证的最终 hdlr 注册（此时 hdlr 已含
	// LoginAuthMiddleware / BasicAuth 等），杜绝无闸门的裸 handler 被抢先匹配。
	if gcfg.Prefix != "" {
		mainRouter.Handle(gcfg.Prefix, hdlr)
	}
	router.PathPrefix("/").Handler(hdlr)

	if gcfg.Addr == "" {
		gcfg.Addr = fmt.Sprintf(":%d", gcfg.Port)
	}
	if !strings.Contains(gcfg.Addr, ":") {
		gcfg.Addr = ":" + gcfg.Addr
	}
	_, port, _ := net.SplitHostPort(gcfg.Addr)

	// oauth2-proxy 依赖可伪造的 X-Auth-Request-* 头，除非 --allow-public-oauth2 显式确认风险，否则拒绝非 loopback 启动。
	if gcfg.Auth.Type == "oauth2-proxy" && !gcfg.AllowPublicOauth2 && !auth.IsLoopbackAddr(gcfg.Addr) {
		slog.Error("refusing to start: oauth2-proxy on non-loopback is insecure",
			slog.String("addr", gcfg.Addr),
			slog.String("port", port),
			slog.String("reason", "clients can forge X-Auth-Request-* headers; bind to loopback or use --allow-public-oauth2 only behind a header-stripping proxy"))
		os.Exit(1)
	}
	slog.Info("server listening",
		slog.String("addr", gcfg.Addr),
		slog.String("local_ip", util.GetLocalIP()),
		slog.String("port", port),
	)

	srv := &http.Server{
		// SecurityHeaders 包住整个 router，使登录页、管理 API、WebDAV、/metrics 与内嵌 SPA 都带安全头
		Handler: util.SecurityHeaders(server.ContentSecurityPolicy)(mainRouter),
		Addr:    gcfg.Addr,
		// ReadHeaderTimeout 缓解 Slowloris；不设 Read/WriteTimeout 以免限制大文件上传下载耗时，
		// IdleTimeout 回收空闲 keep-alive。
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// --session-ttl 控制登录态有效期，0 表示浏览器会话 cookie；未设置 GHS_SESSION_KEY
	// 时每次重启生成新签名密钥，既有 cookie 全部失效。
	if sessionKey := os.Getenv("GHS_SESSION_KEY"); sessionKey != "" {
		// SECURITY: --session-ttl 0（浏览器会话 cookie）经 Store.MaxAge(0) 关闭了
		// securecookie 的服务端时间戳校验（securecookie.go:339 s.maxAge==0 跳过），
		// 此时若复用持久 GHS_SESSION_KEY，被窃取的 cookie 将永不过期、登出也无法
		// 吊销（登出只删浏览器侧 cookie）——重放窗口从有限 TTL 变为永久。这种矛盾的
		// 组合没有合法用途（既不要持久化登录态，又想要跨重启的密钥），直接拒绝启动，
		// 要求去掉两配置之一。
		if gcfg.SessionTTL <= 0 {
			slog.Error("GHS_SESSION_KEY with --session-ttl 0 makes session cookies never expire " +
				"(server-side timestamp check is disabled for browser-session cookies); " +
				"set a positive --session-ttl or unset GHS_SESSION_KEY")
			os.Exit(1)
		}
		auth.Store.Codecs = securecookie.CodecsFromPairs([]byte(sessionKey))
		slog.Info("using GHS_SESSION_KEY from environment for session signing")
		// securecookie 接受任意长度 key，但短 key 可被离线爆破伪造登录 cookie
		if len(sessionKey) < 32 {
			slog.Warn("GHS_SESSION_KEY is shorter than 32 bytes; session cookies are brute-forceable. "+
				"Use at least 32 random bytes, e.g. head -c 32 /dev/urandom | base64",
				slog.Int("length", len(sessionKey)))
		}
	} else {
		slog.Warn("GHS_SESSION_KEY not set; sessions will be invalidated on restart")
	}
	if gcfg.SessionTTL > 0 {
		// SECURITY(L1): 必须经 Store.MaxAge 同步 securecookie codec 的服务端时间戳校验；
		// 只改 Options.MaxAge 时 codec 仍是构造时的默认 30 天，复制的 cookie 值可在
		// 服务端重放，登出也只删浏览器侧 cookie。
		auth.Store.MaxAge(int(gcfg.SessionTTL.Seconds()))
	} else {
		auth.Store.MaxAge(0)
	}
	slog.Info("session cookie ttl configured", slog.String("ttl", gcfg.SessionTTL.String()))

	// 直连 TLS 或反代终止 TLS（--xheaders）时都把 session cookie 标记为 Secure：
	// 反代场景本进程看到的是明文 HTTP，浏览器侧仍是 https，不标记会在降级连接上外泄。
	if gcfg.Key != "" && gcfg.Cert != "" {
		auth.Store.Options.Secure = true
		slog.Info("session cookies marked Secure (direct TLS)")
	} else if gcfg.XHeaders {
		auth.Store.Options.Secure = true
		slog.Info("session cookies marked Secure (TLS terminated upstream; --xheaders)",
			slog.String("hint", "if you serve plain HTTP through the proxy, set --session-ttl accordingly"))
	}

	ln, err := net.Listen("tcp", gcfg.Addr)
	if err != nil {
		slog.Error("listen failed", util.ErrorAttr(err), slog.String("addr", gcfg.Addr))
		os.Exit(1)
	}

	// proxyproto 包装 listener 支持 PROXY protocol，使 FRP 开启时能传入真实客户端 IP；
	// SECURITY: 只信任“本机接口地址”来源的 PROXY 头（回环或本机 LAN IP）。
	// 同网段其他主机不能伪造来源，因此不能借 PROXY 头冒充 127.0.0.1 绕过
	// localhost-only 接口或来源 IP 限流；本机 FRP 走 LAN/loopback 都能传真实 IP。
	proxyLn := &proxyproto.Listener{
		Listener: ln,
		Policy: func(upstream net.Addr) (proxyproto.Policy, error) {
			host, _, _ := net.SplitHostPort(upstream.String())
			ip := net.ParseIP(host)
			if util.IsLocalIP(ip) {
				return proxyproto.USE, nil
			}
			return proxyproto.IGNORE, nil
		},
		ReadHeaderTimeout: 5 * time.Second,
	}

	// 后台 goroutine 中 Serve，主 goroutine 等 Serve 致命错误或终止信号；Shutdown 会关闭 listener，无需另调 Close。
	serveErr := make(chan error, 1)
	if gcfg.Key != "" && gcfg.Cert != "" {
		// 必须使用 ServeTLS 而非手搓 tls.NewListener + Serve：后者既不会加载证书，
		// 也不会配置 HTTP/2。ServeTLS 会完成证书加载、TLS 握手与 h2 协商，
		// 对大量前端静态资源与多路并发请求可显著减少连接与队头阻塞。
		srv.TLSConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
		go func() { serveErr <- srv.ServeTLS(proxyLn, gcfg.Cert, gcfg.Key) }()
	} else {
		go func() { serveErr <- srv.Serve(proxyLn) }()
	}

	// 本地 HTTP 服务已在监听（内核开始接收连接）后再启动 FRP 隧道，避免隧道
	// 先于目标服务就绪；此时网络等待/地址探测也已完成。
	if frpCfg != nil && frpEnabled {
		if err := frpClient.Start(); err != nil {
			slog.Error("FRP start error", util.ErrorAttr(err))
		} else {
			slog.Info("FRP tunnel started",
				slog.String("server", fmt.Sprintf("%s:%d", frpCfg.ServerAddr, frpCfg.ServerPort)),
				slog.Int("remote_port", frpCfg.RemotePort))
		}
	}

	// 优雅退出：HTTP 服务停止后才执行 cleanup（LIFO），保证在途请求全程持有可用 DB 句柄。
	shutdownMgr := util.NewShutdownManager(srv, util.Logger(), 30*time.Second)
	shutdownMgr.RegisterCleanup(func() error {
		slog.Info("closing database")
		return db.Close()
	})
	// 先于 DB 关闭停止 FRP，避免隧道继续把请求转发到正在退出的本地服务。
	shutdownMgr.RegisterCleanup(func() error {
		frpClient.Stop()
		return nil
	})
	if updSvc != nil {
		// cleanup 按 LIFO 执行：更新循环先于 DB 关闭被取消。
		shutdownMgr.RegisterCleanup(func() error {
			updSvc.Close()
			return nil
		})
		go updSvc.Run()
	}

	signalCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	select {
	case err := <-serveErr:
		// 除正常 Shutdown 外的 Serve 错误都视为致命，仍先跑 cleanup 释放资源再退出
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server stopped unexpectedly", util.ErrorAttr(err))
			if shutErr := shutdownMgr.Shutdown(); shutErr != nil {
				slog.Error("cleanup after server failure reported errors", util.ErrorAttr(shutErr))
			}
			os.Exit(1)
		}
	case <-restartCh:
		// 更新的"立即重启"：与信号退出同一套优雅停机，由 systemd 等守护进程以新版本拉起
		slog.Info("restart requested (update applied); shutting down")
		if err := shutdownMgr.Shutdown(); err != nil {
			slog.Error("graceful shutdown did not complete cleanly", util.ErrorAttr(err))
		}
		if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server stopped unexpectedly during shutdown", util.ErrorAttr(err))
		}
		os.Exit(0)
	case <-signalCtx.Done():
		slog.Info("shutdown signal received")
		if err := shutdownMgr.Shutdown(); err != nil {
			slog.Error("graceful shutdown did not complete cleanly", util.ErrorAttr(err))
		}
		// 等 Serve 观察到 listener 已关闭，避免进程退出与在途 goroutine 竞态
		if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server stopped unexpectedly during shutdown", util.ErrorAttr(err))
			os.Exit(1)
		}
	}
}
