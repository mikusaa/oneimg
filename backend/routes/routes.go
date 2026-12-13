package routes

import (
	"context"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	apiV1 "oneimg/backend/api/v1"
	"oneimg/backend/app"
	"oneimg/backend/config"
	"oneimg/backend/media"
	"oneimg/backend/middlewares"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/goccy/go-yaml"
)

// 设置路由
func SetupRoutes(frontendFS fs.FS, system *app.System) *gin.Engine {
	cfg := system.Config

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	proxies, err := config.ParseTrustedProxies(strings.Join(cfg.TrustedProxies, ","))
	if err != nil {
		panic(err)
	}
	if err := r.SetTrustedProxies(proxies); err != nil {
		panic(err)
	}
	r.HandleMethodNotAllowed = true
	v1Server := apiV1.NewServer(system.Services)

	// 基础中间件
	r.Use(gin.Logger())
	r.Use(gin.Recovery())
	r.Use(securityHeadersMiddleware())
	r.Use(middlewares.SessionMiddleware(cfg))
	r.Use(apiV1.RequestIDMiddleware())
	r.Use(v1Server.OriginProtection())

	// 跨域配置
	r.Use(cors.New(cors.Config{
		AllowOriginFunc: func(origin string) bool {
			return allowedBrowserOrigin(origin, cfg.AppURL)
		},
		AllowMethods:     []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Accept", "Authorization", "X-Requested-With", "X-OneImg-CSRF", "X-Request-ID"},
		ExposeHeaders:    []string{"Content-Length", "Location", "Retry-After", "X-Request-ID"},
		AllowCredentials: true,
		MaxAge:           12 * time.Hour,
	}))

	distFS, err := fs.Sub(frontendFS, "frontend/dist")
	if err != nil {
		panic("加载前端文件失败：" + err.Error())
	}
	assetsFS, _ := fs.Sub(distFS, "assets")
	assetsFileServer := http.StripPrefix("/assets", http.FileServer(noDirFS{fs: http.FS(assetsFS)}))
	assetsHandler := func(c *gin.Context) {
		assetsFileServer.ServeHTTP(c.Writer, c.Request)
	}
	r.GET("/assets/*filepath", assetsHandler)
	r.HEAD("/assets/*filepath", assetsHandler)

	// 静态资源与健康检查
	faviconHandler := func(c *gin.Context) {
		content, err := fs.ReadFile(distFS, "favicon.ico")
		if err != nil {
			c.Status(http.StatusNoContent)
			return
		}
		if c.Request.Method == http.MethodHead {
			c.Header("Content-Type", "image/x-icon")
			c.Header("Content-Length", strconv.Itoa(len(content)))
			c.Status(http.StatusOK)
			return
		}
		c.Data(http.StatusOK, "image/x-icon", content)
	}
	r.GET("/favicon.ico", faviconHandler)
	r.HEAD("/favicon.ico", faviconHandler)

	healthHandler := func(c *gin.Context) {
		writeHealth := func(status int, state string) {
			c.Header("Cache-Control", "no-store")
			if c.Request.Method == http.MethodHead {
				c.Header("Content-Type", "application/json; charset=utf-8")
				c.Status(status)
				return
			}
			c.JSON(status, gin.H{"status": state})
		}
		if system == nil || system.Database == nil || system.Database.DB == nil {
			writeHealth(http.StatusServiceUnavailable, "unavailable")
			return
		}
		sqlDB, err := system.Database.DB.DB()
		if err != nil {
			writeHealth(http.StatusServiceUnavailable, "unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()
		if err := sqlDB.PingContext(ctx); err != nil {
			writeHealth(http.StatusServiceUnavailable, "unavailable")
			return
		}
		writeHealth(http.StatusOK, "ok")
	}
	r.GET("/healthz", healthHandler)
	r.HEAD("/healthz", healthHandler)

	v1Server.Register(r)
	r.GET("/api/openapi.yaml", func(c *gin.Context) {
		content, err := fs.ReadFile(frontendFS, "api/openapi.yaml")
		if err != nil {
			v1Server.NotFound(c)
			return
		}
		c.Data(http.StatusOK, "application/yaml; charset=utf-8", content)
	})
	var (
		openAPIJSONOnce     sync.Once
		openAPIJSONContent  []byte
		openAPIJSONNotFound bool
		openAPIJSONErr      error
	)
	r.GET("/api/openapi.json", func(c *gin.Context) {
		openAPIJSONOnce.Do(func() {
			content, err := fs.ReadFile(frontendFS, "api/openapi.yaml")
			if err != nil {
				openAPIJSONNotFound = true
				return
			}
			openAPIJSONContent, openAPIJSONErr = yaml.YAMLToJSON(content)
		})
		if openAPIJSONNotFound {
			v1Server.NotFound(c)
			return
		}
		if openAPIJSONErr != nil {
			c.String(http.StatusInternalServerError, "OpenAPI 文档转换失败")
			return
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", openAPIJSONContent)
	})
	r.GET("/api/docs", func(c *gin.Context) {
		c.Header("Content-Security-Policy", apiDocsCSP)
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(apiDocsHTML))
	})
	r.NoMethod(v1Server.MethodNotAllowed)

	// 前端SPA路由与图片代理逻辑集成
	r.NoRoute(func(c *gin.Context) {
		// 1. API路径返回404
		if isAPIPath(c.Request.URL.Path) {
			v1Server.NotFound(c)
			return
		}
		if !media.AllowReadMethod(c) {
			return
		}

		// 2. 尝试通过图片代理识别图片路径
		if media.ImageProxy(c) {
			return
		}

		// 3. 回退到前端 SPA 页面
		c.Header("X-Frame-Options", "DENY")
		c.Header("Content-Security-Policy", "frame-ancestors 'none'")
		indexContent, err := fs.ReadFile(distFS, "index.html")
		if err != nil {
			c.String(http.StatusInternalServerError, "加载前端页面失败：%s", err)
			return
		}

		// 返回HTML内容
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, string(indexContent))
	})

	return r
}

const (
	apiDocsCSP  = "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	apiDocsHTML = `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>OneImg API 文档</title>
  <style>
    :root { color-scheme: light dark; }
    body { margin: 0; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; line-height: 1.6; padding: 2rem 1.25rem; background: Canvas; color: CanvasText; }
    main { max-width: 44rem; margin: 0 auto; }
    h1 { font-size: 1.5rem; margin: 0 0 0.75rem; }
    p { margin: 0 0 1rem; opacity: 0.85; }
    ul { list-style: none; padding: 0; margin: 1.25rem 0; display: grid; gap: 0.75rem; }
    li a { display: block; padding: 0.85rem 1rem; border: 1px solid color-mix(in srgb, currentColor 20%, transparent); border-radius: 0.5rem; color: LinkText; text-decoration: none; font-weight: 600; }
    li a:hover { border-color: LinkText; }
    code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 0.9em; }
  </style>
</head>
<body>
  <main>
    <h1>OneImg OpenAPI 契约</h1>
    <p>为避免外部 CDN 脚本风险并支持离线与内网部署，此页面不加载第三方资源。请直接下载或导入下方 OpenAPI 文档：</p>
    <ul>
      <li><a href="/api/openapi.yaml">OpenAPI YAML (<code>/api/openapi.yaml</code>)</a></li>
      <li><a href="/api/openapi.json">OpenAPI JSON (<code>/api/openapi.json</code>)</a></li>
    </ul>
    <p>外部客户端请通过个人访问令牌（PAT）并携带 <code>Authorization: Bearer &lt;token&gt;</code> 请求头访问 <code>/api/v1</code>。</p>
  </main>
</body>
</html>`
)

func securityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		path := c.Request.URL.Path
		switch {
		case isAPIPath(path):
			c.Header("X-Frame-Options", "DENY")
			c.Header("Content-Security-Policy", "frame-ancestors 'none'")
		case path == "/favicon.ico" || strings.HasPrefix(path, "/assets/"):
			c.Header("X-Frame-Options", "DENY")
		}
		c.Next()
	}
}

func isAPIPath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
}

type noDirFS struct {
	fs http.FileSystem
}

func (n noDirFS) Open(name string) (http.File, error) {
	f, err := n.fs.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, fs.ErrNotExist
	}
	return f, nil
}

func allowedBrowserOrigin(origin, appURL string) bool {
	if strings.TrimSpace(origin) == "" {
		return true
	}
	parsedOrigin, originErr := url.Parse(strings.TrimSpace(origin))
	parsedApp, appErr := url.Parse(strings.TrimSpace(appURL))
	if originErr == nil && appErr == nil && strings.EqualFold(parsedOrigin.Scheme, parsedApp.Scheme) && strings.EqualFold(parsedOrigin.Host, parsedApp.Host) {
		return true
	}
	return originErr == nil && isLoopbackHTTPOrigin(parsedOrigin) && isLoopbackHTTPOrigin(parsedApp)
}

func isLoopbackHTTPOrigin(parsed *url.URL) bool {
	host := strings.ToLower(parsed.Hostname())
	return (parsed.Scheme == "http" || parsed.Scheme == "https") && (host == "localhost" || host == "127.0.0.1" || host == "::1")
}
