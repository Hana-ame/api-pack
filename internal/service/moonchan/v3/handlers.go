package v3

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Hana-ame/api-pack/internal/service/moonchan/bot"
	"github.com/gin-gonic/gin"
)

func (s *Server) handleHealth(c *gin.Context) {
	if s.db == nil {
		writeError(c, http.StatusServiceUnavailable, "DB_UNAVAILABLE", "database is not initialized")
		return
	}
	if err := s.db.PingContext(c.Request.Context()); err != nil {
		writeError(c, http.StatusServiceUnavailable, "DB_UNHEALTHY", "database ping failed")
		return
	}
	writeData(c, http.StatusOK, gin.H{"status": "ok"})
}

func (s *Server) handleListBoardThreads(c *gin.Context) {
	bid, ok := parsePositiveUint64(c.Param("bid"))
	if !ok {
		writeError(c, http.StatusBadRequest, "INVALID_BOARD_ID", "bid must be a positive integer")
		return
	}

	page, pageSize := parsePageParams(c, DefaultBoardPageSize, MaxBoardPageSize)
	previewReplies := parseClampedInt(c.Query("preview_replies"), DefaultPreviewReplies, 0, MaxPreviewReplies)

	cacheKey := ""
	if page == 1 && s.cache != nil {
		cacheKey = "board:" + strconv.FormatUint(bid, 10) + ":" + strconv.Itoa(pageSize) + ":" + strconv.Itoa(previewReplies)
		if cached, ok := s.cache.Get(cacheKey); ok {
			c.Header("X-Cache", "HIT")
			writeCachedJSON(c, cached)
			return
		}
	}

	threads, hasMore, err := s.listBoardThreads(c.Request.Context(), bid, page, pageSize, previewReplies)
	if err != nil {
		s.writeStoreError(c, err)
		return
	}

	meta := PaginationMeta{
		Page:     page,
		PageSize: pageSize,
		HasMore:  hasMore,
	}
	if cacheKey != "" {
		if raw, mErr := marshalEnvelope(threads, &meta); mErr == nil {
			s.cache.Set(cacheKey, raw)
			c.Header("X-Cache", "MISS")
			writeCachedJSON(c, raw)
			return
		}
	}
	writeList(c, threads, meta)
}

func (s *Server) handleCreateThread(c *gin.Context) {
	bid, ok := parsePositiveUint64(c.Param("bid"))
	if !ok {
		writeError(c, http.StatusBadRequest, "INVALID_BOARD_ID", "bid must be a positive integer")
		return
	}

	req, errMsg := bindAndValidatePost(c)
	if errMsg != "" {
		writeError(c, http.StatusBadRequest, "INVALID_PAYLOAD", errMsg)
		return
	}

	created, err := s.createThread(
		c.Request.Context(),
		bid,
		req,
		c.GetString(ctxUserIDKey),
		c.GetHeader("Cf-Ipcountry"),
		c.ClientIP(),
	)
	if err != nil {
		s.writeStoreError(c, err)
		return
	}

	if s.cache != nil {
		s.cache.DeletePrefix("board:" + strconv.FormatUint(bid, 10) + ":")
	}
	s.dispatchBotsAsync(created)
	writeData(c, http.StatusCreated, created)
}

func (s *Server) handleGetThread(c *gin.Context) {
	tid, ok := parsePositiveUint64(c.Param("tid"))
	if !ok {
		writeError(c, http.StatusBadRequest, "INVALID_THREAD_ID", "tid must be a positive integer")
		return
	}

	page, pageSize := parsePageParams(c, DefaultReplyPageSize, MaxReplyPageSize)
	thread, hasMore, err := s.getThreadWithReplies(c.Request.Context(), tid, page, pageSize)
	if err != nil {
		s.writeStoreError(c, err)
		return
	}

	total := thread.ReplyCount
	writeList(c, thread, PaginationMeta{
		Page:     page,
		PageSize: pageSize,
		Total:    &total,
		HasMore:  hasMore,
	})
}

func (s *Server) handleCreateReply(c *gin.Context) {
	tid, ok := parsePositiveUint64(c.Param("tid"))
	if !ok {
		writeError(c, http.StatusBadRequest, "INVALID_THREAD_ID", "tid must be a positive integer")
		return
	}

	req, errMsg := bindAndValidatePost(c)
	if errMsg != "" {
		writeError(c, http.StatusBadRequest, "INVALID_PAYLOAD", errMsg)
		return
	}

	created, err := s.createReply(
		c.Request.Context(),
		tid,
		req,
		c.GetString(ctxUserIDKey),
		c.GetHeader("Cf-Ipcountry"),
		c.ClientIP(),
	)
	if err != nil {
		s.writeStoreError(c, err)
		return
	}

	s.dispatchBotsAsync(created)
	writeData(c, http.StatusCreated, created)
}

