package media

import (
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/utils/ftp"
	"oneimg/backend/utils/s3"
	"oneimg/backend/utils/settings"
	"oneimg/backend/utils/storageobject"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type mediaProxyError struct {
	Status int    `json:"status"`
	Detail string `json:"detail"`
}

func mediaError(status int, detail string) mediaProxyError {
	return mediaProxyError{Status: status, Detail: detail}
}

func lookupImageByPath(db *gorm.DB, cleanPath string) (models.Image, bool, error) {
	var imageModel models.Image
	res := db.Where("url = ?", cleanPath).Order("id ASC").Limit(1).Find(&imageModel)
	if res.Error != nil {
		return models.Image{}, false, res.Error
	}
	if res.RowsAffected > 0 {
		return imageModel, true, nil
	}
	res = db.Where("thumbnail = ?", cleanPath).Order("id ASC").Limit(1).Find(&imageModel)
	if res.Error != nil {
		return models.Image{}, false, res.Error
	}
	if res.RowsAffected > 0 {
		return imageModel, true, nil
	}
	return models.Image{}, false, nil
}

func ImageProxy(c *gin.Context) bool {
	if !AllowReadMethod(c) {
		return true
	}
	// 获取并清理路径
	cleanPath := c.Request.URL.Path
	if cleanPath == "" || cleanPath == "/" {
		// 根路径不应由图片代理处理，由 NoRoute 后续逻辑处理
		return false
	}

	// 获取数据库实例
	db := database.GetDB()
	if db == nil || db.DB == nil {
		return false
	}

	// 查询图片信息
	ctx := c.Request.Context()
	queryDB := db.DB.WithContext(ctx)
	imageModel, found, err := lookupImageByPath(queryDB, cleanPath)
	if err != nil || !found {
		// 图片不存在，直接返回，交给 NoRoute 后续逻辑处理（如渲染 SPA）
		return false
	}

	c.Header("X-Content-Type-Options", "nosniff")

	// 获取配置信息
	setting, setErr := settings.GetSettingsContext(ctx)
	if setErr != nil {
		log.Printf("媒体代理获取系统配置失败: %v", setErr)
		c.JSON(http.StatusInternalServerError, mediaError(http.StatusInternalServerError, "获取系统配置失败"))
		return true
	}

	// 检查是否开启来源白名单
	if setting.RefererWhiteEnable && setting.RefererWhiteList != "" {
		// 校验Referer白名单
		if !checkReferer(c.Request.Referer(), setting.RefererWhiteList, GetSelfDomain(c)) {
			c.JSON(http.StatusForbidden, mediaError(http.StatusForbidden, "来源非法"))
			return true
		}
	}

	// 校验图片元信息
	if imageModel.Width == 0 && imageModel.Height == 0 && !strings.HasPrefix(imageModel.MimeType, "video/") {
		log.Printf("图片[%s]元信息不完整（宽高为0），继续代理访问", cleanPath)
	}

	// 获取存储配置
	var bucket models.Buckets
	if err := queryDB.Where("id = ?", imageModel.BucketId).First(&bucket).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, mediaError(http.StatusNotFound, "存储配置不存在"))
			return true
		}
		log.Printf("媒体代理查询存储配置失败: %v", err)
		c.JSON(http.StatusInternalServerError, mediaError(http.StatusInternalServerError, "存储配置查询失败"))
		return true
	}

	var imageUrl string
	mimeType := imageModel.MimeType
	isThumbnail := imageModel.Thumbnail == cleanPath
	// 判断当前访问的是缩略图还是原图
	if isThumbnail {
		imageUrl = imageModel.Thumbnail
		mimeType = "image/webp"
	} else {
		imageUrl = imageModel.Url
	}
	if isSVGMedia(c, mimeType) {
		// Preserve SVG protective headers even when the backend returns a cache/error status.
		mediaHeaders(c, mimeType, imageModel.Storage)
	}

	switch imageModel.Storage {
	case "default":
		proxyLocalFile(c, imageUrl, mimeType)

	case "webdav":
		proxyWebDAVFile(c, imageUrl, mimeType, imageModel.FileSize, bucket)
	case "r2":
		// 初始化S3客户端
		s3Client, err := s3.NewS3Client(setting, bucket)
		if err != nil {
			log.Printf("媒体代理 R2 客户端初始化失败: %v", err)
			c.JSON(http.StatusInternalServerError, mediaError(http.StatusInternalServerError, "R2 客户端初始化失败"))
			return true
		}
		proxyR2File(c, imageUrl, mimeType, imageModel.FileSize, bucket, s3Client)

	case "s3":
		// 初始化S3客户端
		s3Client, err := s3.NewS3Client(setting, bucket)
		if err != nil {
			log.Printf("媒体代理 S3 客户端初始化失败: %v", err)
			c.JSON(http.StatusInternalServerError, mediaError(http.StatusInternalServerError, "S3 客户端初始化失败"))
			return true
		}
		// 代理S3/R2文件
		proxyS3File(c, imageUrl, mimeType, imageModel.FileSize, bucket, s3Client)

	case "ftp":
		proxyFTPFile(c, imageUrl, mimeType, bucket)

	default:
		c.JSON(http.StatusUnprocessableEntity, mediaError(http.StatusUnprocessableEntity, "不支持的存储类型"))
	}

	return true
}

