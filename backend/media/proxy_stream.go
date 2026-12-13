package media

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/buckets"
	"oneimg/backend/utils/storageobject"

	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
)

// AllowReadMethod runs before any lookup or storage access, including unknown SPA paths.
func AllowReadMethod(c *gin.Context) bool {
	if c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead {
		return true
	}
	c.Header("Allow", "GET, HEAD")
	c.AbortWithStatus(http.StatusMethodNotAllowed)
	return false
}

func isSVGMedia(c *gin.Context, mime string) bool {
	return isSVGMIME(mime) || strings.EqualFold(filepath.Ext(c.Request.URL.Path), ".svg")
}

func mediaHeaders(c *gin.Context, mime, storageType string) {
	mime = strings.TrimSpace(mime)
	if isSVGMedia(c, mime) {
		mime = "image/svg+xml"
		svgHeaders(c.Writer.Header())
		if _, wrapped := c.Writer.(*svgPolicyWriter); !wrapped {
			c.Writer = &svgPolicyWriter{c.Writer}
		}
	} else {
		if mime == "" {
			mime = "application/octet-stream"
		}
		c.Header("X-Content-Type-Options", "nosniff")
	}
	c.Header("Content-Type", mime)
	c.Header("X-Storage-Type", storageType)
	c.Header("Access-Control-Allow-Origin", "*")
	c.Header("Access-Control-Expose-Headers", "Content-Range, Accept-Ranges, Content-Length")
}

func setPublicMediaCache(c *gin.Context, mime string) {
	if isSVGMedia(c, mime) {
		return
	}
	if _, wrapped := c.Writer.(*svgPolicyWriter); wrapped {
		return
	}
	c.Header("Cache-Control", "public, max-age=31536000")
}

func isSVGMIME(mime string) bool {
	return strings.EqualFold(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0]), "image/svg+xml")
}

func svgHeaders(header http.Header) {
	header.Set("Content-Type", "image/svg+xml")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "sandbox; default-src 'none'; script-src 'none'; style-src 'unsafe-inline'; img-src data:; object-src 'none'; base-uri 'none'; form-action 'none'")
	header.Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
}

// ServeContent removes Content-Type on 304. Reinstate the policy at the final write boundary.
type svgPolicyWriter struct{ gin.ResponseWriter }

func (w *svgPolicyWriter) WriteHeader(code int) {
	svgHeaders(w.Header())
	w.ResponseWriter.WriteHeader(code)
}
func (w *svgPolicyWriter) WriteHeaderNow() { svgHeaders(w.Header()); w.ResponseWriter.WriteHeaderNow() }
func (w *svgPolicyWriter) Write(data []byte) (int, error) {
	svgHeaders(w.Header())
	return w.ResponseWriter.Write(data)
}

func requestedRange(c *gin.Context) string {
	if c.Request.Method != http.MethodGet {
		return ""
	}
	raw := c.GetHeader("Range")
	if strings.Contains(raw, ",") || !strings.HasPrefix(raw, "bytes=") {
		return ""
	}
	return raw
}

func serveMediaStore(c *gin.Context, store storage.Store, key, mime string) {
	req := storage.MediaRequest{
		Key:             key,
		Method:          c.Request.Method,
		ByteRange:       requestedRange(c),
		IfRange:         c.GetHeader("If-Range"),
		IfNoneMatch:     c.GetHeader("If-None-Match"),
		IfModifiedSince: c.GetHeader("If-Modified-Since"),
	}
	res, err := store.OpenMedia(c.Request.Context(), req)
	if err != nil {
		if isSVGMedia(c, mime) {
			mediaHeaders(c, mime, store.Type())
		} else {
			c.Writer.Header().Del("Content-Type")
			c.Writer.Header().Del("Cache-Control")
			c.Header("X-Content-Type-Options", "nosniff")
			c.Header("X-Storage-Type", store.Type())
		}
		if errors.Is(err, storageobject.ErrInvalidPath) {
			c.Status(http.StatusForbidden)
			return
		}
		c.Status(http.StatusBadGateway)
		return
	}
	writeMediaResult(c, store.Type(), res, mime)
}

