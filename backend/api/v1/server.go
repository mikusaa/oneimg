package v1

import (
	"context"
	"mime/multipart"

	"oneimg/backend/services"

	"github.com/gin-gonic/gin"
)

type Server struct {
	services      *services.Services
	limiter       *rateLimiter
	loginThrottle *loginThrottle
	importLimiter *services.ImportLimiter
	downloadImage func(context.Context, string, int64) (*multipart.FileHeader, func(), error)
}

func NewServer(svc *services.Services) *Server {
	return &Server{
		services:      svc,
		limiter:       newRateLimiter(),
		loginThrottle: newLoginThrottle(),
		importLimiter: services.NewImportLimiter(services.DefaultImportGlobalLimit, services.DefaultImportPerUserLimit),
		downloadImage: services.DownloadRemoteImage,
	}
}

func (s *Server) svc(c *gin.Context) *services.Services {
	return s.services.WithContext(c.Request.Context())
}
