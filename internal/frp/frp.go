package frp

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fatedier/frp/client"
	"github.com/fatedier/frp/pkg/config/source"
	"github.com/fatedier/frp/pkg/config/v1"
)

// FRPClient 管理 FRP 客户端的生命周期。
type FRPClient struct {
	mu         sync.Mutex
	enabled    bool
	cfg        *FRPConfig
	running    bool
	ctx        context.Context // 当前运行轮次的 ctx，用于重启循环判断是否已被取代
	cancel     context.CancelFunc
	service    *client.Service
	stopCh     chan struct{}
	gen        uint64 // 运行代数，用于旧 goroutine defer 判断是否仍为当前轮次
	db         *sql.DB
	nameSuffix string // 进程级后缀，用于保证代理名唯一
	// keyPath 是 FRP token 加密密钥文件路径。默认相对当前工作目录；main 会把它
	// 固定到数据库同目录，避免服务重启/工作目录变化后生成新密钥导致旧密文失效。
	keyPath atomic.Value // string
}

// FRPConfig 保存 FRP 客户端配置。
type FRPConfig struct {
	ServerAddr           string // frps 主机（不含端口）
	ServerPort           int    // frps 端口
	AuthToken            string // frps 认证 token，落库前加密
	ProxyName            string // 注册到 frps 的代理名，不含进程级后缀
	ProxyType            string // frp 代理类型，如 "tcp"
	LocalIP              string // 代理转发到的本地地址
	LocalPort            int    // 代理转发到的本地端口
	RemotePort           int    // 在 frps 上开放的端口
	ProxyProtocolVersion string // v1 或 v2，为空表示禁用
}

// NewFRPClient 创建 FRP 客户端管理器。
func NewFRPClient(db *sql.DB) *FRPClient {
	c := &FRPClient{
		enabled:    false,
		running:    false,
		db:         db,
		nameSuffix: randomProxySuffix(),
	}
	c.keyPath.Store("frp-encryption.key")
	return c
}

// SetEncryptionKeyPath 设置 token 加密密钥文件路径；必须在 LoadFromDB/加密前调用。
func (c *FRPClient) SetEncryptionKeyPath(path string) {
	if path != "" {
		c.keyPath.Store(path)
	}
}

func (c *FRPClient) encryptionKeyFile() string {
	path, _ := c.keyPath.Load().(string)
	if path == "" {
		return "frp-encryption.key"
	}
	return path
}

// randomProxySuffix 返回 3 位随机后缀，避免共用同一 frps 的多实例代理名冲突。
func randomProxySuffix() string {
	const charset = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "xxx"
	}
	for i := range b {
		b[i] = charset[int(b[i])%len(charset)]
	}
	return string(b[:])
}

// registeredProxyName 返回发给 FRP 服务器的代理名（配置名 + 进程随机后缀）；
// 配置的 ProxyName 原样保留用于展示，避免后缀叠加。
func (c *FRPClient) registeredProxyName() string {
	if c.cfg == nil {
		return ""
	}
	name := c.cfg.ProxyName
	if name == "" {
		name = "gohttpserver"
	}
	return name + "-" + c.nameSuffix
}

