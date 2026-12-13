package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"oneimg/backend/config"
	"oneimg/backend/models"
	"oneimg/backend/services"

	"golang.org/x/crypto/bcrypt"
)

func TestAdminUserManagementPermissionHierarchyAPI(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, system := setupTestRouter(t, cfg)
	db := system.Database.DB

	superAdmin := models.User{
		Username: "superadmin", Password: "unused", Role: models.RoleAdmin,
		Permission: models.Permission{Codes: []string{}, Buckets: []int{}},
	}
	if err := db.Create(&superAdmin).Error; err != nil {
		t.Fatal(err)
	}
	if superAdmin.ID != models.SuperAdminID {
		t.Fatalf("superAdmin.ID = %d, want %d", superAdmin.ID, models.SuperAdminID)
	}

	createOnly := models.User{
		Username: "create-only", Password: "unused", Role: models.RoleAdmin,
		Permission: models.Permission{Codes: []string{"user:create"}, Buckets: []int{}},
	}
	limitedManager := models.User{
		Username: "limited-manager", Password: "unused", Role: models.RoleAdmin,
		Permission: models.Permission{
			Codes:   []string{"user:create", "user:delete", "user:role:update", "user:permission:update", "user:password:reset", "user:passkey:reset", "tag:create"},
			Buckets: []int{},
		},
	}
	higherAdmin := models.User{
		Username: "higher-admin", Password: "unused", Role: models.RoleAdmin,
		Permission: models.Permission{Codes: []string{"tag:create", "storage:delete"}, Buckets: []int{}},
	}
	subsetAdmin := models.User{
		Username: "subset-admin", Password: "unused", Role: models.RoleAdmin,
		Permission: models.Permission{Codes: []string{"tag:create"}, Buckets: []int{}},
	}
	for _, item := range []*models.User{&createOnly, &limitedManager, &higherAdmin, &subsetAdmin} {
		if err := db.Create(item).Error; err != nil {
			t.Fatal(err)
		}
	}

	makeToken := func(user models.User) string {
		created, err := system.Services.Tokens.Create(user.ID, services.CreateTokenInput{
			AuthVersion: user.AuthVersion,
			Name:        user.Username,
			Scopes:      []string{"users:write"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return created.Plain
	}
	superToken := makeToken(superAdmin)
	createOnlyToken := makeToken(createOnly)
	limitedToken := makeToken(limitedManager)

	call := func(token, method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		return w
	}

	// Create role=1 without user:role:update -> 403 permission_denied.
	w := call(createOnlyToken, http.MethodPost, "/api/v1/users", `{"username":"new-admin","password":"password123","role":1}`)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"permission_denied"`) {
		t.Fatalf("create role=1 without user:role:update = %d %s", w.Code, w.Body.String())
	}
	// Create role=3 with user:create -> 201.
	w = call(createOnlyToken, http.MethodPost, "/api/v1/users", `{"username":"new-regular","password":"password123","role":3}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create role=3 with user:create = %d %s", w.Code, w.Body.String())
	}
	// Create role=1 with user:create + user:role:update -> 201.
	w = call(limitedToken, http.MethodPost, "/api/v1/users", `{"username":"new-admin-ok","password":"password123","role":1}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create role=1 with user:role:update = %d %s", w.Code, w.Body.String())
	}

	// Escalation via SetPermissions granting unheld code -> 403 permission_denied.
	subsetPath := "/api/v1/users/" + strconv.Itoa(subsetAdmin.ID)
	w = call(limitedToken, http.MethodPut, subsetPath+"/permissions", `{"codes":["tag:create","storage:delete"],"bucket_ids":[]}`)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"permission_denied"`) {
		t.Fatalf("grant unheld code = %d %s", w.Code, w.Body.String())
	}

	// All admin mutations targeting higherAdmin (holding storage:delete which limitedManager lacks) -> 403 permission_denied.
	higherPath := "/api/v1/users/" + strconv.Itoa(higherAdmin.ID)
	for _, tc := range []struct {
		name, method, path, body string
	}{
		{"update username", http.MethodPatch, higherPath, `{"username":"pwned"}`},
		{"demote role", http.MethodPatch, higherPath, `{"role":3}`},
		{"set permissions", http.MethodPut, higherPath + "/permissions", `{"codes":["tag:create"],"bucket_ids":[]}`},
		{"reset password", http.MethodPost, higherPath + "/password-reset", `{}`},
		{"revoke passkeys", http.MethodPost, higherPath + "/passkeys/revoke", `{}`},
		{"delete user", http.MethodDelete, higherPath, ``},
	} {
		w := call(limitedToken, tc.method, tc.path, tc.body)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"permission_denied"`) {
			t.Fatalf("%s on higherAdmin = %d %s", tc.name, w.Code, w.Body.String())
		}
	}

	// Positive cases: limitedManager manages subsetAdmin; superAdmin manages higherAdmin.
	if w := call(limitedToken, http.MethodPut, subsetPath+"/permissions", `{"codes":["tag:create","user:create"],"bucket_ids":[]}`); w.Code != http.StatusOK {
		t.Fatalf("subset SetPermissions = %d %s", w.Code, w.Body.String())
	}
	if w := call(limitedToken, http.MethodPatch, subsetPath, `{"username":"subset-ok"}`); w.Code != http.StatusOK {
		t.Fatalf("subset Update = %d %s", w.Code, w.Body.String())
	}
	if w := call(limitedToken, http.MethodPost, subsetPath+"/password-reset", `{}`); w.Code != http.StatusOK {
		t.Fatalf("subset ResetPassword = %d %s", w.Code, w.Body.String())
	}
	if w := call(limitedToken, http.MethodPost, subsetPath+"/passkeys/revoke", `{}`); w.Code != http.StatusNoContent {
		t.Fatalf("subset RevokePasskeys = %d %s", w.Code, w.Body.String())
	}
	if w := call(limitedToken, http.MethodDelete, subsetPath, ``); w.Code != http.StatusNoContent {
		t.Fatalf("subset Delete = %d %s", w.Code, w.Body.String())
	}

	if w := call(superToken, http.MethodPut, higherPath+"/permissions", `{"codes":["setting:security"],"bucket_ids":[]}`); w.Code != http.StatusOK {
		t.Fatalf("superAdmin SetPermissions = %d %s", w.Code, w.Body.String())
	}
	if w := call(superToken, http.MethodDelete, higherPath, ``); w.Code != http.StatusNoContent {
		t.Fatalf("superAdmin Delete = %d %s", w.Code, w.Body.String())
	}
}

func TestPatchSettingsFiltersResponseByGroupPermissions(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, system := setupTestRouter(t, cfg)
	db := system.Database.DB

	if err := db.Model(&models.Settings{}).Where("id > 0").Updates(map[string]any{
		"referer_white_list": "secret.internal.example",
		"cdn_domain":         "https://cdn.internal.example",
		"start_register":     true,
	}).Error; err != nil {
		t.Fatal(err)
	}

	superAdmin := models.User{Username: "super-settings", Password: "unused", Role: models.RoleAdmin}
	seoOnly := models.User{
		Username: "seo-only", Password: "unused", Role: models.RoleAdmin,
		Permission: models.Permission{Codes: []string{"setting:seo"}, Buckets: []int{}},
	}
	seoAndImage := models.User{
		Username: "seo-and-image", Password: "unused", Role: models.RoleAdmin,
		Permission: models.Permission{Codes: []string{"setting:seo", "setting:image"}, Buckets: []int{}},
	}
	for _, user := range []*models.User{&superAdmin, &seoOnly, &seoAndImage} {
		if err := db.Create(user).Error; err != nil {
			t.Fatal(err)
		}
	}

	patchAs := func(user models.User, body string) map[string]any {
		t.Helper()
		created, err := system.Services.Tokens.Create(user.ID, services.CreateTokenInput{
			AuthVersion: user.AuthVersion,
			Name:        user.Username,
			Scopes:      []string{"settings:write"},
		})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/settings", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+created.Plain)
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("patch as %s status = %d body = %s", user.Username, w.Code, w.Body.String())
		}
		var resp struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Data
	}

	seoData := patchAs(seoOnly, `{"seo_title":"Scoped Title"}`)
	if seoData["seo_title"] != "Scoped Title" {
		t.Fatalf("seo_title = %#v, want Scoped Title", seoData["seo_title"])
	}
	for _, expected := range []string{"seo_title", "seo_description", "seo_keywords", "seo_icp", "public_security", "seo_icon"} {
		if _, ok := seoData[expected]; !ok {
			t.Fatalf("seo-only response missing %q: %#v", expected, seoData)
		}
	}
	for _, forbidden := range []string{
		"referer_white_list", "referer_white_enable", "registration_enabled",
		"cdn_domain", "default_storage", "max_file_size", "original_image", "main_image_quality",
	} {
		if _, leaked := seoData[forbidden]; leaked {
			t.Fatalf("seo-only response leaked unauthorized field %q: %#v", forbidden, seoData)
		}
	}

	seoImageData := patchAs(seoAndImage, `{"seo_title":"Two Groups"}`)
	if _, ok := seoImageData["main_image_quality"]; !ok {
		t.Fatalf("seo+image response missing permitted image field: %#v", seoImageData)
	}
	for _, forbidden := range []string{"referer_white_list", "registration_enabled", "cdn_domain"} {
		if _, leaked := seoImageData[forbidden]; leaked {
			t.Fatalf("seo+image response leaked unauthorized field %q", forbidden)
		}
	}

	fullData := patchAs(superAdmin, `{"seo_title":"Full Admin"}`)
	for _, expected := range []string{"seo_title", "referer_white_list", "registration_enabled", "cdn_domain", "main_image_quality"} {
		if _, ok := fullData[expected]; !ok {
			t.Fatalf("superAdmin response missing %q", expected)
		}
	}
}

func TestPassword72ByteLimitAPI(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "test-config-secret-with-enough-bytes",
	}
	router, system := setupTestRouter(t, cfg)
	db := system.Database.DB
	if err := db.Model(&models.Settings{}).Where("id > 0").Update("start_register", true).Error; err != nil {
		t.Fatal(err)
	}

	adminHash, err := bcrypt.GenerateFromPassword([]byte("admin-pass-123"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	admin := models.User{Username: "admin-pwd", Password: string(adminHash), Role: models.RoleAdmin}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	adminToken, err := system.Services.Tokens.Create(admin.ID, services.CreateTokenInput{
		AuthVersion: admin.AuthVersion, Name: "users", Scopes: []string{"users:write"},
	})
	if err != nil {
		t.Fatal(err)
	}

	pass72 := strings.Repeat("p", 72)
	pass73 := strings.Repeat("p", 73)
	pass72UTF8 := strings.Repeat("密", 24)
	pass75UTF8 := strings.Repeat("密", 25)

	postJSON := func(path, body, bearer string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		router.ServeHTTP(w, req)
		return w
	}

	// Register: 73 bytes -> 422 validation_error (not 500), 72 bytes -> 201.
	w := postJSON("/api/v1/auth/register", `{"username":"reg73","password":"`+pass73+`"}`, "")
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"validation_error"`) {
		t.Fatalf("register 73 bytes = %d %s", w.Code, w.Body.String())
	}
	w = postJSON("/api/v1/auth/register", `{"username":"reg75utf8","password":"`+pass75UTF8+`"}`, "")
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"validation_error"`) {
		t.Fatalf("register 75 UTF-8 bytes = %d %s", w.Code, w.Body.String())
	}
	w = postJSON("/api/v1/auth/register", `{"username":"reg72","password":"`+pass72+`"}`, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("register 72 bytes = %d %s", w.Code, w.Body.String())
	}

	// Admin create user: 73 bytes -> 422, 72 bytes -> 201.
	w = postJSON("/api/v1/users", `{"username":"usr73","password":"`+pass73+`","role":3}`, adminToken.Plain)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"validation_error"`) {
		t.Fatalf("create user 73 bytes = %d %s", w.Code, w.Body.String())
	}
	w = postJSON("/api/v1/users", `{"username":"usr72","password":"`+pass72+`","role":3}`, adminToken.Plain)
	if w.Code != http.StatusCreated {
		t.Fatalf("create user 72 bytes = %d %s", w.Code, w.Body.String())
	}

	// Account update (/api/v1/me): login as reg72, try 73 bytes -> 422, then 72 UTF-8 bytes -> 200.
	loginResp := postJSON("/api/v1/auth/login", `{"username":"reg72","password":"`+pass72+`"}`, "")
	if loginResp.Code != http.StatusOK {
		t.Fatalf("login reg72 = %d %s", loginResp.Code, loginResp.Body.String())
	}
	cookies := loginResp.Result().Cookies()
	patchMe := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/me", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for _, cookie := range cookies {
			req.AddCookie(cookie)
			if cookie.Name == "oneimg-csrf" {
				req.Header.Set("X-OneImg-CSRF", cookie.Value)
			}
		}
		router.ServeHTTP(rec, req)
		return rec
	}

	w = patchMe(`{"current_password":"` + pass72 + `","password":"` + pass73 + `"}`)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"validation_error"`) {
		t.Fatalf("updateMe 73 bytes = %d %s", w.Code, w.Body.String())
	}
	w = patchMe(`{"current_password":"` + pass72 + `","password":"` + pass72UTF8 + `"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("updateMe 72 UTF-8 bytes = %d %s", w.Code, w.Body.String())
	}
}

