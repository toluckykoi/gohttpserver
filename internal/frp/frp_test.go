package frp

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"

	storedb "github.com/codeskyblue/gohttpserver/internal/store"
)

// 旧版明文 token 若长度≥32 且恰好是合法 base64，GCM 校验必然失败；
// 必须回退为明文，否则升级后 FRP 配置整条无法加载。
func TestDecryptTokenLegacyPlaintextLookingLikeBase64(t *testing.T) {
	t.Chdir(t.TempDir())
	c := NewFRPClient(nil)

	legacy := "abcdefghijklmnopqrstuvwxyz012345" // 32 字符，合法 base64 字母表
	got, err := c.decryptToken(legacy)
	if err != nil {
		t.Fatalf("decrypt legacy plaintext: %v", err)
	}
	if got != legacy {
		t.Fatalf("decrypt legacy plaintext = %q, want %q", got, legacy)
	}
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	t.Chdir(t.TempDir())
	c := NewFRPClient(nil)

	const token = "supersecret-token"
	enc, err := c.encryptToken(token)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if enc == token {
		t.Fatal("token was not encrypted")
	}
	got, err := c.decryptToken(enc)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if got != token {
		t.Fatalf("decrypt = %q, want %q", got, token)
	}
}

// 并发首次使用时只允许产生一把 key，否则会有部分密文永远无法解密。
func TestGetOrCreateEncryptionKeyConcurrent(t *testing.T) {
	t.Chdir(t.TempDir())
	c := NewFRPClient(nil)

	const n = 16
	keys := make([][]byte, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			keys[i], errs[i] = c.getOrCreateEncryptionKey()
		}(i)
	}
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
		if !bytes.Equal(keys[i], keys[0]) {
			t.Fatalf("goroutine %d got a different key", i)
		}
	}
	info, err := os.Stat("frp-encryption.key")
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %o, want 600", info.Mode().Perm())
	}
}

// 损坏（长度非 32）的 key 文件必须 fail-closed：覆盖会生成新 key，使数据库里
// 已有的密文永久无法解密，且 decryptToken 会把它们误当明文继续使用。
func TestGetOrCreateEncryptionKeyRefusesCorruptedFile(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("frp-encryption.key", []byte("truncated"), 0600); err != nil {
		t.Fatal(err)
	}

	c := NewFRPClient(nil)
	if _, err := c.getOrCreateEncryptionKey(); err == nil {
		t.Fatal("corrupted key file was silently replaced")
	}

	raw, err := os.ReadFile("frp-encryption.key")
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "truncated" {
		t.Fatalf("corrupted key file was modified: %q", raw)
	}
}

// 密钥文件丢失后，合法 base64 的密文无法解密；此时绝不能把它当旧明文再加密，
// 否则数据库里的原密文被覆盖，即使找回旧 key 也无法恢复。
func TestDecryptTokenDoesNotMigrateUndecryptableCiphertext(t *testing.T) {
	t.Chdir(t.TempDir())
	c := NewFRPClient(nil)

	legacyLooking := "abcdefghijklmnopqrstuvwxyz012345"
	value, migratable, err := c.decryptTokenClassified(legacyLooking)
	if err != nil {
		t.Fatalf("decryptTokenClassified: %v", err)
	}
	if value != legacyLooking {
		t.Fatalf("value = %q, want the original string", value)
	}
	if migratable {
		t.Fatal("undecryptable base64 value was marked migratable; re-encryption could destroy the stored ciphertext")
	}
}

// Configure 必须持久化 enabled 状态但不启动服务，供 main 在 HTTP 监听成功后再 Start。
func TestConfigurePersistsWithoutStarting(t *testing.T) {
	t.Chdir(t.TempDir())
	db, err := storedb.OpenDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	c := NewFRPClient(db)
	cfg := &FRPConfig{
		ServerAddr: "frp.example.com",
		ServerPort: 7000,
		AuthToken:  "secret-token",
		ProxyName:  "files",
		ProxyType:  "tcp",
		LocalIP:    "127.0.0.1",
		LocalPort:  8000,
		RemotePort: 30000,
	}
	if err := c.Configure(cfg, true); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if c.running {
		t.Fatal("Configure started the client; it must only persist state")
	}

	loaded, enabled, err := c.LoadFromDB()
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	if !enabled {
		t.Fatal("enabled state was not persisted")
	}
	if loaded == nil || loaded.ServerAddr != cfg.ServerAddr || loaded.RemotePort != cfg.RemotePort {
		t.Fatalf("loaded config = %+v, want %+v", loaded, cfg)
	}
	if loaded.AuthToken != cfg.AuthToken {
		t.Fatalf("auth token round-trip = %q, want %q", loaded.AuthToken, cfg.AuthToken)
	}

	// DB 来源的配置只装入内存，不回写，避免把不可解密的历史密文重新加密覆盖。
	c.AttachConfig(cfg, false)
	if c.enabled {
		t.Fatal("AttachConfig did not apply enabled state")
	}
	_, enabledAfterAttach, err := c.LoadFromDB()
	if err != nil {
		t.Fatalf("LoadFromDB after AttachConfig: %v", err)
	}
	if !enabledAfterAttach {
		t.Fatal("AttachConfig unexpectedly rewrote the persisted enabled state")
	}
}

// 密钥文件必须跟随数据库目录，而不是随进程工作目录漂移。
func TestEncryptionKeyPathIsConfigurable(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "frp-encryption.key")

	c := NewFRPClient(nil)
	c.SetEncryptionKeyPath(keyPath)
	if _, err := c.encryptToken("secret"); err != nil {
		t.Fatalf("encryptToken: %v", err)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("configured key file was not created: %v", err)
	}
	if info.Size() != 32 {
		t.Fatalf("key size = %d, want 32", info.Size())
	}
	if _, err := os.Stat("frp-encryption.key"); !os.IsNotExist(err) {
		t.Fatalf("legacy CWD key file should not be created, stat err = %v", err)
	}
}

// 自定义密钥路径尚未创建时，必须把旧工作目录里的密钥迁移过去，避免历史密文失效。
func TestEncryptionKeyMigratesLegacyFile(t *testing.T) {
	t.Chdir(t.TempDir())
	legacyKey := bytes.Repeat([]byte{7}, 32)
	if err := os.WriteFile("frp-encryption.key", legacyKey, 0o600); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "frp-encryption.key")

	c := NewFRPClient(nil)
	c.SetEncryptionKeyPath(keyPath)
	if _, err := c.encryptToken("secret"); err != nil {
		t.Fatalf("encryptToken: %v", err)
	}
	migrated, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("legacy key was not migrated: %v", err)
	}
	if !bytes.Equal(migrated, legacyKey) {
		t.Fatal("migrated key differs from the legacy key")
	}
}
