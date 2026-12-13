package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"oneimg/backend/config"

	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

func TestRegenerateSessionRotatesCookieAndEvictsOldSession(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(SessionMiddleware(&config.Config{
		AppURL:        "http://localhost:8080",
		SessionSecret: "test-session-secret",
	}))
	r.POST("/init", func(c *gin.Context) {
		session := sessions.Default(c)
		session.Set("stage", "pre-login")
		if err := session.Save(); err != nil {
			t.Fatalf("init save failed: %v", err)
		}
		c.Status(http.StatusOK)
	})
	r.POST("/upgrade", func(c *gin.Context) {
		session := sessions.Default(c)
		// Simulate passkey ceremony consumption saving before session upgrade.
		session.Delete("stage")
		if err := session.Save(); err != nil {
			t.Fatalf("consume save failed: %v", err)
		}
		session.Clear()
		session.Set("logged_in", true)
		RegenerateSession(session)
		if err := session.Save(); err != nil {
			t.Fatalf("upgrade save failed: %v", err)
		}
		c.Status(http.StatusOK)
	})
	r.GET("/check", func(c *gin.Context) {
		session := sessions.Default(c)
		loggedIn, _ := session.Get("logged_in").(bool)
		if !loggedIn {
			c.Status(http.StatusUnauthorized)
			return
		}
		c.Status(http.StatusOK)
	})

	initRec := httptest.NewRecorder()
	r.ServeHTTP(initRec, httptest.NewRequest(http.MethodPost, "/init", nil))
	var oldCookie *http.Cookie
	for _, ck := range initRec.Result().Cookies() {
		if ck.Name == "oneimg-session" {
			oldCookie = ck
		}
	}
	if oldCookie == nil || oldCookie.Value == "" {
		t.Fatal("missing initial session cookie")
	}

	upgradeReq := httptest.NewRequest(http.MethodPost, "/upgrade", nil)
	upgradeReq.AddCookie(oldCookie)
	upgradeRec := httptest.NewRecorder()
	r.ServeHTTP(upgradeRec, upgradeReq)
	var newCookies []*http.Cookie
	for _, ck := range upgradeRec.Result().Cookies() {
		if ck.Name == "oneimg-session" {
			newCookies = append(newCookies, ck)
		}
	}
	if len(newCookies) != 1 {
		t.Fatalf("expected 1 Set-Cookie for oneimg-session, got %d: %v", len(newCookies), newCookies)
	}
	newCookie := newCookies[0]
	if newCookie.Value == "" || newCookie.Value == oldCookie.Value {
		t.Fatalf("session cookie did not rotate: old=%q new=%q", oldCookie.Value, newCookie.Value)
	}

	oldCheckReq := httptest.NewRequest(http.MethodGet, "/check", nil)
	oldCheckReq.AddCookie(oldCookie)
	oldCheckRec := httptest.NewRecorder()
	r.ServeHTTP(oldCheckRec, oldCheckReq)
	if oldCheckRec.Code != http.StatusUnauthorized {
		t.Fatalf("old session cookie remained active: status=%d", oldCheckRec.Code)
	}

	newCheckReq := httptest.NewRequest(http.MethodGet, "/check", nil)
	newCheckReq.AddCookie(newCookie)
	newCheckRec := httptest.NewRecorder()
	r.ServeHTTP(newCheckRec, newCheckReq)
	if newCheckRec.Code != http.StatusOK {
		t.Fatalf("new session cookie failed: status=%d", newCheckRec.Code)
	}
}
