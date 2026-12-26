package v3

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	DefaultBoardPageSize  = 15
	MaxBoardPageSize      = 50
	DefaultReplyPageSize  = 30
	MaxReplyPageSize      = 100
	DefaultPreviewReplies = 5
	MaxPreviewReplies     = 10
	MaxRequestBodyBytes   = 1 << 20 // 1 MiB
	MaxTitleLength        = 128
	MaxNameLength         = 64
	MaxImageURLLength     = 1024
	MaxContentLength      = 20000
	MaxEmojiBytes         = 64
	DefaultRecentLimit    = 20
	MaxRecentCapacity     = 50
	DefaultCacheTTL       = 3 * time.Second
)

var (
	ErrNotFound      = errors.New("resource not found")
	ErrForbidden     = errors.New("forbidden")
	ErrInvalidParent = errors.New("target is not a top-level thread")
	ErrDBUnavailable = errors.New("database unavailable")
)

// Config holds dependencies and security parameters for Moonchan API v3.
type Config struct {
	DB                *sql.DB
	CoverDB           *sql.DB
	Salt              string
	AdminToken        string
	AllowedOrigins    []string
	InsecureCookie    bool
	AllowLegacyCookie bool
	CacheTTL          time.Duration // 0 uses DefaultCacheTTL; negative disables micro-cache
	OAI               OAIConfig
}

// Server implements Moonchan API v3 with explicit dependency injection.
type Server struct {
	db                *sql.DB
	coverDB           *sql.DB
	salt              []byte
	adminToken        []byte
	allowedOrigins    map[string]struct{}
	insecureCookie    bool
	allowLegacyCookie bool
	recentReactions   *RecentCache
	cache             *MicroCache
	oai               *OAIGateway
}

// New constructs a v3 Server instance.
func New(cfg Config) *Server {
	origins := make(map[string]struct{}, len(cfg.AllowedOrigins))
	for _, o := range cfg.AllowedOrigins {
		trimmed := strings.TrimSpace(o)
		if trimmed != "" {
			origins[trimmed] = struct{}{}
		}
	}

	cacheTTL := cfg.CacheTTL
	if cacheTTL == 0 {
		cacheTTL = DefaultCacheTTL
	}
	var cache *MicroCache
	if cacheTTL > 0 {
		cache = NewMicroCache(cacheTTL, 256)
	}

	s := &Server{
		db:                cfg.DB,
		coverDB:           cfg.CoverDB,
		salt:              []byte(cfg.Salt),
		adminToken:        []byte(cfg.AdminToken),
		allowedOrigins:    origins,
		insecureCookie:    cfg.InsecureCookie,
		allowLegacyCookie: cfg.AllowLegacyCookie,
		recentReactions:   NewRecentCache(MaxRecentCapacity),
		cache:             cache,
		oai:               newOAIGateway(cfg.OAI),
	}

	if s.coverDB != nil {
		_ = s.ensureRandomPoolTable()
	}

	return s
}

// RegisterRoutes mounts all v3 endpoints onto the given Gin router group (e.g. r.Group("/api/v3")).
func (s *Server) RegisterRoutes(g *gin.RouterGroup) {
	g.Use(s.corsMiddleware())
	g.Use(bodyLimitMiddleware(MaxRequestBodyBytes))

	g.GET("/health", s.handleHealth)

	// Identity & sessions
	g.POST("/sessions", s.handleCreateSession)
	g.GET("/sessions/me", s.requireAuth(), s.handleGetSession)

	// Boards & threads
	g.GET("/boards/:bid/threads", blockSensitiveBoardBots(), s.handleListBoardThreads)
	g.POST("/boards/:bid/threads", s.requireAuth(), s.handleCreateThread)

	g.GET("/threads/:tid", s.handleGetThread)
	g.POST("/threads/:tid/replies", s.requireAuth(), s.handleCreateReply)
	g.DELETE("/threads/:tid", s.requireAuth(), s.handleDeleteThread)

	// Reactions
	g.GET("/threads/:tid/reactions", s.handleGetReactions)
	g.POST("/threads/:tid/reactions", s.requireAuth(), s.handleAddReaction)
	g.GET("/reactions/recent", s.handleListRecentReactions)
	g.DELETE("/reactions/recent/:tid", s.requireAdmin(), s.handleDeleteRecentReaction)

	// Covers & parameterized random pools
	g.GET("/covers/random", s.handleGetRandomCover)
	g.POST("/covers", s.requireAuth(), s.handleAddCover)
	g.GET("/pools/:pool/random", s.handleGetRandomPool)
	g.POST("/pools/:pool", s.requireAuth(), s.handleAddPoolItem)

	// Bots
	g.GET("/threads/:tid/bots/:bot", s.handleGetBot)
	g.POST("/threads/:tid/bots/:bot", s.requireAuth(), s.handleTriggerBot)

	// Agent MCP magic endpoint & direct JSON text consultation
	g.POST("/mcp", s.handleMCP)
	g.POST("/agent/consult", s.handleAgentConsult)

	// OpenAI-compatible gateway with traffic queue, quota limit & whitelist BYOK bypass
	g.POST("/oai/v1/chat/completions", s.handleOAIChatCompletions)
	g.GET("/oai/v1/models", s.handleOAIModels)
	g.GET("/oai/status", s.handleOAIStatus)
}