func (s *Server) handleDeleteThread(c *gin.Context) {
	tid, ok := parsePositiveUint64(c.Param("tid"))
	if !ok {
		writeError(c, http.StatusBadRequest, "INVALID_THREAD_ID", "tid must be a positive integer")
		return
	}

	err := s.softDeleteThread(c.Request.Context(), tid, c.GetString(ctxUserIDKey))
	if err != nil {
		s.writeStoreError(c, err)
		return
	}

	s.recentReactions.Delete(tid)
	if s.cache != nil {
		s.cache.DeletePrefix("board:")
		s.cache.DeletePrefix("recent:")
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) handleGetReactions(c *gin.Context) {
	tid, ok := parsePositiveUint64(c.Param("tid"))
	if !ok {
		writeError(c, http.StatusBadRequest, "INVALID_THREAD_ID", "tid must be a positive integer")
		return
	}

	items, err := s.getReactions(c.Request.Context(), tid)
	if err != nil {
		s.writeStoreError(c, err)
		return
	}

	writeData(c, http.StatusOK, gin.H{
		"tid":       tid,
		"reactions": items,
	})
}

func (s *Server) handleAddReaction(c *gin.Context) {
	tid, ok := parsePositiveUint64(c.Param("tid"))
	if !ok {
		writeError(c, http.StatusBadRequest, "INVALID_THREAD_ID", "tid must be a positive integer")
		return
	}

	var req CreateReactionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, "INVALID_PAYLOAD", "request body must be valid JSON")
		return
	}

	emoji := strings.TrimSpace(req.Emoji)
	if emoji == "" || len(emoji) > MaxEmojiBytes {
		writeError(c, http.StatusBadRequest, "INVALID_EMOJI", "emoji must be 1 to 64 bytes")
		return
	}

	if err := s.addReaction(c.Request.Context(), tid, emoji); err != nil {
		s.writeStoreError(c, err)
		return
	}

	s.recentReactions.Touch(tid)
	if s.cache != nil {
		s.cache.DeletePrefix("recent:")
	}

	if emoji == "🎲" {
		_, _ = s.createReply(
			c.Request.Context(),
			tid,
			CreateThreadRequest{Content: "自动roll点 [1,100]\n@rd 1d100"},
			c.GetString(ctxUserIDKey),
			c.GetHeader("Cf-Ipcountry"),
			c.ClientIP(),
		)
	}

	items, err := s.getReactions(c.Request.Context(), tid)
	if err != nil {
		s.writeStoreError(c, err)
		return
	}

	writeData(c, http.StatusOK, gin.H{
		"tid":       tid,
		"emoji":     emoji,
		"reactions": items,
	})
}

func (s *Server) handleListRecentReactions(c *gin.Context) {
	limit := parseClampedInt(c.Query("limit"), DefaultRecentLimit, 1, MaxRecentCapacity)
	previewReplies := parseClampedInt(c.Query("preview_replies"), DefaultPreviewReplies, 0, MaxPreviewReplies)

	cacheKey := ""
	if s.cache != nil {
		cacheKey = "recent:" + strconv.Itoa(limit) + ":" + strconv.Itoa(previewReplies)
		if cached, ok := s.cache.Get(cacheKey); ok {
			c.Header("X-Cache", "HIT")
			writeCachedJSON(c, cached)
			return
		}
	}

	tids := s.recentReactions.List(limit)
	threads, err := s.getThreadsByIDs(c.Request.Context(), tids, previewReplies)
	if err != nil {
		s.writeStoreError(c, err)
		return
	}

	if cacheKey != "" {
		if raw, mErr := marshalEnvelope(threads, nil); mErr == nil {
			s.cache.Set(cacheKey, raw)
			c.Header("X-Cache", "MISS")
			writeCachedJSON(c, raw)
			return
		}
	}
	writeData(c, http.StatusOK, threads)
}

func (s *Server) handleDeleteRecentReaction(c *gin.Context) {
	tid, ok := parsePositiveUint64(c.Param("tid"))
	if !ok {
		writeError(c, http.StatusBadRequest, "INVALID_THREAD_ID", "tid must be a positive integer")
		return
	}

	if !s.recentReactions.Delete(tid) {
		writeError(c, http.StatusNotFound, "RECENT_REACTION_NOT_FOUND", "tid not in recent reactions cache")
		return
	}
	if s.cache != nil {
		s.cache.DeletePrefix("recent:")
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) handleGetRandomCover(c *gin.Context) {
	if s.coverDB == nil {
		writeError(c, http.StatusServiceUnavailable, "COVER_DB_UNAVAILABLE", "cover database is not initialized")
		return
	}

	var key int64
	var value string
	err := s.coverDB.QueryRowContext(c.Request.Context(),
		`SELECT key, value FROM cover ORDER BY RANDOM() LIMIT 1`,
	).Scan(&key, &value)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(c, http.StatusNotFound, "COVER_NOT_FOUND", "no covers available")
			return
		}
		log.Printf("[moonchan/v3] query random cover: %v", err)
		writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to load cover")
		return
	}

	if c.Query("format") == "json" {
		writeData(c, http.StatusOK, gin.H{"key": key, "url": value})
		return
	}
	c.Redirect(http.StatusFound, value)
}

