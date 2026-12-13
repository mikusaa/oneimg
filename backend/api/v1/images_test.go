package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/services"
	"oneimg/backend/utils/images"
	"oneimg/internal/testdb"

	"github.com/gin-gonic/gin"
)

func makeTestPNGHeader(t *testing.T, filename string, data []byte) (*multipart.FileHeader, func()) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="images"; filename="` + filename + `"`},
		"Content-Type":        {"image/png"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&body, writer.Boundary()).ReadForm(0)
	if err != nil {
		t.Fatal(err)
	}
	return form.File["images"][0], func() { _ = form.RemoveAll() }
}

func testPNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func setupTestServer(t *testing.T, bucketCapacity uint64) (*Server, models.User) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Chdir(t.TempDir())
	images.InitImageService()

	db := testdb.New(t)
	origDB := database.GetDB()
	database.SetDB(db)
	t.Cleanup(func() { database.SetDB(origDB) })
	cfg := &config.Config{
		SqlitePath:    filepath.Join(t.TempDir(), "test.db"),
		SessionSecret: "test-session",
		ConfigSecret:  "test-config",
	}
	if err := db.DB.Create(&models.Settings{
		ID:             1,
		DefaultStorage: 1,
		AllowedTypes:   "image/png,image/jpeg,image/webp,image/gif",
		MaxFileSize:    10 << 20,
		Thumbnail:      false,
		OriginalImage:  true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&models.Buckets{
		Id:       1,
		Name:     "local",
		Type:     "default",
		Capacity: bucketCapacity,
		Config:   map[string]any{},
	}).Error; err != nil {
		t.Fatal(err)
	}
	user := models.User{Username: "tester", Role: models.RoleAdmin}
	if err := db.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	svc := services.New(db, cfg)
	return NewServer(svc), user
}

func TestUploadErrorMapsStorageCapacityExceeded(t *testing.T) {
	code, detail, status := uploadError(services.ErrStorageCapacityExceeded)
	if status != http.StatusConflict || code != "storage_capacity_exceeded" || detail == "" {
		t.Fatalf("uploadError(ErrStorageCapacityExceeded) = (%q, %q, %d), want (storage_capacity_exceeded, non-empty, 409)", code, detail, status)
	}
}

func TestUploadErrorMapsStorageDisabledAndConfigChanged(t *testing.T) {
	code, detail, status := uploadError(services.ErrStorageDisabled)
	if status != http.StatusConflict || code != "storage_disabled" || detail != "目标存储已停用，无法上传新文件" {
		t.Fatalf("uploadError(ErrStorageDisabled) = (%q, %q, %d), want (storage_disabled, 目标存储已停用，无法上传新文件, 409)", code, detail, status)
	}
	code, detail, status = uploadError(services.ErrStorageConfigChanged)
	if status != http.StatusConflict || code != "storage_config_changed" || detail != "存储配置已变更或存储桶已删除，请重试上传" {
		t.Fatalf("uploadError(ErrStorageConfigChanged) = (%q, %q, %d), want (storage_config_changed, 存储配置已变更或存储桶已删除，请重试上传, 409)", code, detail, status)
	}
}

func TestUploadImagesAndImportImageReturnStorageCapacityExceeded(t *testing.T) {
	server, user := setupTestServer(t, 1) // 1 byte capacity guarantees overflow on any valid PNG
	pngData := testPNGBytes(t, 8, 8)

	// 1. Multipart upload (/api/v1/images)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="images"; filename="over.png"`},
		"Content-Type":        {"image/png"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(pngData); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/images", bytes.NewReader(body.Bytes()))
	c.Request.Header.Set("Content-Type", writer.FormDataContentType())
	setPrincipal(c, &Principal{User: &user, AuthMethod: "session"})
	server.uploadImages(c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("uploadImages status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var batch struct {
		Data struct {
			Files []struct {
				Success bool `json:"success"`
				Error   *struct {
					Code   string `json:"code"`
					Detail string `json:"detail"`
				} `json:"error"`
			} `json:"files"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Data.Files) != 1 || batch.Data.Files[0].Success || batch.Data.Files[0].Error == nil || batch.Data.Files[0].Error.Code != "storage_capacity_exceeded" {
		t.Fatalf("uploadImages response = %s, want error code storage_capacity_exceeded", recorder.Body.String())
	}

	// 2. Remote import (/api/v1/image-imports)
	cleaned := false
	server.downloadImage = func(context.Context, string, int64) (*multipart.FileHeader, func(), error) {
		hdr, rawCleanup := makeTestPNGHeader(t, "remote.png", pngData)
		return hdr, func() {
			cleaned = true
			rawCleanup()
		}, nil
	}
	impRecorder := httptest.NewRecorder()
	impCtx, _ := gin.CreateTestContext(impRecorder)
	impCtx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/image-imports", strings.NewReader(`{"url":"https://8.8.8.8/remote.png"}`))
	impCtx.Request.Header.Set("Content-Type", "application/json")
	setPrincipal(impCtx, &Principal{User: &user, AuthMethod: "session"})
	server.importImage(impCtx)

	if impRecorder.Code != http.StatusConflict {
		t.Fatalf("importImage status = %d, want 409, body = %s", impRecorder.Code, impRecorder.Body.String())
	}
	var problem struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(impRecorder.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Code != "storage_capacity_exceeded" {
		t.Fatalf("importImage code = %q, want storage_capacity_exceeded", problem.Code)
	}
	if !cleaned {
		t.Fatal("importImage did not clean up downloaded temp file on capacity error")
	}
}

func TestImportImageConcurrencyLimitAndDoesNotHoldProcessingSlot(t *testing.T) {
	server, user1 := setupTestServer(t, 0)
	user2 := models.User{ID: user1.ID + 1, Username: "user2", Role: models.RoleAdmin}
	user3 := models.User{ID: user1.ID + 2, Username: "user3", Role: models.RoleAdmin}
	pngData := testPNGBytes(t, 8, 8)

	entered := make(chan string, 8)
	unblock := make(chan struct{})
	var cleanupCount atomic.Int32

	server.downloadImage = func(_ context.Context, rawURL string, _ int64) (*multipart.FileHeader, func(), error) {
		entered <- rawURL
		<-unblock
		if strings.HasSuffix(rawURL, "/fail.png") {
			return nil, nil, services.ErrImportTimeout
		}
		hdr, rawCleanup := makeTestPNGHeader(t, "ok.png", pngData)
		return hdr, func() {
			cleanupCount.Add(1)
			rawCleanup()
		}, nil
	}

	callImport := func(u models.User, url string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/image-imports", strings.NewReader(`{"url":"`+url+`"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		setPrincipal(c, &Principal{User: &u, AuthMethod: "session"})
		server.importImage(c)
		return rec
	}

	var wg sync.WaitGroup
	inFlightRecs := make([]*httptest.ResponseRecorder, 4)
	launch := func(idx int, u models.User, url string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inFlightRecs[idx] = callImport(u, url)
		}()
		<-entered
	}

	// Fill user1's per-user cap (2).
	launch(0, user1, "https://8.8.8.8/u1-a.png")
	launch(1, user1, "https://8.8.8.8/fail.png")

	// While remote imports are downloading, processingSlot MUST remain free for normal uploads/avatars.
	if _, release, err := images.AcquireProcessing(context.Background()); err != nil {
		close(unblock)
		wg.Wait()
		t.Fatalf("remote import download blocked images.AcquireProcessing: %v", err)
	} else {
		release()
	}

	// 3rd concurrent import for user1 must be rejected with 503 remote_import_busy + Retry-After: 2.
	recUserCap := callImport(user1, "https://8.8.8.8/u1-c.png")
	if recUserCap.Code != http.StatusServiceUnavailable || recUserCap.Header().Get("Retry-After") != "2" || !strings.Contains(recUserCap.Body.String(), "remote_import_busy") {
		close(unblock)
		wg.Wait()
		t.Fatalf("per-user cap response = %d headers=%v body=%s", recUserCap.Code, recUserCap.Header(), recUserCap.Body.String())
	}

	// Fill remaining global cap (total 4) with user2.
	launch(2, user2, "https://8.8.8.8/u2-a.png")
	launch(3, user2, "https://8.8.8.8/fail.png")

	// User3 must now hit the global cap (4).
	recGlobalCap := callImport(user3, "https://8.8.8.8/u3-a.png")
	if recGlobalCap.Code != http.StatusServiceUnavailable || recGlobalCap.Header().Get("Retry-After") != "2" || !strings.Contains(recGlobalCap.Body.String(), "remote_import_busy") {
		close(unblock)
		wg.Wait()
		t.Fatalf("global cap response = %d headers=%v body=%s", recGlobalCap.Code, recGlobalCap.Header(), recGlobalCap.Body.String())
	}

	// Unblock all 4 in-flight imports and wait for completion.
	close(unblock)
	wg.Wait()

	// Failed downloads must return 502; succeeded imports must return 201 and invoke cleanup.
	if inFlightRecs[1].Code != http.StatusBadGateway || inFlightRecs[3].Code != http.StatusBadGateway {
		t.Fatalf("failed download codes = (%d, %d), want (502, 502)", inFlightRecs[1].Code, inFlightRecs[3].Code)
	}
	if inFlightRecs[0].Code != http.StatusCreated && inFlightRecs[0].Code != http.StatusServiceUnavailable {
		t.Fatalf("unexpected status for inFlightRecs[0]: %d %s", inFlightRecs[0].Code, inFlightRecs[0].Body.String())
	}
	if cleanupCount.Load() != 2 {
		t.Fatalf("cleanupCount = %d, want 2", cleanupCount.Load())
	}

	// All slots must be released: a new import for user1 must succeed cleanly.
	server.downloadImage = func(context.Context, string, int64) (*multipart.FileHeader, func(), error) {
		hdr, rawCleanup := makeTestPNGHeader(t, "after.png", testPNGBytes(t, 12, 12))
		return hdr, rawCleanup, nil
	}
	afterRec := callImport(user1, "https://8.8.8.8/after.png")
	if afterRec.Code != http.StatusCreated {
		t.Fatalf("post-release import status = %d, want 201, body = %s", afterRec.Code, afterRec.Body.String())
	}
}
