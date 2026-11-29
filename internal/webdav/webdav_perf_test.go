package webdav

import (
	"testing"
	"time"

	"github.com/codeskyblue/gohttpserver/internal/auth"
	storedb "github.com/codeskyblue/gohttpserver/internal/store"
)

// 第 8 轮性能审查回归：凭据缓存与配额记账单行写。

func newPerfDavState(t *testing.T) *WebdavAccountState {
	t.Helper()
	db, err := storedb.OpenDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	st := LoadWebdavAccountsAt(db, ":memory:")
	if err := st.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	return st
}

// 缓存命中应绕过 bcrypt：用同机一次 bcrypt 的耗时作基线，第二次验证必须显著更快。
// 不能再用“破坏存储哈希仍能登录”来证明缓存——那是密码重置后旧凭据仍有效的漏洞。
func TestRound9CredCacheAvoidsBcrypt(t *testing.T) {
	st := newPerfDavState(t)
	acc, pw, err := st.CreateAccount(CreateAccountRequest{Remark: "cache"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DeleteAccount(acc.ID) })

	if _, _, ok := st.lookupCredCache("admin", pw); ok {
		t.Fatal("cache should be empty before any successful verify")
	}
	if _, ok := st.VerifyWebdav("admin", pw); !ok {
		t.Fatal("first verify should succeed")
	}

	// 同机 bcrypt 基线，避免固定阈值在慢机器上误报。
	bcryptStart := time.Now()
	if _, err := auth.Generate("cache-baseline"); err != nil {
		t.Fatal(err)
	}
	bcryptCost := time.Since(bcryptStart)

	start := time.Now()
	if _, ok := st.VerifyWebdav("admin", pw); !ok {
		t.Fatal("second verify should succeed")
	}
	if elapsed := time.Since(start); elapsed > bcryptCost/2 {
		t.Errorf("cache hit took %v, bcrypt baseline %v: likely re-ran bcrypt", elapsed, bcryptCost)
	}
	if _, _, ok := st.lookupCredCache("admin", pw); !ok {
		t.Error("successful verify should populate credential cache")
	}

	// 哈希变更（密码重置）后，缓存不得继续放行旧密码。
	st.mu.Lock()
	for i := range st.data.Accounts {
		if st.data.Accounts[i].ID == acc.ID {
			st.data.Accounts[i].PasswordSHA = "$2a$10$corruptedcorruptedcorruptedcorruptedcorruptedcorruptedco"
		}
	}
	st.mu.Unlock()
	if _, ok := st.VerifyWebdav("admin", pw); ok {
		t.Error("old password must be rejected after stored hash changed")
	}
}

func TestRound9CredCacheInvalidatedOnChange(t *testing.T) {
	st := newPerfDavState(t)
	acc, pw, err := st.CreateAccount(CreateAccountRequest{Remark: "inv"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.VerifyWebdav("admin", pw); !ok {
		t.Fatal("first verify should succeed")
	}

	newPw, err := st.ResetPassword(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	// 旧密码曾因缓存继续有效到 TTL 过期；saveLocked 统一失效后必须立即拒绝。
	if _, ok := st.VerifyWebdav("admin", pw); ok {
		t.Error("old password still verifies after reset (cache not invalidated)")
	}
	if _, ok := st.VerifyWebdav("admin", newPw); !ok {
		t.Error("new password should verify after reset")
	}

	if err := st.DeleteAccount(acc.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.VerifyWebdav("admin", newPw); ok {
		t.Error("deleted account still verifies (cache not invalidated)")
	}
}

func TestRound9CredCacheTTLExpiry(t *testing.T) {
	st := newPerfDavState(t)
	_, pw, err := st.CreateAccount(CreateAccountRequest{Remark: "ttl"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.VerifyWebdav("admin", pw); !ok {
		t.Fatal("first verify should succeed")
	}
	st.credMu.Lock()
	for k, e := range st.credCache {
		e.expiresAt = time.Now().Add(-time.Minute)
		st.credCache[k] = e
	}
	st.credMu.Unlock()
	if _, _, ok := st.lookupCredCache("admin", pw); ok {
		t.Error("expired cache entry must not hit")
	}
	// 过期后慢路径重验仍成功（密码本身没变）。
	if _, ok := st.VerifyWebdav("admin", pw); !ok {
		t.Error("re-verify after TTL expiry should succeed via slow path")
	}
}

func TestRound9UsageAccountingSingleRowPersist(t *testing.T) {
	db, err := storedb.OpenDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	usage := LoadUsageState(db)
	for _, id := range []string{"acc-a", "acc-b", "acc-c"} {
		if err := usage.Recalculate("/nonexistent-root-"+id, id); err != nil {
			t.Fatal(err)
		}
	}

	if err := usage.addDelta("acc-b", 12345); err != nil {
		t.Fatal(err)
	}
	// 重开同一 DB：只有 acc-b 持久化了非零值。
	usage2 := LoadUsageState(db)
	if got := usage2.Get("acc-b"); got != 12345 {
		t.Errorf("acc-b usage = %d, want 12345", got)
	}
	for _, id := range []string{"acc-a", "acc-c"} {
		if got := usage2.Get(id); got != 0 {
			t.Errorf("%s usage = %d, want 0 (no row)", id, got)
		}
	}

	// 归零后该行应被删除（与旧 saveLocked 的清理语义一致）。
	if err := usage.addDelta("acc-b", -12345); err != nil {
		t.Fatal(err)
	}
	usage3 := LoadUsageState(db)
	if got := usage3.Get("acc-b"); got != 0 {
		t.Errorf("acc-b usage after zeroing = %d, want 0 (row deleted)", got)
	}
}