func (c *FRPClient) getOrCreateEncryptionKey() ([]byte, error) {
	keyFile := c.encryptionKeyFile()

	// 旧安装的 key 可能在旧工作目录：自定义 DB 目录启用后，先尝试迁移到新路径，
	// 否则会用新生成的 key 覆盖/无法解密数据库里的 token 密文。
	if keyFile != "frp-encryption.key" {
		if _, err := os.Stat(keyFile); errors.Is(err, fs.ErrNotExist) {
			legacy, legacyErr := os.ReadFile("frp-encryption.key")
			switch {
			case legacyErr == nil && len(legacy) == 32:
				if err := writeEncryptionKeyFile(keyFile, legacy); err == nil {
					log.Printf("frp: migrated encryption key to %s", keyFile)
					return legacy, nil
				} else if errors.Is(err, fs.ErrExist) {
					return readCompleteEncryptionKey(keyFile)
				} else {
					log.Printf("frp: migrate encryption key to %s failed: %v; using legacy key location", keyFile, err)
					return legacy, nil
				}
			case legacyErr == nil:
				return nil, fmt.Errorf("encryption key frp-encryption.key is corrupted (want 32 bytes); restore or remove it")
			case !errors.Is(legacyErr, fs.ErrNotExist):
				return nil, fmt.Errorf("read legacy encryption key: %w", legacyErr)
			}
		}
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate encryption key: %w", err)
	}

	// 始终用 O_EXCL 抢创建：并发 SaveToDB 若各自生成 key，会有一半密文在重启后
	// 无法解密。抢输的一方等待胜者写完并回读同一把 key；已存在但长度异常的
	// key 文件视为损坏并 fail-closed，绝不覆盖——覆盖后旧密文将永久不可解。
	if err := writeEncryptionKeyFile(keyFile, key); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return readCompleteEncryptionKey(keyFile)
		}
		return nil, fmt.Errorf("save encryption key: %w", err)
	}
	return key, nil
}

// writeEncryptionKeyFile 以 O_EXCL 创建并写入完整 key；失败时清理半成品。
func writeEncryptionKeyFile(path string, key []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// readCompleteEncryptionKey 读取已存在的 key 文件。创建者可能刚用 O_EXCL 建好文件
// 但尚未写完，因此短暂等待其达到完整长度；超时仍不完整则按损坏处理（fail-closed）。
func readCompleteEncryptionKey(keyFile string) ([]byte, error) {
	deadline := time.Now().Add(time.Second)
	for {
		data, err := os.ReadFile(keyFile)
		if err == nil {
			if len(data) == 32 {
				return data, nil
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("read encryption key: %w", err)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("encryption key %s is corrupted or incomplete (want 32 bytes); restore or remove it", keyFile)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (c *FRPClient) encryptToken(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}

	key, err := c.getOrCreateEncryptionKey()
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("create cipher: %w", err)
	}

	aesGCM, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("create GCM: %w", err)
	}

	nonce := make([]byte, aesGCM.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}

	ciphertext := aesGCM.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(ciphertext), nil
}

func (c *FRPClient) decryptToken(encoded string) (string, error) {
	value, _, err := c.decryptTokenClassified(encoded)
	return value, err
}

// decryptTokenClassified 返回值、是否可安全迁移为密文以及错误。
// 只有「确定是旧版明文」的输入才可迁移：短值或非 base64。长度≥32 且是合法
// base64 但 AEAD 校验失败时，无法区分旧明文与「密钥丢失后的密文」——后者若
// 被再次加密，原密文将被永久覆盖且无从恢复，因此标记为不可迁移，原样保留。
func (c *FRPClient) decryptTokenClassified(encoded string) (string, bool, error) {
	if encoded == "" {
		return "", false, nil
	}

	// 过短或非 base64 的值按明文处理（旧格式），可安全迁移。
	if len(encoded) < 32 {
		return encoded, true, nil
	}

	ciphertext, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return encoded, true, nil
	}

	key, err := c.getOrCreateEncryptionKey()
	if err != nil {
		return "", false, err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", false, fmt.Errorf("create cipher: %w", err)
	}

	aesGCM, err := cipher.NewGCM(block)
	if err != nil {
		return "", false, fmt.Errorf("create GCM: %w", err)
	}

	nonceSize := aesGCM.NonceSize()
	if len(ciphertext) < nonceSize {
		return encoded, true, nil
	}

	nonce, ciphertext := ciphertext[:nonceSize], ciphertext[nonceSize:]
	plaintext, err := aesGCM.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		// 旧版明文 token 若长度≥32 且恰好是合法 base64（纯字母数字很常见），
		// 会走到这里；按历史明文处理，否则升级后整个 FRP 配置无法加载。
		// 不迁移：也可能只是密钥文件丢失，重加密会毁掉仍有恢复可能的密文。
		log.Printf("frp: stored auth token is not a valid ciphertext, using it as legacy plaintext (kept as-is)")
		return encoded, false, nil
	}

	return string(plaintext), false, nil
}

