package posterbackfill

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm"

	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/storageobject"
	"oneimg/backend/utils/uploads"
)

type Options struct {
	BucketID       int
	Tag            string
	Limit          int
	DryRun         bool
	SkipThumbnails bool
	Factory        storage.Factory
	Logger         *log.Logger
}

type Summary struct {
	Scanned         int
	Backfilled      int
	WouldBackfill   int
	ThumbnailsAdded int
	SkippedStatic   int
	Failed          int
}

type Backfiller struct {
	db      *gorm.DB
	options Options
}

func DefaultOptions() Options {
	return Options{
		Factory: storage.DefaultFactory,
		Logger:  log.Default(),
	}
}

func RunCLI(args []string, db *gorm.DB) int {
	options := DefaultOptions()
	flags := flag.NewFlagSet("backfill-posters", flag.ContinueOnError)
	flags.IntVar(&options.BucketID, "bucket-id", 0, "仅处理指定存储桶 ID（0 表示全部存储桶）")
	flags.StringVar(&options.Tag, "tag", "", "仅处理带有指定标签名称的图片")
	flags.IntVar(&options.Limit, "limit", 0, "最多扫描的候选记录数（0 表示不限制）")
	flags.BoolVar(&options.DryRun, "dry-run", false, "只检测并打印统计，不写入文件或更新数据库")
	flags.BoolVar(&options.SkipThumbnails, "skip-thumbnails", false, "跳过补齐动图缺失的图库缩略图")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	summary, err := NewBackfiller(db, options).Run(context.Background())
	if err != nil {
		options.Logger.Printf("动图首帧补齐失败: %v", err)
		return 1
	}

	if options.DryRun {
		options.Logger.Printf("检测完成 dry-run=true scanned=%d would_backfill=%d skipped_static=%d failed=%d",
			summary.Scanned, summary.WouldBackfill, summary.SkippedStatic, summary.Failed)
	} else {
		options.Logger.Printf("补齐完成 scanned=%d backfilled=%d thumbnails_added=%d skipped_static=%d failed=%d",
			summary.Scanned, summary.Backfilled, summary.ThumbnailsAdded, summary.SkippedStatic, summary.Failed)
	}
	if summary.Failed > 0 {
		return 1
	}
	return 0
}

func NewBackfiller(db *gorm.DB, options Options) *Backfiller {
	defaults := DefaultOptions()
	if options.Factory == nil {
		options.Factory = defaults.Factory
	}
	if options.Logger == nil {
		options.Logger = defaults.Logger
	}
	if images.ImageSvc == nil {
		images.InitImageService()
	}
	return &Backfiller{db: db, options: options}
}