// Envelope is the unified JSON response wrapper for v3 success responses.
type Envelope struct {
	Data any             `json:"data"`
	Meta *PaginationMeta `json:"meta,omitempty"`
}

// PaginationMeta describes pagination state for list endpoints.
type PaginationMeta struct {
	Page     int  `json:"page"`
	PageSize int  `json:"page_size"`
	Total    *int `json:"total,omitempty"`
	HasMore  bool `json:"has_more"`
}

// ErrorBody represents a structured machine-readable error.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ErrorResponse is the unified JSON response wrapper for v3 error responses.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ThreadDTO is the v3 representation of a thread or reply.
type ThreadDTO struct {
	No         uint64       `json:"no"`
	ParentNo   uint64       `json:"parent_no,omitempty"`
	Title      string       `json:"title,omitempty"`
	Name       string       `json:"name,omitempty"`
	AuthorID   string       `json:"author_id"`
	Image      string       `json:"image,omitempty"`
	Content    string       `json:"content"`
	CreatedAt  string       `json:"created_at"`
	ReplyCount int          `json:"reply_count,omitempty"`
	Replies    []*ThreadDTO `json:"replies,omitempty"`
}

// ReactionItem represents an ordered reaction counter entry.
type ReactionItem struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
}

// SessionDTO is returned when issuing or inspecting a session.
type SessionDTO struct {
	ID    string `json:"id"`
	Token string `json:"token,omitempty"`
}

// CreateThreadRequest is the JSON payload for creating a thread or reply.
type CreateThreadRequest struct {
	Title   string `json:"title"`
	Name    string `json:"name"`
	Image   string `json:"image"`
	Content string `json:"content"`
}

// CreateReactionRequest is the JSON payload for adding a reaction.
type CreateReactionRequest struct {
	Emoji string `json:"emoji"`
}

// CreateURLRequest is the JSON payload for adding a cover or pool URL.
type CreateURLRequest struct {
	URL string `json:"url"`
}

func writeData(c *gin.Context, status int, data any) {
	c.JSON(status, Envelope{Data: data})
}

func writeList(c *gin.Context, data any, meta PaginationMeta) {
	c.JSON(http.StatusOK, Envelope{Data: data, Meta: &meta})
}

func writeCachedJSON(c *gin.Context, payload []byte) {
	c.Data(http.StatusOK, "application/json; charset=utf-8", payload)
}

func marshalEnvelope(data any, meta *PaginationMeta) ([]byte, error) {
	return json.Marshal(Envelope{Data: data, Meta: meta})
}

func writeError(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, ErrorResponse{
		Error: ErrorBody{
			Code:    code,
			Message: message,
		},
	})
}

func parsePositiveUint64(raw string) (uint64, bool) {
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || v == 0 {
		return 0, false
	}
	return v, true
}

func parsePageParams(c *gin.Context, defaultSize, maxSize int) (page, pageSize int) {
	page = 1
	if raw := strings.TrimSpace(c.Query("page")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 {
			page = v
		}
	}

	pageSize = defaultSize
	if raw := strings.TrimSpace(c.Query("page_size")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 {
			pageSize = v
		}
	}
	if pageSize > maxSize {
		pageSize = maxSize
	}
	return page, pageSize
}

func parseClampedInt(raw string, defaultVal, minVal, maxVal int) int {
	if strings.TrimSpace(raw) == "" {
		return defaultVal
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return defaultVal
	}
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}
