package v3

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/Hana-ame/api-pack/pkg/randomreader"
	"github.com/gin-gonic/gin"
)

const (
	v3CookieName     = "mc_v3_auth"
	legacyCookieName = "auth"
	ctxUserIDKey     = "v3_user_id"
	sessionIDLen     = 8
	cookieMaxAgeSec  = 3600 * 24 * 365 * 2 // 2 years
)

func (s *Server) signID(id string) string {
	mac := hmac.New(sha256.New, s.salt)
	mac.Write([]byte(id))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) formatToken(id string) string {
	return id + "." + s.signID(id)
}

func (s *Server) verifyToken(token string) (string, bool) {
	id, sig, ok := strings.Cut(token, ".")
	if !ok || id == "" || sig == "" {
		return "", false
	}
	expected := s.signID(id)
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return "", false
	}
	return id, true
}

// verifyLegacyCookie validates a v2 "id|sha256(id+salt)" cookie in constant time
// without panicking on malformed values or allocating a concatenated buffer.
func (s *Server) verifyLegacyCookie(raw string) (string, bool) {
	id, sig, ok := strings.Cut(raw, "|")
	if !ok || id == "" || sig == "" {
		return "", false
	}
	h := sha256.New()
	h.Write([]byte(id))
	h.Write(s.salt)
	expected := hex.EncodeToString(h.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return "", false
	}
	return id, true
}

func (s *Server) authenticateRequest(c *gin.Context) (string, bool) {
	// 1. Dedicated X-Moonchan-Token header (useful when Authorization carries a third-party OAI key)
	if tok := strings.TrimSpace(c.GetHeader("X-Moonchan-Token")); tok != "" {
		if id, ok := s.verifyToken(tok); ok {
			return id, true
		}
		return "", false
	}

	// 2. Authorization: Bearer <id>.<hmac>
	if authHeader := strings.TrimSpace(c.GetHeader("Authorization")); authHeader != "" {
		if strings.HasPrefix(authHeader, "Bearer ") {
			token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
			if id, ok := s.verifyToken(token); ok {
				return id, true
			}
		}
		// Do not immediately reject if a valid cookie exists (e.g. OAI endpoint with third-party Bearer).
	}

	// 3. V3 HMAC-signed HttpOnly cookie
	if raw, err := c.Cookie(v3CookieName); err == nil && raw != "" {
		if id, ok := s.verifyToken(raw); ok {
			return id, true
		}
	}

	// 4. Optional read-only migration compatibility with v2 auth cookie
	if s.allowLegacyCookie {
		if raw, err := c.Cookie(legacyCookieName); err == nil && raw != "" {
			if id, ok := s.verifyLegacyCookie(raw); ok {
				return id, true
			}
		}
	}

	return "", false
}

func (s *Server) requireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if len(s.salt) == 0 {
			writeError(c, http.StatusServiceUnavailable, "AUTH_MISCONFIGURED", "authentication secret is not configured")
			return
		}
		id, ok := s.authenticateRequest(c)
		if !ok {
			writeError(c, http.StatusUnauthorized, "UNAUTHORIZED", "valid session cookie or bearer token required")
			return
		}
		c.Set(ctxUserIDKey, id)
		c.Next()
	}
}

func (s *Server) requireAdmin() gin.HandlerFunc {
	return func(c *gin.Context) {
		if len(s.adminToken) == 0 {
			writeError(c, http.StatusServiceUnavailable, "ADMIN_DISABLED", "admin token is not configured")
			return
		}
		provided := []byte(strings.TrimSpace(c.GetHeader("X-Admin-Token")))
		if len(provided) == 0 || !hmac.Equal(provided, s.adminToken) {
			writeError(c, http.StatusForbidden, "FORBIDDEN", "invalid admin token")
			return
		}
		c.Next()
	}
}

func (s *Server) handleCreateSession(c *gin.Context) {
	if len(s.salt) == 0 {
		writeError(c, http.StatusServiceUnavailable, "AUTH_MISCONFIGURED", "authentication secret is not configured")
		return
	}

	// Always generate the identity server-side; never accept user-supplied IDs.
	buf := make([]byte, sessionIDLen)
	if _, err := randomreader.Read(buf); err != nil {
		writeError(c, http.StatusInternalServerError, "SESSION_GENERATION_FAILED", "failed to generate session identity")
		return
	}
	id := string(buf)
	token := s.formatToken(id)

	secure := !s.insecureCookie
	sameSite := http.SameSiteLaxMode
	if secure && len(s.allowedOrigins) > 0 {
		sameSite = http.SameSiteNoneMode
	}

	c.SetSameSite(sameSite)
	c.SetCookie(v3CookieName, token, cookieMaxAgeSec, "/api/v3", "", secure, true)

	writeData(c, http.StatusCreated, SessionDTO{
		ID:    id,
		Token: token,
	})
}

func (s *Server) handleGetSession(c *gin.Context) {
	writeData(c, http.StatusOK, SessionDTO{
		ID: c.GetString(ctxUserIDKey),
	})
}