func writeMediaResult(c *gin.Context, storageType string, res *storage.MediaResult, mime string) {
	if res.File != nil {
		defer res.File.Close()
		mediaHeaders(c, mime, storageType)
		if c.Request.Method == http.MethodHead || (c.GetHeader("Range") != "" && requestedRange(c) == "") {
			c.Request.Header.Del("Range")
		}
		setPublicMediaCache(c, mime)
		http.ServeContent(c.Writer, c.Request, res.FileInfo.Name(), res.FileInfo.ModTime(), res.File)
		return
	}
	if res.Body != nil {
		defer res.Body.Close()
	}
	if isSVGMIME(res.ContentType) {
		mime = "image/svg+xml"
	}
	switch res.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusNotModified:
		mediaHeaders(c, mime, storageType)
		setPublicMediaCache(c, mime)
		if res.AcceptRanges != "" {
			c.Header("Accept-Ranges", res.AcceptRanges)
		}
		if res.ETag != "" {
			c.Header("ETag", res.ETag)
		}
		if res.LastModified != "" {
			c.Header("Last-Modified", res.LastModified)
		}
		if res.ContentRange != "" {
			c.Header("Content-Range", res.ContentRange)
		}
		if res.ContentLength >= 0 {
			c.Header("Content-Length", strconv.FormatInt(res.ContentLength, 10))
		}
		c.Status(res.StatusCode)
		if c.Request.Method != http.MethodHead && res.StatusCode != http.StatusNotModified && res.Body != nil {
			_, _ = io.Copy(c.Writer, res.Body)
		}
	default:
		if isSVGMedia(c, mime) {
			mediaHeaders(c, mime, storageType)
		} else {
			c.Writer.Header().Del("Content-Type")
			c.Writer.Header().Del("Cache-Control")
			c.Header("X-Content-Type-Options", "nosniff")
			c.Header("X-Storage-Type", storageType)
		}
		if res.StatusCode == http.StatusRequestedRangeNotSatisfiable && res.ContentRange != "" {
			c.Header("Content-Range", res.ContentRange)
		}
		if res.Detail != "" && !isSVGMedia(c, mime) {
			c.JSON(res.StatusCode, mediaError(res.StatusCode, res.Detail))
			return
		}
		c.Status(res.StatusCode)
	}
}

func proxyR2File(c *gin.Context, key, mime string, _ int64, bucket models.Buckets, client *awss3.Client) {
	cfg, err := buckets.ConvertToR2Bucket(bucket.Config)
	if err != nil {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Status(http.StatusInternalServerError)
		return
	}
	serveMediaStore(c, storage.NewS3StoreWithClient(bucket.Type, cfg.R2Bucket, client), key, mime)
}

func proxyS3File(c *gin.Context, key, mime string, _ int64, bucket models.Buckets, client *awss3.Client) {
	cfg, err := buckets.ConvertToS3Bucket(bucket.Config)
	if err != nil {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Status(http.StatusInternalServerError)
		return
	}
	serveMediaStore(c, storage.NewS3StoreWithClient(bucket.Type, cfg.S3Bucket, client), key, mime)
}

func proxyWebDAVFile(c *gin.Context, path, mime string, _ int64, bucket models.Buckets) {
	store, err := storage.DefaultFactory.Open(bucket)
	if err != nil {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Status(http.StatusInternalServerError)
		return
	}
	defer store.Close()
	serveMediaStore(c, store, path, mime)
}

func writeWebDAVMediaResponse(c *gin.Context, resp *http.Response, mime string) {
	writeMediaResult(c, "webdav", storage.WebDAVMediaResult(resp, c.Request.Method), mime)
}

func proxyFTPFile(c *gin.Context, path, mime string, bucket models.Buckets) {
	store, err := storage.DefaultFactory.Open(bucket)
	if err != nil {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Status(http.StatusInternalServerError)
		return
	}
	defer store.Close()
	serveMediaStore(c, store, path, mime)
}