// proxyLocalFile 本地文件代理
func proxyLocalFile(c *gin.Context, realPath string, mimeType string) {
	mediaHeaders(c, mimeType, "default")
	if c.Request.Method == http.MethodHead || (c.GetHeader("Range") != "" && requestedRange(c) == "") {
		c.Request.Header.Del("Range")
	}
	fullPath := localProxyPath(realPath)
	// 去除第一个/和\
	fullPath = strings.TrimPrefix(fullPath, "/")
	fullPath = strings.TrimPrefix(fullPath, "\\")

	file, err := os.Open(fullPath)
	if os.IsNotExist(err) {
		c.JSON(http.StatusNotFound, mediaError(http.StatusNotFound, "文件不存在"))
		return
	} else if os.IsPermission(err) {
		c.JSON(http.StatusForbidden, mediaError(http.StatusForbidden, "文件不可访问"))
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, mediaError(http.StatusInternalServerError, "文件状态验证失败"))
		return
	}
	defer file.Close()

	fileInfo, err := file.Stat()
	if err != nil {
		c.JSON(http.StatusInternalServerError, mediaError(http.StatusInternalServerError, "文件状态验证失败"))
		return
	}

	if fileInfo.IsDir() {
		c.JSON(http.StatusForbidden, mediaError(http.StatusForbidden, "文件不可访问"))
		return
	}

	if _, _, _, err := singleRange(requestedRange(c), fileInfo.Size()); err != nil {
		rangeError(c, fileInfo.Size())
		return
	}
	setPublicMediaCache(c, mimeType)
	// 流式传输
	http.ServeContent(c.Writer, c.Request, fileInfo.Name(), fileInfo.ModTime(), file)
}

func localProxyPath(realPath string) string {
	return storageobject.LocalPath(realPath)
}

func isThumbnailPath(path string) bool {
	cleanPath := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(path)), "/")
	return strings.HasPrefix(cleanPath, "thumbnails/") || strings.Contains(cleanPath, "/thumbnails/")
}

// 辅助函数
func cleanFTPPath(path string) string {
	return ftp.ObjectPath(path)
}

// 辅助函数，校验来源
func checkReferer(referer string, whiteList string, selfDomain string) bool {
	if referer == "" {
		return true
	}

	refererDomain, err := extractDomainFromReferer(referer)
	if err != nil {
		return false
	}

	selfDomain = strings.TrimSpace(strings.ToLower(selfDomain))
	if selfDomain != "" {
		if refererDomain == selfDomain || strings.HasSuffix(refererDomain, "."+selfDomain) {
			return true
		}
	}

	whiteListDomains := strings.Split(strings.TrimSpace(whiteList), ",")

	domainSet := make(map[string]bool)
	for _, d := range whiteListDomains {
		domain := strings.ToLower(strings.TrimSpace(d))
		if domain != "" {
			domainSet[domain] = true
		}
	}

	for allowedDomain := range domainSet {
		if refererDomain == allowedDomain {
			return true
		}
		if strings.HasSuffix(refererDomain, "."+allowedDomain) {
			return true
		}
	}

	return false
}

func extractDomainFromReferer(referer string) (string, error) {
	referer = strings.TrimSpace(referer)
	lower := strings.ToLower(referer)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		referer = "http://" + referer
	}

	// 解析URL
	parsedURL, err := url.Parse(referer)
	if err != nil {
		return "", err
	}

	host := strings.ToLower(parsedURL.Hostname())
	if host == "" {
		return "", errors.New("empty referer host")
	}

	return host, nil
}

// 辅助函数，获取本站域名
func GetSelfDomain(c *gin.Context) string {
	if config.App != nil {
		if appURL := strings.TrimSpace(config.App.AppURL); appURL != "" {
			if parsed, err := url.Parse(appURL); err == nil && parsed.Hostname() != "" {
				return strings.ToLower(parsed.Hostname())
			}
		}
	}
	if c == nil || c.Request == nil {
		return ""
	}
	return extractHostFromHostPort(c.Request.Host)
}

func extractHostFromHostPort(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return strings.ToLower(strings.TrimSpace(host))
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]"))
}
