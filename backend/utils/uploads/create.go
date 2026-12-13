package uploads

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"oneimg/backend/interfaces"
	"oneimg/backend/models"
	"oneimg/backend/utils/buckets"
	"oneimg/backend/utils/ftp"
	"oneimg/backend/utils/images"
	"oneimg/backend/utils/s3"
	"oneimg/backend/utils/storageobject"
	"oneimg/backend/utils/webdav"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/gin-gonic/gin"
)

type R2Uploader struct{}
type S3Uploader struct{}
type WebDAVUploader struct{}
type DefaultUploader struct{}
type FTPUploader struct{}

func (*R2Uploader) Upload(c *gin.Context, s *models.Settings, b *models.Buckets, f *multipart.FileHeader) (*interfaces.ImageUploadResult, error) {
	return uploadCreated(c, s, b, f)
}
func (*S3Uploader) Upload(c *gin.Context, s *models.Settings, b *models.Buckets, f *multipart.FileHeader) (*interfaces.ImageUploadResult, error) {
	return uploadCreated(c, s, b, f)
}
func (*WebDAVUploader) Upload(c *gin.Context, s *models.Settings, b *models.Buckets, f *multipart.FileHeader) (*interfaces.ImageUploadResult, error) {
	return uploadCreated(c, s, b, f)
}
func (*DefaultUploader) Upload(c *gin.Context, s *models.Settings, b *models.Buckets, f *multipart.FileHeader) (*interfaces.ImageUploadResult, error) {
	return uploadCreated(c, s, b, f)
}
func (*FTPUploader) Upload(c *gin.Context, s *models.Settings, b *models.Buckets, f *multipart.FileHeader) (*interfaces.ImageUploadResult, error) {
	return uploadCreated(c, s, b, f)
}

type objectWriter struct {
	create func(context.Context, string, io.ReadSeeker, string) error
	remove func(context.Context, string) error
	close  func()
}

func newObjectWriter(setting *models.Settings, bucket *models.Buckets) (objectWriter, error) {
	writer := objectWriter{close: func() {}}
	switch bucket.Type {
	case "default":
		writer.create = func(ctx context.Context, key string, body io.ReadSeeker, _ string) error {
			path := storageobject.LocalPath(key)
			if err := ensureUploadDir(filepath.Dir(path)); err != nil {
				return err
			}
			err := saveStream(path, contextFile{ReadSeeker: body, ctx: ctx})
			if errors.Is(err, os.ErrExist) {
				return storageobject.ErrConflict
			}
			return err
		}
		writer.remove = func(_ context.Context, key string) error {
			err := os.Remove(storageobject.LocalPath(key))
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
	case "s3", "r2":
		client, err := s3.NewS3Client(*setting, *bucket)
		if err != nil {
			return writer, errors.New("cannot initialize object storage")
		}
		var name string
		if bucket.Type == "r2" {
			cfg, err := buckets.ConvertToR2Bucket(bucket.Config)
			if err != nil {
				return writer, err
			}
			name = cfg.R2Bucket
		} else {
			cfg, err := buckets.ConvertToS3Bucket(bucket.Config)
			if err != nil {
				return writer, err
			}
			name = cfg.S3Bucket
		}
		writer.create = func(ctx context.Context, key string, body io.ReadSeeker, mime string) error {
			_, err := client.PutObject(ctx, &awss3.PutObjectInput{
				Bucket: aws.String(name), Key: aws.String(strings.TrimPrefix(key, "/")),
				Body: body, ContentType: aws.String(mime), IfNoneMatch: aws.String("*"),
			})
			if err == nil {
				return nil
			}
			var api smithy.APIError
			if errors.As(err, &api) && (api.ErrorCode() == "PreconditionFailed" || api.ErrorCode() == "ConditionalRequestConflict") {
				return storageobject.ErrConflict
			}
			return storageobject.ErrOutcomeUncertain
		}
		writer.remove = func(ctx context.Context, key string) error {
			_, err := client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String(strings.TrimPrefix(key, "/"))})
			return err
		}
	case "webdav":
		cfg, err := buckets.ConvertToWebDavBucket(bucket.Config)
		if err != nil {
			return writer, err
		}
		client := webdav.Client(webdav.Config{BaseURL: cfg.WebdavURL, Username: cfg.WebdavUser, Password: cfg.WebdavPass, Timeout: 10 * time.Minute})
		writer.create = func(ctx context.Context, key string, body io.ReadSeeker, _ string) error {
			return client.WebDAVCreate(ctx, key, body)
		}
		writer.remove = func(ctx context.Context, key string) error {
			err := client.WebDAVDelete(ctx, key)
			if errors.Is(err, storageobject.ErrNotFound) {
				return nil
			}
			return err
		}
	case "ftp":
		cfg, err := buckets.ConvertToFTPBucket(bucket.Config)
		if err != nil {
			return writer, err
		}
		client := ftp.NewFTPUtil(ftp.FTPConfig{Host: cfg.FTPHost, Port: cfg.FTPPort, User: cfg.FTPUser, Password: cfg.FTPPass, Timeout: 30})
		writer.create = func(ctx context.Context, key string, body io.ReadSeeker, _ string) error {
			return client.UploadCreate(ctx, key, body)
		}
		writer.remove = func(ctx context.Context, key string) error {
			err := client.DeleteImageContext(ctx, key)
			if errors.Is(err, storageobject.ErrNotFound) {
				return nil
			}
			return err
		}
		writer.close = func() { _ = client.Close() }
	default:
		return writer, errors.New("unsupported storage type")
	}
	return writer, nil
}

