package middlewares

import (
	"net/http"
	"oneimg/backend/config"
	"strings"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/memstore"
	"github.com/gin-gonic/gin"
	gorillaSessions "github.com/gorilla/sessions"
)

const regenerateSessionKey = "__oneimg_regenerate_session_id"

// RegenerateSession 标记当前会话在下次 Save 时轮换会话 ID 并销毁旧会话。
func RegenerateSession(session sessions.Session) {
	session.Set(regenerateSessionKey, true)
}

// SessionMiddleware 配置session中间件
func SessionMiddleware(cfg *config.Config) gin.HandlerFunc {
	baseStore := memstore.NewStore(
		[]byte(cfg.SessionSecret),
	)

	baseStore.Options(sessions.Options{
		MaxAge:   24 * 60 * 60, // 24小时，单位秒
		HttpOnly: true,         // 防止XSS攻击
		Secure:   isHTTPS(cfg.AppURL),
		SameSite: http.SameSiteStrictMode,
		Path:     "/", // cookie路径
	})

	return sessions.Sessions("oneimg-session", &rotatingStore{Store: baseStore})
}

type rotatingStore struct {
	sessions.Store
}

func (s *rotatingStore) Get(r *http.Request, name string) (*gorillaSessions.Session, error) {
	return gorillaSessions.GetRegistry(r).Get(s, name)
}

func (s *rotatingStore) New(r *http.Request, name string) (*gorillaSessions.Session, error) {
	return s.Store.New(r, name)
}

func (s *rotatingStore) Save(r *http.Request, w http.ResponseWriter, session *gorillaSessions.Session) error {
	regenerate, _ := session.Values[regenerateSessionKey].(bool)
	delete(session.Values, regenerateSessionKey)
	if regenerate && session.Options.MaxAge >= 0 {
		if session.ID != "" {
			expired := gorillaSessions.NewSession(s.Store, session.Name())
			expired.ID = session.ID
			expired.Options = &gorillaSessions.Options{MaxAge: -1}
			_ = s.Store.Save(r, &discardResponseWriter{header: make(http.Header)}, expired)
		}
		session.ID = ""
		session.IsNew = true
		stripSessionSetCookie(w.Header(), session.Name())
	}
	return s.Store.Save(r, w, session)
}

type discardResponseWriter struct {
	header http.Header
}

func (w *discardResponseWriter) Header() http.Header         { return w.header }
func (w *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardResponseWriter) WriteHeader(int)             {}

func stripSessionSetCookie(header http.Header, name string) {
	cookies := header.Values("Set-Cookie")
	if len(cookies) == 0 {
		return
	}
	prefix := name + "="
	kept := make([]string, 0, len(cookies))
	for _, cookie := range cookies {
		if !strings.HasPrefix(cookie, prefix) {
			kept = append(kept, cookie)
		}
	}
	if len(kept) == 0 {
		header.Del("Set-Cookie")
		return
	}
	header["Set-Cookie"] = kept
}

func isHTTPS(rawURL string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "https://")
}