// LoadFromDB 从数据库加载 FRP 配置及启用状态。
func (c *FRPClient) LoadFromDB() (*FRPConfig, bool, error) {
	if c.db == nil {
		return nil, false, nil
	}

	var cfg FRPConfig
	var enabled bool
	var encryptedToken string
	err := c.db.QueryRow(`
		SELECT enabled, server_addr, server_port, auth_token, proxy_name, proxy_type,
		       local_ip, local_port, remote_port, proxy_protocol_version
		FROM frp_config WHERE id = 1
	`).Scan(&enabled, &cfg.ServerAddr, &cfg.ServerPort, &encryptedToken,
		&cfg.ProxyName, &cfg.ProxyType, &cfg.LocalIP, &cfg.LocalPort, &cfg.RemotePort,
		&cfg.ProxyProtocolVersion)

	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	// 明文 token 就地迁移为加密格式。
	var migratable bool
	cfg.AuthToken, migratable, err = c.decryptTokenClassified(encryptedToken)
	if err != nil {
		return nil, false, fmt.Errorf("decrypt auth token: %w", err)
	}
	if migratable && encryptedToken != "" && encryptedToken == cfg.AuthToken {
		if err := c.SaveToDB(&cfg, enabled); err != nil {
			log.Printf("frp: failed to migrate auth token to encrypted format: %v", err)
		} else {
			log.Printf("frp: migrated auth token to encrypted format")
		}
	}

	return &cfg, enabled, nil
}