func uploadCreated(c *gin.Context, setting *models.Settings, bucket *models.Buckets, header *multipart.FileHeader) (*interfaces.ImageUploadResult, error) {
	processed, err := prepareUpload(c.Request.Context(), header, setting, c.GetInt("user_role"))
	if err != nil {
		return nil, err
	}
	defer processed.Close()
	duplicate, err := findDuplicateUploadResult(c, bucket, processed.ContentHash)
	if err != nil {
		return nil, err
	}
	if duplicate != nil {
		return duplicate, nil
	}
	writer, err := newObjectWriter(setting, bucket)
	if err != nil {
		return nil, err
	}
	defer writer.close()
	return createProcessedUpload(c, setting, bucket, header, processed, writer)
}

func createProcessedUpload(c *gin.Context, setting *models.Settings, bucket *models.Buckets, header *multipart.FileHeader, processed *preparedUpload, writer objectWriter) (*interfaces.ImageUploadResult, error) {
	subdir := setting.DefaultPath
	if subdir == "" {
		subdir = "uploads/{year}/{month}"
	}
	subdir = objectDir(images.ImageSvc.ReplaceMagicVariables(subdir, header.Filename, c.GetInt("user_role")), bucket.Type)
	name := processed.UniqueFileName
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			name = images.ImageSvc.BuildOutputFileName(header.Filename, processed.OutputExt, *setting, c.GetInt("user_role"))
		}
		key := ensureLeadingSlash(PathJoin(subdir, name))
		thumb := ensureLeadingSlash(buildThumbnailPath(subdir, name))
		if _, err := processed.Body.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		err := writer.create(c.Request.Context(), key, processed.Body, processed.MimeType)
		if errors.Is(err, storageobject.ErrConflict) {
			continue
		}
		if err != nil {
			logUncertainObject(err, bucket.Id, key)
			return nil, err
		}
		created := []interfaces.CreatedObject{{Key: key}}
		thumbnailURL := ""
		var thumbnailSize int64
		if setting.Thumbnail && len(processed.ThumbnailBytes) > 0 {
			err := writer.create(c.Request.Context(), thumb, bytes.NewReader(processed.ThumbnailBytes), "image/webp")
			if errors.Is(err, storageobject.ErrConflict) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				if cleanupErr := writer.remove(ctx, key); cleanupErr != nil {
					log.Printf("对象清理失败，需核查孤儿对象 bucket=%d key=%q", bucket.Id, key)
				}
				cancel()
				continue
			}
			if err == nil {
				thumbnailURL, thumbnailSize = thumb, int64(len(processed.ThumbnailBytes))
				created = append(created, interfaces.CreatedObject{Key: thumb})
			} else if errors.Is(err, storageobject.ErrOutcomeUncertain) {
				logUncertainObject(err, bucket.Id, thumb)
			} else {
				log.Printf("缩略图写入失败 bucket=%d key=%q: %s", bucket.Id, thumb, sanitizeUploadError(err))
			}
		}
		return &interfaces.ImageUploadResult{
			Success: true, Message: "上传成功", FileName: name, OriginalFileName: header.Filename,
			OriginalFileSize: processed.OriginalSize, FileSize: processed.FileSize, ThumbnailSize: thumbnailSize,
			MimeType: processed.MimeType, URL: key, ThumbnailURL: thumbnailURL, Storage: bucket.Type,
			Width: processed.Width, Height: processed.Height, ContentHash: processed.ContentHash,
			CreatedAt: time.Now().Format("2006-01-02 15:04:05"), CreatedObjects: created,
		}, nil
	}
	return nil, storageobject.ErrConflict
}

func logUncertainObject(err error, bucket int, key string) {
	if errors.Is(err, storageobject.ErrOutcomeUncertain) {
		log.Printf("写入结果不确定，未尝试删除，需核查孤儿对象 bucket=%d key=%q", bucket, key)
	}
}

var (
	uploadURLCredsPattern = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s@'"\)]+:[^\s@'"\)]+@[^\s'"\)]+`)
	uploadSecretPattern   = regexp.MustCompile(`(?i)(?:enc:v1:[A-Za-z0-9+/=_-]+|oneimg_pat_[A-Za-z0-9_-]+|\bbearer\s+[A-Za-z0-9._~+/=-]+)`)
)

func sanitizeUploadError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, err.Error())
	msg = uploadURLCredsPattern.ReplaceAllString(msg, "[REDACTED_URL]")
	msg = uploadSecretPattern.ReplaceAllString(msg, "[REDACTED]")
	return msg
}