func TestEmptyConfigSecretRejectsTokenCreationAndBearerAuthAPI(t *testing.T) {
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "oneimg.db"),
		SessionSecret: "test-session-secret",
		ConfigSecret:  "",
	}
	router, system := setupTestRouter(t, cfg)
	hash, err := bcrypt.GenerateFromPassword([]byte("admin-pass-123"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	admin := models.User{Username: "nosecret-admin", Password: string(hash), Role: models.RoleAdmin}
	if err := system.Database.DB.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}

	loginW := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"nosecret-admin","password":"admin-pass-123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(loginW, loginReq)
	if loginW.Code != http.StatusOK {
		t.Fatalf("login = %d %s", loginW.Code, loginW.Body.String())
	}

	createW := httptest.NewRecorder()
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/me/tokens", strings.NewReader(`{"name":"test","scopes":["images:read"]}`))
	createReq.Header.Set("Content-Type", "application/json")
	for _, cookie := range loginW.Result().Cookies() {
		createReq.AddCookie(cookie)
		if cookie.Name == "oneimg-csrf" {
			createReq.Header.Set("X-OneImg-CSRF", cookie.Value)
		}
	}
	router.ServeHTTP(createW, createReq)
	if createW.Code != http.StatusServiceUnavailable || !strings.Contains(createW.Body.String(), `"code":"config_secret_required"`) {
		t.Fatalf("create token with empty CONFIG_SECRET = %d %s", createW.Code, createW.Body.String())
	}

	bearerW := httptest.NewRecorder()
	bearerReq := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	bearerReq.Header.Set("Authorization", "Bearer oneimg_pat_123456789012_"+strings.Repeat("a", 43))
	router.ServeHTTP(bearerW, bearerReq)
	if bearerW.Code != http.StatusUnauthorized {
		t.Fatalf("bearer auth with empty CONFIG_SECRET = %d %s", bearerW.Code, bearerW.Body.String())
	}
}