func (b *Backfiller) Run(ctx context.Context) (Summary, error) {
	var summary Summary
	if b.db == nil {
		return summary, errors.New("database is nil")
	}

	var setting models.Settings
	if err := b.db.WithContext(ctx).First(&setting).Error; err != nil {
		return summary, fmt.Errorf("load settings failed (%s)", database.ErrorCode(err))
	}

	query := b.db.WithContext(ctx).Model(&models.Image{}).
		Where("COALESCE(poster, '') = '' AND LOWER(TRIM(COALESCE(mime_type, ''))) IN ('image/gif', 'image/webp')")

	if b.options.BucketID > 0 {
		var bucket models.Buckets
		if err := b.db.WithContext(ctx).First(&bucket, b.options.BucketID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return summary, fmt.Errorf("storage bucket %d does not exist", b.options.BucketID)
			}
			return summary, fmt.Errorf("load storage bucket %d failed (%s)", b.options.BucketID, database.ErrorCode(err))
		}
		query = query.Where("bucket_id = ?", b.options.BucketID)
	}

	if tagName := strings.TrimSpace(b.options.Tag); tagName != "" {
		var tag models.Tags
		if err := b.db.WithContext(ctx).Where("name = ?", tagName).First(&tag).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return summary, fmt.Errorf("tag %q does not exist", tagName)
			}
			return summary, fmt.Errorf("load tag %q failed (%s)", tagName, database.ErrorCode(err))
		}
		query = query.Where("EXISTS (SELECT 1 FROM image_to_tags WHERE image_to_tags.image_id = images.id AND image_to_tags.tag_id = ?)", tag.Id)
	}

	query = query.Order("id ASC")
	if b.options.Limit > 0 {
		query = query.Limit(b.options.Limit)
	}

	var candidates []models.Image
	if err := query.Find(&candidates).Error; err != nil {
		return summary, fmt.Errorf("query candidate images failed (%s)", database.ErrorCode(err))
	}
	if len(candidates) == 0 {
		return summary, nil
	}

	var buckets []models.Buckets
	if err := b.db.WithContext(ctx).Find(&buckets).Error; err != nil {
		return summary, fmt.Errorf("load buckets failed (%s)", database.ErrorCode(err))
	}
	bucketByID := make(map[int]models.Buckets, len(buckets))
	for _, bucket := range buckets {
		bucketByID[bucket.Id] = bucket
	}

	type storeKey struct {
		bucketID    int
		storageType string
	}
	stores := make(map[storeKey]storage.Store)
	defer func() {
		for _, store := range stores {
			_ = store.Close()
		}
	}()

	openStore := func(img models.Image) (storage.Store, error) {
		bucket, ok := bucketByID[img.BucketId]
		if !ok {
			return nil, fmt.Errorf("storage bucket %d does not exist", img.BucketId)
		}
		st := img.Storage
		if st == "" {
			st = bucket.Type
		}
		sk := storeKey{bucketID: bucket.Id, storageType: st}
		if existing, ok := stores[sk]; ok {
			return existing, nil
		}
		openBucket := bucket
		openBucket.Type = st
		store, err := b.options.Factory.Open(openBucket)
		if err != nil {
			return nil, err
		}
		stores[sk] = store
		return store, nil
	}

	for _, img := range candidates {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		summary.Scanned++
		store, err := openStore(img)
		if err != nil {
			summary.Failed++
			b.options.Logger.Printf("补齐失败 id=%d url=%q: %v", img.Id, img.Url, err)
			continue
		}
		if err := b.processOne(ctx, setting, store, img, &summary); err != nil {
			summary.Failed++
			b.options.Logger.Printf("补齐失败 id=%d url=%q: %v", img.Id, img.Url, err)
		}
	}
	return summary, nil
}

