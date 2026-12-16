package posterbackfill

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/storageobject"
	"oneimg/internal/testdb"

	"github.com/chai2010/webp"
)

func testAnimatedWebPBytes(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "images", "testdata", "animated.webp"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func testStaticWebPBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 12, 12))
	var buf bytes.Buffer
	if err := webp.Encode(&buf, img, &webp.Options{Lossless: true}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testAnimatedGIFBytes(t *testing.T) []byte {
	t.Helper()
	p := color.Palette{color.Black, color.White}
	f0 := image.NewPaletted(image.Rect(0, 0, 10, 10), p)
	f1 := image.NewPaletted(image.Rect(0, 0, 10, 10), p)
	f1.SetColorIndex(1, 1, 1)
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{f0, f1}, Delay: []int{5, 5}}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBackfillPostersDryRunRunAndIdempotent(t *testing.T) {
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	animWebP := testAnimatedWebPBytes(t)
	staticWebP := testStaticWebPBytes(t)
	animGIF := testAnimatedGIFBytes(t)

	workDir := t.TempDir()
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	db := testdb.New(t)
	images.InitImageService()

	setting := models.NewSettings()
	setting.Thumbnail = true
	setting.AnimatedPoster = true
	setting.MainImageQuality = 85
	setting.MaxFileSize = 10 << 20
	if err := db.DB.Create(&setting).Error; err != nil {
		t.Fatal(err)
	}

	bucket := models.Buckets{Id: 1, Name: "本地存储", Type: "default", Capacity: 0, Usage: 0}
	if err := db.DB.Create(&bucket).Error; err != nil {
		t.Fatal(err)
	}

	tag := models.Tags{Id: 1, Name: "动图"}
	if err := db.DB.Create(&tag).Error; err != nil {
		t.Fatal(err)
	}

	writeLocal := func(key string, data []byte) {
		p, err := storageobject.SafeLocalPath(key)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	writeLocal("/uploads/2026/12/anim-a.webp", animWebP)
	writeLocal("/uploads/2026/12/static-b.webp", staticWebP)
	writeLocal("/uploads/2026/12/anim-c.gif", animGIF)
	// Pre-create a conflicting poster file for anim-c.gif to verify non-overwrite protection.
	conflictSentinel := []byte("existing-do-not-overwrite")
	writeLocal("/uploads/2026/12/anim-c.poster.webp", conflictSentinel)

	sizeA := int64(len(animWebP))
	sizeB := int64(len(staticWebP))
	sizeC := int64(len(animGIF))
	records := []models.Image{
		{Id: 1, Url: "/uploads/2026/12/anim-a.webp", FileName: "anim-a.webp", FileSize: sizeA, StorageBytes: &sizeA, MimeType: "image/webp", Width: 16, Height: 16, Storage: "default", BucketId: 1, UserId: 1},
		{Id: 2, Url: "/uploads/2026/12/static-b.webp", FileName: "static-b.webp", FileSize: sizeB, StorageBytes: &sizeB, MimeType: "image/webp", Width: 12, Height: 12, Storage: "default", BucketId: 1, UserId: 1},
		{Id: 3, Url: "/uploads/2026/12/anim-c.gif", FileName: "anim-c.gif", FileSize: sizeC, StorageBytes: nil, MimeType: "image/gif", Width: 10, Height: 10, Storage: "default", BucketId: 1, UserId: 1},
	}
	for _, r := range records {
		if err := db.DB.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.DB.Create(&models.ImageToTags{ImageId: 1, TagId: 1}).Error; err != nil {
		t.Fatal(err)
	}
	initialUsage := uint64(sizeA + sizeB + sizeC)
	if err := db.DB.Model(&models.Buckets{}).Where("id = ?", 1).Update("usage", initialUsage).Error; err != nil {
		t.Fatal(err)
	}

	logger := log.New(io.Discard, "", 0)

	// 1. Dry-run filtered by tag
	drySummary, err := NewBackfiller(db.DB, Options{Tag: "动图", DryRun: true, Factory: storage.DefaultFactory, Logger: logger}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if drySummary.Scanned != 1 || drySummary.WouldBackfill != 1 || drySummary.Backfilled != 0 {
		t.Fatalf("unexpected dry-run summary: %+v", drySummary)
	}
	if _, err := os.Stat("uploads/2026/12/anim-a.poster.webp"); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not write poster file")
	}

	// 2. Real run across all images
	summary, err := NewBackfiller(db.DB, Options{Factory: storage.DefaultFactory, Logger: logger}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if summary.Scanned != 3 || summary.Backfilled != 2 || summary.ThumbnailsAdded != 2 || summary.SkippedStatic != 1 || summary.Failed != 0 {
		t.Fatalf("unexpected backfill summary: %+v", summary)
	}

	var updatedA, updatedB, updatedC models.Image
	db.DB.First(&updatedA, 1)
	db.DB.First(&updatedB, 2)
	db.DB.First(&updatedC, 3)

	if !updatedA.IsAnimated || updatedA.Poster != "/uploads/2026/12/anim-a.poster.webp" || updatedA.Thumbnail == "" {
		t.Fatalf("unexpected updatedA: %+v", updatedA)
	}
	if updatedB.IsAnimated || updatedB.Poster != "" {
		t.Fatalf("static webp should remain untouched: %+v", updatedB)
	}
	if !updatedC.IsAnimated || updatedC.Poster == "" || updatedC.Poster == "/uploads/2026/12/anim-c.poster.webp" || !strings.HasSuffix(updatedC.Poster, ".poster.webp") {
		t.Fatalf("expected non-conflicting poster key for anim-c, got %+v", updatedC)
	}
	// Verify existing file was not overwritten
	gotSentinel, err := os.ReadFile("uploads/2026/12/anim-c.poster.webp")
	if err != nil || !bytes.Equal(gotSentinel, conflictSentinel) {
		t.Fatalf("existing file was overwritten or missing: err=%v", err)
	}

	// Verify storage accounting updated accurately (including legacy nil StorageBytes row)
	if updatedC.StorageBytes == nil || *updatedC.StorageBytes <= sizeC {
		t.Fatalf("expected legacy row StorageBytes to be populated (> %d), got %v", sizeC, updatedC.StorageBytes)
	}
	var updatedBucket models.Buckets
	db.DB.First(&updatedBucket, 1)
	expectedUsage := uint64(*updatedA.StorageBytes + *updatedB.StorageBytes + *updatedC.StorageBytes)
	if updatedBucket.Usage != expectedUsage || expectedUsage <= initialUsage {
		t.Fatalf("bucket usage = %d, expected %d (> %d)", updatedBucket.Usage, expectedUsage, initialUsage)
	}

	// 3. Second run is idempotent (only static-b still has empty poster, and gets skipped)
	again, err := NewBackfiller(db.DB, Options{Factory: storage.DefaultFactory, Logger: logger}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again.Scanned != 1 || again.Backfilled != 0 || again.SkippedStatic != 1 || again.Failed != 0 {
		t.Fatalf("unexpected idempotent summary: %+v", again)
	}
}