func (s *Server) handleAddCover(c *gin.Context) {
	if s.coverDB == nil {
		writeError(c, http.StatusServiceUnavailable, "COVER_DB_UNAVAILABLE", "cover database is not initialized")
		return
	}

	targetURL, errMsg := bindAndValidateURL(c)
	if errMsg != "" {
		writeError(c, http.StatusBadRequest, "INVALID_URL", errMsg)
		return
	}

	res, err := s.coverDB.ExecContext(c.Request.Context(),
		`INSERT INTO cover (value) VALUES (?)`,
		targetURL,
	)
	if err != nil {
		log.Printf("[moonchan/v3] insert cover: %v", err)
		writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to save cover")
		return
	}
	id, _ := res.LastInsertId()
	writeData(c, http.StatusCreated, gin.H{"key": id, "url": targetURL})
}

func (s *Server) handleGetRandomPool(c *gin.Context) {
	if s.coverDB == nil {
		writeError(c, http.StatusServiceUnavailable, "COVER_DB_UNAVAILABLE", "pool database is not initialized")
		return
	}

	pool := strings.TrimSpace(c.Param("pool"))
	if !isValidPoolName(pool) {
		writeError(c, http.StatusBadRequest, "INVALID_POOL_NAME", "pool must match ^[a-zA-Z0-9_-]{1,32}$")
		return
	}

	var id int64
	var value string
	err := s.coverDB.QueryRowContext(c.Request.Context(),
		`SELECT id, url FROM random_pools WHERE pool = ? ORDER BY RANDOM() LIMIT 1`,
		pool,
	).Scan(&id, &value)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(c, http.StatusNotFound, "POOL_EMPTY", "no records found for this pool")
			return
		}
		log.Printf("[moonchan/v3] query random pool %q: %v", pool, err)
		writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to load pool item")
		return
	}

	if c.Query("format") == "json" {
		writeData(c, http.StatusOK, gin.H{"id": id, "pool": pool, "url": value})
		return
	}
	c.Redirect(http.StatusFound, value)
}

func (s *Server) handleAddPoolItem(c *gin.Context) {
	if s.coverDB == nil {
		writeError(c, http.StatusServiceUnavailable, "COVER_DB_UNAVAILABLE", "pool database is not initialized")
		return
	}

	pool := strings.TrimSpace(c.Param("pool"))
	if !isValidPoolName(pool) || pool == "cover" {
		writeError(c, http.StatusBadRequest, "INVALID_POOL_NAME", "pool must match ^[a-zA-Z0-9_-]{1,32}$ and cannot be 'cover'")
		return
	}

	targetURL, errMsg := bindAndValidateURL(c)
	if errMsg != "" {
		writeError(c, http.StatusBadRequest, "INVALID_URL", errMsg)
		return
	}

	res, err := s.coverDB.ExecContext(c.Request.Context(),
		`INSERT INTO random_pools (pool, url) VALUES (?, ?)`,
		pool, targetURL,
	)
	if err != nil {
		log.Printf("[moonchan/v3] insert pool %q: %v", pool, err)
		writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to save pool item")
		return
	}
	id, _ := res.LastInsertId()
	writeData(c, http.StatusCreated, gin.H{"id": id, "pool": pool, "url": targetURL})
}

func (s *Server) handleGetBot(c *gin.Context) {
	tid, ok := parsePositiveUint64(c.Param("tid"))
	if !ok {
		writeError(c, http.StatusBadRequest, "INVALID_THREAD_ID", "tid must be a positive integer")
		return
	}
	botName := normalizeBotName(c.Param("bot"))
	if botName == "" {
		writeError(c, http.StatusBadRequest, "INVALID_BOT_NAME", "bot name is required")
		return
	}
	query := c.Query("q")

	body, status, err := bot.Response(int64(tid), botName, query)
	if err != nil {
		writeError(c, http.StatusBadRequest, "BOT_QUERY_FAILED", err.Error())
		return
	}

	switch status {
	case "done":
		var decoded any
		if len(body) > 0 && json.Unmarshal(body, &decoded) == nil {
			writeData(c, http.StatusOK, gin.H{"status": "done", "result": decoded})
			return
		}
		writeData(c, http.StatusOK, gin.H{"status": "done", "result": string(body)})
	case "pending":
		writeData(c, http.StatusAccepted, gin.H{"status": "pending"})
	default:
		writeError(c, http.StatusNotFound, "BOT_RESULT_NOT_FOUND", "no bot response found")
	}
}