func (b *Backfiller) processOne(ctx context.Context, setting models.Settings, store storage.Store, img models.Image, summary *Summary) error {
	data, err := readStoredMedia(ctx, store, img, int64(setting.MaxFileSize))
	if err != nil {
		return err
	}

	wantThumb := !b.options.SkipThumbnails && setting.Thumbnail && strings.TrimSpace(img.Thumbnail) == ""
	assets, err := images.ImageSvc.ExtractAnimatedAssetsContext(ctx, data, true, wantThumb, setting.MainImageQuality)
	if err != nil {
		return fmt.Errorf("inspect animated image: %w", err)
	}
	if !assets.IsAnimated || len(assets.PosterBytes) == 0 {
		summary.SkippedStatic++
		return nil
	}

	posterBaseKey := uploads.PosterPathForKey(img.Url)
	if posterBaseKey == "" {
		return fmt.Errorf("cannot derive poster key for %q", img.Url)
	}

	if b.options.DryRun {
		summary.WouldBackfill++
		b.options.Logger.Printf("[dry-run] id=%d url=%q -> poster=%q (%dB) thumb=%v",
			img.Id, img.Url, posterBaseKey, len(assets.PosterBytes), wantThumb && len(assets.ThumbnailBytes) > 0)
		return nil
	}

	createdKeys := make([]string, 0, 2)
	cleanupCreated := func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, key := range createdKeys {
			if delErr := storage.DeleteIdempotent(cleanupCtx, store, key); delErr != nil {
				b.options.Logger.Printf("回滚清理失败，需核查孤儿对象 bucket=%d key=%q: %v", img.BucketId, key, delErr)
			}
		}
	}

	posterKey, err := createObjectNoOverwrite(ctx, store, posterBaseKey, ".poster.webp", assets.PosterBytes)
	if err != nil {
		return fmt.Errorf("write poster: %w", err)
	}
	createdKeys = append(createdKeys, posterKey)
	posterSize := int64(len(assets.PosterBytes))

	var (
		thumbKey  string
		thumbSize int64
	)
	if wantThumb && len(assets.ThumbnailBytes) > 0 {
		thumbBaseKey := uploads.ThumbnailPathForKey(img.Url)
		if thumbBaseKey != "" {
			createdThumb, err := createObjectNoOverwrite(ctx, store, thumbBaseKey, ".webp", assets.ThumbnailBytes)
			if err != nil {
				cleanupCreated()
				return fmt.Errorf("write thumbnail: %w", err)
			}
			thumbKey = createdThumb
			thumbSize = int64(len(assets.ThumbnailBytes))
			createdKeys = append(createdKeys, thumbKey)
		}
	}

	addedBytes, err := database.StorageBytes(posterSize, thumbSize)
	if err != nil {
		cleanupCreated()
		return err
	}

	if err := b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		reserved, err := database.ReserveUsage(tx, img.BucketId, addedBytes)
		if err != nil {
			return err
		}
		if !reserved {
			return errors.New("storage capacity exceeded")
		}
		updates := map[string]any{
			"poster":      posterKey,
			"is_animated": true,
		}
		if thumbKey != "" {
			updates["thumbnail"] = thumbKey
		}
		if img.StorageBytes != nil {
			newTotal, err := database.StorageBytes(*img.StorageBytes, addedBytes)
			if err != nil {
				return err
			}
			updates["storage_bytes"] = newTotal
		} else if strings.TrimSpace(img.Thumbnail) == "" && img.FileSize > 0 {
			newTotal, err := database.StorageBytes(img.FileSize, addedBytes)
			if err != nil {
				return err
			}
			updates["storage_bytes"] = newTotal
		}
		res := tx.Model(&models.Image{}).Where("id = ? AND COALESCE(poster, '') = ''", img.Id).Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errors.New("image poster already populated concurrently")
		}
		return nil
	}); err != nil {
		cleanupCreated()
		return fmt.Errorf("commit backfill failed: %w", err)
	}

	summary.Backfilled++
	if thumbKey != "" {
		summary.ThumbnailsAdded++
	}
	return nil
}

func readStoredMedia(ctx context.Context, store storage.Store, img models.Image, maxSettingSize int64) ([]byte, error) {
	res, err := store.OpenMedia(ctx, storage.MediaRequest{
		Key:    img.Url,
		Method: http.MethodGet,
	})
	if err != nil {
		return nil, fmt.Errorf("open media: %w", err)
	}
	defer func() {
		if res.File != nil {
			_ = res.File.Close()
		}
		if res.Body != nil {
			_ = res.Body.Close()
		}
	}()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("open media status=%d detail=%q", res.StatusCode, res.Detail)
	}
	var reader io.Reader
	if res.File != nil {
		reader = res.File
	} else if res.Body != nil {
		reader = res.Body
	} else {
		return nil, errors.New("open media returned empty body")
	}

	limit := maxSettingSize
	if img.FileSize > limit {
		limit = img.FileSize
	}
	if limit <= 0 {
		limit = 100 << 20
	}
	return images.ReadBounded(ctx, reader, limit)
}

func createObjectNoOverwrite(ctx context.Context, store storage.Store, baseKey, suffix string, data []byte) (string, error) {
	key := baseKey
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			id, err := images.NewObjectID()
			if err != nil {
				return "", err
			}
			key = strings.TrimSuffix(baseKey, suffix) + "-" + id + suffix
		}
		err := store.Create(ctx, key, bytes.NewReader(data), "image/webp")
		if errors.Is(err, storageobject.ErrConflict) {
			continue
		}
		if err != nil {
			return "", err
		}
		return key, nil
	}
	return "", storageobject.ErrConflict
}
