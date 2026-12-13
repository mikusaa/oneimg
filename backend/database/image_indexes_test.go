package database_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/internal/testdb"

	"gorm.io/gorm"
)

func TestImageIndexesIdempotentAndQueryPlans(t *testing.T) {
	db := testdb.New(t)

	// MigrateSchema must be idempotent when called again on an existing database.
	if err := database.MigrateSchema(db.DB); err != nil {
		t.Fatalf("second MigrateSchema failed: %v", err)
	}

	expectedIndexes := []string{
		"idx_images_content_hash",
		"idx_images_url",
		"idx_images_thumbnail",
		"idx_images_bucket_id",
		"idx_images_user_created_id",
	}
	for _, name := range expectedIndexes {
		if !db.DB.Migrator().HasIndex(&models.Image{}, name) {
			t.Fatalf("missing index %s on images", name)
		}
	}

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	images := make([]models.Image, 0, 20)
	for i := range 20 {
		images = append(images, models.Image{
			Url:       fmt.Sprintf("/uploads/img-%02d.png", i),
			Thumbnail: fmt.Sprintf("/thumbnails/img-%02d.webp", i),
			FileName:  fmt.Sprintf("img-%02d.png", i),
			FileSize:  int64((i + 1) * 1024),
			BucketId:  (i % 3) + 1,
			UserId:    (i % 2) + 1,
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
		})
	}
	if err := db.DB.Create(&images).Error; err != nil {
		t.Fatal(err)
	}

	switch db.DB.Dialector.Name() {
	case "sqlite":
		type planRow struct {
			Detail string `gorm:"column:detail"`
		}
		assertPlanUsesIndex := func(t *testing.T, indexName, query string, args ...any) {
			t.Helper()
			var rows []planRow
			if err := db.DB.Raw("EXPLAIN QUERY PLAN "+query, args...).Scan(&rows).Error; err != nil {
				t.Fatal(err)
			}
			var details []string
			for _, row := range rows {
				details = append(details, row.Detail)
			}
			joined := strings.Join(details, " | ")
			if strings.Contains(joined, "SCAN images") {
				t.Fatalf("query plan performed full table scan for %s: %s", indexName, joined)
			}
			if !strings.Contains(joined, "USING INDEX "+indexName) {
				t.Fatalf("query plan did not use %s: %s", indexName, joined)
			}
		}

		assertPlanUsesIndex(t, "idx_images_url",
			"SELECT * FROM images WHERE url = ? ORDER BY id ASC LIMIT 1",
			"/uploads/img-10.png",
		)
		assertPlanUsesIndex(t, "idx_images_thumbnail",
			"SELECT * FROM images WHERE thumbnail = ? ORDER BY id ASC LIMIT 1",
			"/thumbnails/img-10.webp",
		)
		assertPlanUsesIndex(t, "idx_images_user_created_id",
			"SELECT * FROM images WHERE user_id = ? ORDER BY created_at DESC, id DESC LIMIT 10",
			1,
		)

	case "postgres":
		var names []string
		if err := db.DB.Raw(
			"SELECT indexname FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'images'",
		).Scan(&names).Error; err != nil {
			t.Fatal(err)
		}
		present := make(map[string]bool, len(names))
		for _, name := range names {
			present[name] = true
		}
		for _, want := range expectedIndexes {
			if !present[want] {
				t.Fatalf("pg_indexes missing %s (found: %v)", want, names)
			}
		}

		err := db.DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
				return err
			}
			for _, tc := range []struct {
				indexName string
				query     string
				arg       any
			}{
				{"idx_images_url", "EXPLAIN SELECT * FROM images WHERE url = ? ORDER BY id ASC LIMIT 1", "/uploads/img-10.png"},
				{"idx_images_thumbnail", "EXPLAIN SELECT * FROM images WHERE thumbnail = ? ORDER BY id ASC LIMIT 1", "/thumbnails/img-10.webp"},
			} {
				var lines []string
				if err := tx.Raw(tc.query, tc.arg).Scan(&lines).Error; err != nil {
					return err
				}
				joined := strings.Join(lines, "\n")
				if !strings.Contains(joined, tc.indexName) {
					return fmt.Errorf("EXPLAIN did not use %s:\n%s", tc.indexName, joined)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