func (s *Server) handleTriggerBot(c *gin.Context) {
	tid, ok := parsePositiveUint64(c.Param("tid"))
	if !ok {
		writeError(c, http.StatusBadRequest, "INVALID_THREAD_ID", "tid must be a positive integer")
		return
	}
	botName := normalizeBotName(c.Param("bot"))
	if botName == "" {
		writeError(c, http.StatusBadRequest, "INVALID_BOT_NAME", "bot name is required")
		return
	}

	thread, err := s.getThreadByNo(c.Request.Context(), tid)
	if err != nil {
		s.writeStoreError(c, err)
		return
	}

	payload, err := json.Marshal(legacyBotPayload(thread))
	if err != nil {
		writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to encode thread")
		return
	}

	if err := bot.Request(int64(tid), botName, c.Query("q"), payload); err != nil {
		log.Printf("[moonchan/v3] bot request %s tid=%d: %v", botName, tid, err)
		writeError(c, http.StatusInternalServerError, "BOT_REQUEST_FAILED", "bot execution failed")
		return
	}

	writeData(c, http.StatusAccepted, gin.H{"status": "accepted", "tid": tid, "bot": botName})
}

func (s *Server) writeStoreError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(c, http.StatusNotFound, "NOT_FOUND", "requested resource does not exist")
	case errors.Is(err, ErrForbidden):
		writeError(c, http.StatusForbidden, "FORBIDDEN", "you do not have permission to modify this resource")
	case errors.Is(err, ErrInvalidParent):
		writeError(c, http.StatusConflict, "INVALID_PARENT", "cannot reply to a reply; target must be a top-level thread")
	case errors.Is(err, ErrDBUnavailable):
		writeError(c, http.StatusServiceUnavailable, "DB_UNAVAILABLE", "database is currently unavailable")
	default:
		log.Printf("[moonchan/v3] internal error: %v", err)
		writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error")
	}
}

func (s *Server) dispatchBotsAsync(thread *ThreadDTO) {
	if thread == nil || thread.Content == "" {
		return
	}
	payload, err := json.Marshal(legacyBotPayload(thread))
	if err != nil {
		return
	}

	lines := strings.Split(thread.Content, "\n")
	tid := int64(thread.No)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[moonchan/v3] recovered panic in bot dispatch tid=%d: %v", tid, r)
			}
		}()
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "@") {
				continue
			}
			botName, query, _ := strings.Cut(trimmed, " ")
			if err := bot.Request(tid, botName, strings.TrimSpace(query), payload); err != nil {
				log.Printf("[moonchan/v3] bot %s tid=%d failed: %v", botName, tid, err)
			}
		}
	}()
}

// legacyBotPayload adapts ThreadDTO to the JSON keys expected by existing bot.Request handlers.
func legacyBotPayload(t *ThreadDTO) map[string]any {
	return map[string]any{
		"no":  t.No,
		"r":   t.ParentNo,
		"t":   t.Title,
		"n":   t.Name,
		"id":  t.AuthorID,
		"p":   t.Image,
		"txt": t.Content,
		"ts":  t.CreatedAt,
	}
}

func normalizeBotName(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		return ""
	}
	if !strings.HasPrefix(name, "@") {
		return "@" + name
	}
	return name
}

func bindAndValidatePost(c *gin.Context) (CreateThreadRequest, string) {
	var req CreateThreadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		return req, "request body must be valid JSON"
	}

	req.Title = strings.TrimSpace(req.Title)
	req.Name = strings.TrimSpace(req.Name)
	req.Image = strings.TrimSpace(req.Image)
	req.Content = strings.TrimSpace(req.Content)

	if req.Content == "" && req.Image == "" {
		return req, "content or image is required"
	}
	if utf8.RuneCountInString(req.Title) > MaxTitleLength {
		return req, "title exceeds maximum length"
	}
	if utf8.RuneCountInString(req.Name) > MaxNameLength {
		return req, "name exceeds maximum length"
	}
	if len(req.Image) > MaxImageURLLength {
		return req, "image exceeds maximum length"
	}
	if utf8.RuneCountInString(req.Content) > MaxContentLength {
		return req, "content exceeds maximum length"
	}
	return req, ""
}

func bindAndValidateURL(c *gin.Context) (string, string) {
	var req CreateURLRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		return "", "request body must be valid JSON with a url field"
	}
	raw := strings.TrimSpace(req.URL)
	if raw == "" || len(raw) > MaxImageURLLength {
		return "", "url is required and must be <= 1024 bytes"
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", "url must be a valid http or https URL"
	}
	return parsed.String(), ""
}
