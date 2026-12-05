package auth

import (
	"context"
	"embed"
	"net/http"

	"github.com/gorilla/sessions"
)

// FrontendFS 是内嵌的 frontend/dist 文件系统，用于提供登录 SPA。
var FrontendFS embed.FS

type sessionCacheKey struct{}

type cachedSession struct {
	session *sessions.Session
	err     error
}

// WithSessionCache 在请求 context 中缓存一次 cookie 解码结果。鉴权、权限判定与
// 处理器会在同一请求里多次读取会话，gorilla/sessions 每次 Get 都要重新做
// base64 + HMAC + gob 解码；缓存后这些重复开销只剩一次 map 查找。
func WithSessionCache(r *http.Request) *http.Request {
	if r.Context().Value(sessionCacheKey{}) != nil {
		return r
	}
	session, err := Store.Get(r, DefaultSessionName)
	ctx := context.WithValue(r.Context(), sessionCacheKey{}, &cachedSession{session: session, err: err})
	return r.WithContext(ctx)
}

// requestSession 优先返回本请求已缓存的会话。
func requestSession(r *http.Request) (*sessions.Session, error) {
	if cached, ok := r.Context().Value(sessionCacheKey{}).(*cachedSession); ok {
		return cached.session, cached.err
	}
	return Store.Get(r, DefaultSessionName)
}

// GetSession 返回请求对应的 gorilla 会话（始终非 nil）。
func GetSession(r *http.Request) (*sessions.Session, error) {
	return requestSession(r)
}

// UserFromSession 从会话 cookie 提取登录用户；逗号-ok 断言可防御伪造或旧格式 cookie。
func UserFromSession(r *http.Request) *UserInfo {
	session, err := requestSession(r)
	if err != nil {
		return nil
	}
	val := session.Values["user"]
	if val == nil {
		return nil
	}
	userInfo, ok := val.(*UserInfo)
	if !ok {
		return nil
	}
	return userInfo
}
