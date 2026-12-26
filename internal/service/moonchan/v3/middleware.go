package v3

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

var sensitiveBids = map[string]struct{}{
	"46":  {},
	"48":  {},
	"103": {},
}

// corsMiddleware enforces an explicit origin allowlist instead of reflecting arbitrary origins.
func (s *Server) corsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		if origin != "" {
			if _, ok := s.allowedOrigins[origin]; ok {
				c.Header("Access-Control-Allow-Origin", origin)
				c.Header("Vary", "Origin")
				c.Header("Access-Control-Allow-Credentials", "true")
				c.Header("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
				c.Header("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Admin-Token, X-Moonchan-Token, X-OAI-Endpoint, X-Upstream-Token")
				c.Header("Access-Control-Max-Age", "600")
			}
		}

		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

func bodyLimitMiddleware(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		}
		c.Next()
	}
}

func blockSensitiveBoardBots() gin.HandlerFunc {
	return func(c *gin.Context) {
		bid := c.Param("bid")
		if _, sensitive := sensitiveBids[bid]; sensitive && containsSearchBot(c.GetHeader("User-Agent")) {
			writeList(c, []*ThreadDTO{}, PaginationMeta{
				Page:     1,
				PageSize: DefaultBoardPageSize,
				HasMore:  false,
			})
			c.Abort()
			return
		}
		c.Next()
	}
}