// SaveToDB 将 FRP 配置保存到数据库。
func (c *FRPClient) SaveToDB(cfg *FRPConfig, enabled bool) error {
	if c.db == nil {
		return nil
	}

	encryptedToken, err := c.encryptToken(cfg.AuthToken)
	if err != nil {
		return fmt.Errorf("encrypt auth token: %w", err)
	}

	_, err = c.db.Exec(`
		INSERT OR REPLACE INTO frp_config
		(id, enabled, server_addr, server_port, auth_token, proxy_name, proxy_type,
		 local_ip, local_port, remote_port, proxy_protocol_version, updated_at)
		VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, enabled, cfg.ServerAddr, cfg.ServerPort, encryptedToken, cfg.ProxyName,
		cfg.ProxyType, cfg.LocalIP, cfg.LocalPort, cfg.RemotePort, cfg.ProxyProtocolVersion, time.Now().Unix())

	return err
}

// UpdateConfig 更新 FRP 配置，必要时重启客户端。
func (c *FRPClient) UpdateConfig(cfg *FRPConfig) error {
	c.Stop()

	c.mu.Lock()
	c.cfg = cfg
	enabled := c.enabled
	c.mu.Unlock()

	if err := c.SaveToDB(cfg, enabled); err != nil {
		log.Printf("FRP save config to DB error: %v", err)
	}

	if enabled && cfg != nil {
		return c.Start()
	}
	return nil
}

// AttachConfig 只把配置与启用状态装入内存，不写库、不启动。
// 数据库来源的配置已经在库中，启动时无需再加密 token 并回写（避免不可解密
// 密文被再次加密覆盖）；配置文件来源的配置走 Configure 持久化。
func (c *FRPClient) AttachConfig(cfg *FRPConfig, enabled bool) {
	if cfg == nil {
		return
	}
	c.Stop()

	c.mu.Lock()
	c.cfg = cfg
	c.enabled = enabled
	c.mu.Unlock()
}

// Configure 应用并持久化启动配置；调用方可在 HTTP 监听成功后再 Start。
func (c *FRPClient) Configure(cfg *FRPConfig, enabled bool) error {
	if cfg == nil {
		return nil
	}
	c.AttachConfig(cfg, enabled)
	return c.SaveToDB(cfg, enabled)
}

// SetEnabled 启用或禁用 FRP 客户端。
func (c *FRPClient) SetEnabled(enabled bool) error {
	c.mu.Lock()

	c.enabled = enabled

	if c.cfg != nil {
		if err := c.SaveToDB(c.cfg, enabled); err != nil {
			log.Printf("FRP save enabled state to DB error: %v", err)
		}
	}

	if enabled && c.cfg != nil {
		c.mu.Unlock()
		return c.Start()
	} else if !enabled {
		c.stopLocked()
	}
	c.mu.Unlock()
	return nil
}

// Start 启动 FRP 客户端。
func (c *FRPClient) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.running {
		return nil
	}

	if c.cfg == nil {
		return fmt.Errorf("FRP config not set")
	}

	// LoginFailExit=false：首次连接失败也持续重试，避免 frps 暂时不可达时隧道永久失效。
	loginFailExit := false
	clientCfg := &v1.ClientCommonConfig{
		ServerAddr:    c.cfg.ServerAddr,
		ServerPort:    c.cfg.ServerPort,
		LoginFailExit: &loginFailExit,
		Auth: v1.AuthClientConfig{
			Method: "token",
			Token:  c.cfg.AuthToken,
		},
	}
	clientCfg.Complete()

	proxyCfg := &v1.TCPProxyConfig{
		ProxyBaseConfig: v1.ProxyBaseConfig{
			Name: c.registeredProxyName(),
			Type: c.cfg.ProxyType,
			Transport: v1.ProxyTransport{
				ProxyProtocolVersion: c.cfg.ProxyProtocolVersion,
			},
		},
		RemotePort: c.cfg.RemotePort,
	}
	proxyCfg.LocalIP = c.cfg.LocalIP
	proxyCfg.LocalPort = c.cfg.LocalPort

	// 在持锁期间快照日志字段：goroutine 里直接读 c.cfg 会与 UpdateConfig 的替换产生数据竞争。
	localIP, localPort := c.cfg.LocalIP, c.cfg.LocalPort
	serverAddr, remotePort := c.cfg.ServerAddr, c.cfg.RemotePort
	proxyName := c.registeredProxyName()

	ctx, cancel := context.WithCancel(context.Background())
	c.ctx = ctx
	c.cancel = cancel
	c.stopCh = make(chan struct{})
	// 运行代数：每次 Start 递增，用于让旧 goroutine 的 defer 不误清新一轮的运行状态。
	c.gen++

	configSource := source.NewConfigSource()
	if err := configSource.ReplaceAll([]v1.ProxyConfigurer{proxyCfg}, nil); err != nil {
		cancel()
		close(c.stopCh)
		return fmt.Errorf("failed to set FRP proxies: %w", err)
	}

	aggregator := source.NewAggregator(configSource)

	svc, err := client.NewService(client.ServiceOptions{
		Common:                 clientCfg,
		ConfigSourceAggregator: aggregator,
	})
	if err != nil {
		cancel()
		close(c.stopCh)
		return fmt.Errorf("failed to create FRP service: %w", err)
	}
	c.service = svc

	// stopCh 先存局部变量再进 goroutine，避免与 Stop() 竞争（直接关 c.stopCh 不安全）。
	// myCtx/gen 用于检测本次运行是否已被 Stop 或新一轮 Start 取代。
	myCtx := ctx
	myGen := c.gen
	stopCh := c.stopCh
	go func() {
		defer func() {
			c.mu.Lock()
			// 仅当仍是本轮运行时才清理状态；若已被 Stop 或新一轮 Start 取代，
			// 不得覆盖新状态的 running/stopCh，否则会泄漏新 service 且状态错乱。
			if c.gen == myGen {
				c.running = false
				c.stopCh = nil
			}
			c.mu.Unlock()
			if stopCh != nil {
				close(stopCh)
			}
			if r := recover(); r != nil {
				log.Printf("FRP client panic: %v", r)
			}
		}()

		log.Printf("FRP client starting: %s:%d -> %s:%d (proxy: %s)",
			localIP, localPort, serverAddr, remotePort, proxyName)

		if err := svc.Run(ctx); err != nil {
			log.Printf("FRP client error: %v", err)
		}

		// Run 退出后（含登录失败退出）自动重启，失败则退避重试，直到 Stop 被调用。
		for {
			select {
			case <-myCtx.Done():
				return
			case <-time.After(5 * time.Second):
			}

			c.mu.Lock()
			// 已被 Stop、禁用，或本轮运行已被新一轮 Start 取代，则本 goroutine 直接退出。
			if !c.enabled || c.ctx != myCtx || c.gen != myGen {
				c.mu.Unlock()
				return
			}
			c.mu.Unlock()

			log.Printf("FRP client exited unexpectedly, restarting in 5s...")
			if err := c.restart(); err != nil {
				log.Printf("FRP client restart failed: %v", err)
				continue
			}
			return // restart 成功后由新的 goroutine 接管，本 goroutine 退出
		}
	}()

	c.running = true
	log.Println("FRP client started")
	return nil
}

// restart 在 Run 退出后重新启动客户端；成功返回 nil。
// 调用方 goroutine 不持有锁。
func (c *FRPClient) restart() error {
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return nil // 已被 Stop，无需重启
	}

	// 清理旧资源并置 running=false，让随后的 Start 能真正重建 service。
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	c.ctx = nil
	if c.service != nil {
		c.service.Close()
		c.service = nil
	}
	c.running = false
	c.mu.Unlock()

	// Start 内部会重新加锁，必须在锁外调用以避免死锁。
	return c.Start()
}

// stopLocked 停止 FRP 客户端；调用方必须持有锁。
func (c *FRPClient) stopLocked() {
	if !c.running {
		return
	}

	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}

	if c.service != nil {
		c.service.Close()
		c.service = nil
	}

	c.running = false
	log.Printf("FRP client stop signal sent")
}

// Stop 停止 FRP 客户端并等待其退出。
func (c *FRPClient) Stop() {
	c.mu.Lock()

	if !c.running {
		c.mu.Unlock()
		return
	}

	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}

	if c.service != nil {
		c.service.Close()
		c.service = nil
	}

	c.running = false

	// 释放锁前先取出 stopCh，并关闭，唤醒重启等待循环。
	stopCh := c.stopCh
	c.stopCh = nil
	c.mu.Unlock()

	// 在锁外等待，避免死锁。
	if stopCh != nil {
		select {
		case <-stopCh:
			log.Printf("FRP client stopped")
		case <-time.After(5 * time.Second):
			log.Printf("FRP client stop timeout")
		}
	}
}

// Status 返回 FRP 客户端当前状态。
func (c *FRPClient) Status() map[string]interface{} {
	c.mu.Lock()
	defer c.mu.Unlock()

	status := map[string]interface{}{
		"enabled": c.enabled,
		"running": c.running,
	}

	if c.cfg != nil {
		// 绝不通过 API 暴露 token 值；authTokenSet 让界面无需持有密钥即可显示"已配置"。
		status["config"] = map[string]interface{}{
			"serverAddr":           c.cfg.ServerAddr,
			"serverPort":           c.cfg.ServerPort,
			"authToken":            "",
			"authTokenSet":         c.cfg.AuthToken != "",
			"proxyName":            c.cfg.ProxyName,
			"registeredProxyName":  c.registeredProxyName(),
			"proxyType":            c.cfg.ProxyType,
			"localIP":              c.cfg.LocalIP,
			"localPort":            c.cfg.LocalPort,
			"remotePort":           c.cfg.RemotePort,
			"proxyProtocolVersion": c.cfg.ProxyProtocolVersion,
		}
	}

	return status
}
