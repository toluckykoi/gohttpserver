package frp

import (
	"bytes"
	"os"
	"sync"
	"testing"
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
