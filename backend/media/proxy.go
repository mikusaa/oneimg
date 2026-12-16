package media

import (
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"

	"oneimg/backend/config"
	"oneimg/backend/database"
	"oneimg/backend/models"
	"oneimg/backend/storage"
	"oneimg/backend/utils/settings"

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
	res = db.Where("poster = ?", cleanPath).Order("id ASC").Limit(1).Find(&imageModel)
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
	cleanPath := c.Request.URL.Path
	if cleanPath == "" || cleanPath == "/" {
		return false
	}

	db := database.GetDB()
	if db == nil || db.DB == nil {
		return false
	}

	ctx := c.Request.Context()
	queryDB := db.DB.WithContext(ctx)
	imageModel, found, err := lookupImageByPath(queryDB, cleanPath)
	if err != nil || !found {
		return false
	}

	c.Header("X-Content-Type-Options", "nosniff")

	setting, setErr := settings.GetSettingsContext(ctx)
	if setErr != nil {
		log.Printf("媒体代理获取系统配置失败: %v", setErr)
		c.JSON(http.StatusInternalServerError, mediaError(http.StatusInternalServerError, "获取系统配置失败"))
		return true
	}

	if setting.RefererWhiteEnable && setting.RefererWhiteList != "" {
		if !checkReferer(c.Request.Referer(), setting.RefererWhiteList, GetSelfDomain(c)) {
			c.JSON(http.StatusForbidden, mediaError(http.StatusForbidden, "来源非法"))
			return true
		}
	}

	if imageModel.Width == 0 && imageModel.Height == 0 && !strings.HasPrefix(imageModel.MimeType, "video/") {
		log.Printf("图片[%s]元信息不完整（宽高为0），继续代理访问", cleanPath)
	}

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
	switch {
	case imageModel.Thumbnail == cleanPath:
		imageUrl = imageModel.Thumbnail
		mimeType = "image/webp"
	case imageModel.Poster == cleanPath:
		imageUrl = imageModel.Poster
		mimeType = "image/webp"
	default:
		imageUrl = imageModel.Url
	}
	if isSVGMedia(c, mimeType) {
		// Preserve SVG protective headers even when the backend returns a cache/error status.
		mediaHeaders(c, mimeType, imageModel.Storage)
	}

	openBucket := bucket
	openBucket.Type = imageModel.Storage
	store, err := storage.DefaultFactory.Open(openBucket)
	if err != nil {
		if errors.Is(err, storage.ErrUnsupportedStorageType) {
			c.JSON(http.StatusUnprocessableEntity, mediaError(http.StatusUnprocessableEntity, "不支持的存储类型"))
			return true
		}
		log.Printf("媒体代理存储客户端初始化失败 (%s): %v", imageModel.Storage, err)
		c.JSON(http.StatusInternalServerError, mediaError(http.StatusInternalServerError, "存储客户端初始化失败"))
		return true
	}
	defer store.Close()

	serveMediaStore(c, store, imageUrl, mimeType)
	return true
}

func proxyLocalFile(c *gin.Context, realPath string, mimeType string) {
	serveMediaStore(c, storage.NewLocalStore(), realPath, mimeType)
}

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
