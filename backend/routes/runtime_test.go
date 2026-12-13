package routes

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"oneimg/backend/config"
	"oneimg/backend/models"
	"oneimg/backend/services"
)

func TestHTTPRequestContextCancellationAnd500Logging(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, system := setupTestRouter(t, cfg)

	user := models.User{Username: "runtime-admin", Role: models.RoleAdmin}
	if err := system.Database.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	token, err := system.Services.Tokens.Create(user.ID, services.CreateTokenInput{
		AuthVersion: user.AuthVersion,
		Name:        "runtime-pat",
		Scopes:      []string{"images:read"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Canceled request context cancels auth/DB query and does not return 200.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/images", nil).WithContext(canceledCtx)
	req.Header.Set("Authorization", "Bearer "+token.Plain)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("GET /api/v1/images with canceled context succeeded with 200: %s", rec.Body.String())
	}

	// 2. Unmapped 500 logs X-Request-ID and problem code without leaking the PAT.
	var logBuf bytes.Buffer
	origOut := log.Writer()
	origFlags := log.Flags()
	log.SetOutput(&logBuf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(origOut)
		log.SetFlags(origFlags)
	})

	if err := system.Database.DB.Migrator().DropTable(&models.Image{}); err != nil {
		t.Fatal(err)
	}
	req500 := httptest.NewRequest(http.MethodGet, "/api/v1/images", nil)
	req500.Header.Set("Authorization", "Bearer "+token.Plain)
	req500.Header.Set("X-Request-ID", "req-500-test")
	rec500 := httptest.NewRecorder()
	router.ServeHTTP(rec500, req500)

	if rec500.Code != http.StatusInternalServerError {
		t.Fatalf("GET /api/v1/images on dropped table status = %d, want 500, body = %s", rec500.Code, rec500.Body.String())
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "req-500-test") || !strings.Contains(logged, "image_list_failed") {
		t.Fatalf("500 log = %q, want req-500-test and image_list_failed", logged)
	}
	if strings.Contains(logged, token.Plain) {
		t.Fatalf("500 log leaked PAT: %q", logged)
	}
}
