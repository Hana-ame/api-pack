package v3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	DefaultOAIMaxConcurrent    = 4
	DefaultOAIMaxQueue         = 32
	DefaultOAIQueueTimeout     = 30 * time.Second
	DefaultOAIUpstreamTimeout  = 120 * time.Second
	DefaultOAIRPM              = 10
	DefaultOAIDailyLimit       = 100
	DefaultOAIWhitelistMaxConn = 32
)

// OAIConfig configures the OpenAI-compatible gateway, traffic queue, rate limits,
// and whitelisted third-party endpoints for BYOK bypass.
type OAIConfig struct {
	DefaultEndpoint    string
	DefaultAPIKey      string
	DefaultModel       string
	WhitelistEndpoints []string
	MaxConcurrent      int
	MaxQueue           int
	QueueTimeout       time.Duration
	UpstreamTimeout    time.Duration
	RPM                int
	DailyLimit         int
	HTTPClient         *http.Client // optional override for tests
}

type quotaWindow struct {
	minuteBucket int64
	minuteCount  int
	dayBucket    int64
	dayCount     int
}

// oaiQuotaLimiter tracks per-identity RPM and daily request quotas with minimal CPU
// (no background tickers; O(1) integer bucket checks with lazy map cleanup).
type oaiQuotaLimiter struct {
	mu         sync.Mutex
	rpm        int
	dailyLimit int
	entries    map[string]*quotaWindow
}

func newOAIQuotaLimiter(rpm, dailyLimit int) *oaiQuotaLimiter {
	return &oaiQuotaLimiter{
		rpm:        rpm,
		dailyLimit: dailyLimit,
		entries:    make(map[string]*quotaWindow, 64),
	}
}

func (l *oaiQuotaLimiter) Allow(key string) (allowed bool, remMin, remDay int, retryAfterSec int) {
	now := time.Now()
	nowUnix := now.Unix()
	minBucket := nowUnix / 60
	dayBucket := nowUnix / 86400

	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.entries) > 2048 {
		for k, w := range l.entries {
			if w.dayBucket < dayBucket {
				delete(l.entries, k)
			}
		}
	}

	w, ok := l.entries[key]
	if !ok {
		w = &quotaWindow{minuteBucket: minBucket, dayBucket: dayBucket}
		l.entries[key] = w
	}

	if w.minuteBucket != minBucket {
		w.minuteBucket = minBucket
		w.minuteCount = 0
	}
	if w.dayBucket != dayBucket {
		w.dayBucket = dayBucket
		w.dayCount = 0
	}

	if l.rpm > 0 && w.minuteCount >= l.rpm {
		retry := int(60 - (nowUnix % 60))
		if retry <= 0 {
			retry = 1
		}
		return false, 0, max(0, l.dailyLimit-w.dayCount), retry
	}
	if l.dailyLimit > 0 && w.dayCount >= l.dailyLimit {
		retry := int(86400 - (nowUnix % 86400))
		if retry <= 0 {
			retry = 60
		}
		return false, max(0, l.rpm-w.minuteCount), 0, retry
	}

	w.minuteCount++
	w.dayCount++

	remMin = -1
	if l.rpm > 0 {
		remMin = max(0, l.rpm-w.minuteCount)
	}
	remDay = -1
	if l.dailyLimit > 0 {
		remDay = max(0, l.dailyLimit-w.dayCount)
	}
	return true, remMin, remDay, 0
}

// OAIGateway provides an OpenAI-compatible proxy with non-spinning concurrency queue,
// per-user rate limits, and whitelisted BYOK bypass.
type OAIGateway struct {
	defaultEndpoint string
	defaultAPIKey   string
	defaultModel    string
	whitelist       []string // normalized base URLs (no trailing slash)

	sem             chan struct{}
	maxConcurrent   int
	maxQueue        int
	queueTimeout    time.Duration
	upstreamTimeout time.Duration
	limiter         *oaiQuotaLimiter
	client          *http.Client

	activeCount atomic.Int64
	queuedCount atomic.Int64
	bypassCount atomic.Int64
}

func newOAIGateway(cfg OAIConfig) *OAIGateway {
	maxConc := cfg.MaxConcurrent
	if maxConc <= 0 {
		maxConc = DefaultOAIMaxConcurrent
	}
	maxQueue := cfg.MaxQueue
	if maxQueue < 0 {
		maxQueue = DefaultOAIMaxQueue
	}
	qTimeout := cfg.QueueTimeout
	if qTimeout <= 0 {
		qTimeout = DefaultOAIQueueTimeout
	}
	uTimeout := cfg.UpstreamTimeout
	if uTimeout <= 0 {
		uTimeout = DefaultOAIUpstreamTimeout
	}
	rpm := cfg.RPM
	if rpm == 0 {
		rpm = DefaultOAIRPM
	}
	daily := cfg.DailyLimit
	if daily == 0 {
		daily = DefaultOAIDailyLimit
	}

	whitelist := make([]string, 0, len(cfg.WhitelistEndpoints))
	for _, raw := range cfg.WhitelistEndpoints {
		if norm, ok := normalizeBaseURL(raw); ok {
			whitelist = append(whitelist, norm)
		}
	}

	defaultEp, _ := normalizeBaseURL(cfg.DefaultEndpoint)

	client := cfg.HTTPClient
	if client == nil {
		transport := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 60 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          128,
			MaxIdleConnsPerHost:   DefaultOAIWhitelistMaxConn,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			// Avoid wasting CPU decompressing + re-compressing passthrough streams
			DisableCompression: true,
		}
		client = &http.Client{
			Transport: transport,
		}
	}

	return &OAIGateway{
		defaultEndpoint: defaultEp,
		defaultAPIKey:   strings.TrimSpace(cfg.DefaultAPIKey),
		defaultModel:    strings.TrimSpace(cfg.DefaultModel),
		whitelist:       whitelist,
		sem:             make(chan struct{}, maxConc),
		maxConcurrent:   maxConc,
		maxQueue:        maxQueue,
		queueTimeout:    qTimeout,
		upstreamTimeout: uTimeout,
		limiter:         newOAIQuotaLimiter(rpm, daily),
		client:          client,
	}
}

func normalizeBaseURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), true
}

func (g *OAIGateway) isWhitelisted(endpoint string) bool {
	norm, ok := normalizeBaseURL(endpoint)
	if !ok {
		return false
	}
	for _, allowed := range g.whitelist {
		if norm == allowed {
			return true
		}
	}
	return false
}

type oaiRouteDecision struct {
	endpoint string
	apiKey   string
	bypass   bool
}

var (
	errOAIEndpointNotWhitelisted = errors.New("requested endpoint is not in whitelist")
	errOAIEndpointUnconfigured   = errors.New("default OAI endpoint is not configured")
	errOAIQueueFull              = errors.New("OAI request queue is full")
	errOAIQueueTimeout           = errors.New("timed out waiting in OAI queue")
)

// resolveRoute determines the target upstream endpoint, API key, and whether
// the request qualifies for whitelist BYOK bypass (bypasses both rate limit and queue).
func (g *OAIGateway) resolveRoute(reqEndpoint, reqToken string) (oaiRouteDecision, error) {
	reqEndpoint = strings.TrimSpace(reqEndpoint)
	reqToken = strings.TrimSpace(reqToken)

	if reqEndpoint != "" {
		norm, ok := normalizeBaseURL(reqEndpoint)
		if !ok || !g.isWhitelisted(norm) {
			return oaiRouteDecision{}, errOAIEndpointNotWhitelisted
		}
		if reqToken != "" {
			// Whitelisted third-party endpoint + caller-supplied token => full bypass
			return oaiRouteDecision{
				endpoint: norm,
				apiKey:   reqToken,
				bypass:   true,
			}, nil
		}
		// Whitelisted endpoint without caller token: fall back to server key, no bypass
		return oaiRouteDecision{
			endpoint: norm,
			apiKey:   g.defaultAPIKey,
			bypass:   false,
		}, nil
	}

	if g.defaultEndpoint == "" {
		return oaiRouteDecision{}, errOAIEndpointUnconfigured
	}
	return oaiRouteDecision{
		endpoint: g.defaultEndpoint,
		apiKey:   g.defaultAPIKey,
		bypass:   false,
	}, nil
}

// acquireSlot implements a zero-spin channel semaphore with bounded queue depth and timeout.
func (g *OAIGateway) acquireSlot(ctx context.Context) (release func(), err error) {
	// Fast path: non-blocking acquire if a slot is immediately free.
	select {
	case g.sem <- struct{}{}:
		g.activeCount.Add(1)
		return func() {
			g.activeCount.Add(-1)
			<-g.sem
		}, nil
	default:
	}

	// Queue path: bounded waiting count checked atomically.
	q := g.queuedCount.Add(1)
	if int(q) > g.maxQueue {
		g.queuedCount.Add(-1)
		return nil, errOAIQueueFull
	}
	defer g.queuedCount.Add(-1)

	timer := time.NewTimer(g.queueTimeout)
	defer timer.Stop()

	select {
	case g.sem <- struct{}{}:
		g.activeCount.Add(1)
		return func() {
			g.activeCount.Add(-1)
			<-g.sem
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errOAIQueueTimeout
	}
}

func (g *OAIGateway) extractCallerToken(c *gin.Context) string {
	if t := strings.TrimSpace(c.GetHeader("X-Upstream-Token")); t != "" {
		return t
	}
	if auth := strings.TrimSpace(c.GetHeader("Authorization")); strings.HasPrefix(auth, "Bearer ") {
		raw := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		// Only treat Authorization Bearer as upstream token when X-OAI-Endpoint is provided
		// (or when it is not a moonchan session token).
		if strings.TrimSpace(c.GetHeader("X-OAI-Endpoint")) != "" || strings.TrimSpace(c.Query("endpoint")) != "" {
			return raw
		}
	}
	return ""
}

func (s *Server) handleOAIStatus(c *gin.Context) {
	if s.oai == nil {
		writeError(c, http.StatusServiceUnavailable, "OAI_DISABLED", "OAI gateway is not configured")
		return
	}
	writeData(c, http.StatusOK, gin.H{
		"default_endpoint_configured": s.oai.defaultEndpoint != "",
		"default_model":               s.oai.defaultModel,
		"whitelist_endpoints":         s.oai.whitelist,
		"max_concurrent":              s.oai.maxConcurrent,
		"max_queue":                   s.oai.maxQueue,
		"active":                      s.oai.activeCount.Load(),
		"queued":                      s.oai.queuedCount.Load(),
		"bypassed_total":              s.oai.bypassCount.Load(),
		"rpm_limit":                   s.oai.limiter.rpm,
		"daily_limit":                 s.oai.limiter.dailyLimit,
	})
}

func (s *Server) handleOAIModels(c *gin.Context) {
	if s.oai == nil {
		writeError(c, http.StatusServiceUnavailable, "OAI_DISABLED", "OAI gateway is not configured")
		return
	}

	reqEndpoint := strings.TrimSpace(c.GetHeader("X-OAI-Endpoint"))
	if reqEndpoint == "" {
		reqEndpoint = strings.TrimSpace(c.Query("endpoint"))
	}
	decision, err := s.oai.resolveRoute(reqEndpoint, s.oai.extractCallerToken(c))
	if err != nil {
		if errors.Is(err, errOAIEndpointNotWhitelisted) {
			writeError(c, http.StatusForbidden, "ENDPOINT_NOT_WHITELISTED", err.Error())
			return
		}
		// If default endpoint is not set, return an empty OpenAI-compatible model list.
		c.JSON(http.StatusOK, gin.H{
			"object": "list",
			"data":   []any{},
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, decision.endpoint+"/models", nil)
	if err != nil {
		writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to build upstream request")
		return
	}
	if decision.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+decision.apiKey)
	}

	resp, err := s.oai.client.Do(req)
	if err != nil {
		writeError(c, http.StatusBadGateway, "UPSTREAM_ERROR", "failed to query upstream models")
		return
	}
	defer resp.Body.Close()

	streamUpstreamResponse(c, resp, decision.bypass)
}

func (s *Server) handleOAIChatCompletions(c *gin.Context) {
	if s.oai == nil {
		writeError(c, http.StatusServiceUnavailable, "OAI_DISABLED", "OAI gateway is not configured")
		return
	}

	reqEndpoint := strings.TrimSpace(c.GetHeader("X-OAI-Endpoint"))
	if reqEndpoint == "" {
		reqEndpoint = strings.TrimSpace(c.Query("endpoint"))
	}
	reqToken := s.oai.extractCallerToken(c)

	decision, err := s.oai.resolveRoute(reqEndpoint, reqToken)
	if err != nil {
		switch {
		case errors.Is(err, errOAIEndpointNotWhitelisted):
			writeError(c, http.StatusForbidden, "ENDPOINT_NOT_WHITELISTED", "endpoint must be in SHIJIMA_OAI_WHITELIST_ENDPOINTS")
		case errors.Is(err, errOAIEndpointUnconfigured):
			writeError(c, http.StatusServiceUnavailable, "OAI_UNCONFIGURED", "default OAI endpoint is not configured")
		default:
			writeError(c, http.StatusBadRequest, "INVALID_ENDPOINT", err.Error())
		}
		return
	}

	if decision.bypass {
		s.oai.bypassCount.Add(1)
		c.Header("X-OAI-Queue-Bypass", "true")
	} else {
		c.Header("X-OAI-Queue-Bypass", "false")
		// Identify caller by authenticated session ID when available, else client IP.
		quotaKey := "ip:" + c.ClientIP()
		if uid, ok := s.authenticateRequest(c); ok {
			quotaKey = "uid:" + uid
		}

		allowed, remMin, remDay, retryAfter := s.oai.limiter.Allow(quotaKey)
		if remMin >= 0 {
			c.Header("X-RateLimit-Remaining-Minute", strconv.Itoa(remMin))
		}
		if remDay >= 0 {
			c.Header("X-RateLimit-Remaining-Day", strconv.Itoa(remDay))
		}
		if !allowed {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
			writeError(c, http.StatusTooManyRequests, "RATE_LIMIT_EXCEEDED", "OAI rate limit or daily quota exceeded")
			return
		}

		release, qErr := s.oai.acquireSlot(c.Request.Context())
		if qErr != nil {
			switch {
			case errors.Is(qErr, errOAIQueueFull):
				c.Header("Retry-After", "5")
				writeError(c, http.StatusTooManyRequests, "QUEUE_FULL", "OAI queue is full, please retry later")
			case errors.Is(qErr, errOAIQueueTimeout):
				writeError(c, http.StatusGatewayTimeout, "QUEUE_TIMEOUT", "timed out waiting in OAI queue")
			default:
				writeError(c, http.StatusRequestTimeout, "CLIENT_CANCELLED", "request cancelled while queued")
			}
			return
		}
		defer release()
	}

	// Read raw request body once without full reflection parsing (minimal CPU).
	rawBody, err := io.ReadAll(c.Request.Body)
	if err != nil || len(bytes.TrimSpace(rawBody)) == 0 {
		writeError(c, http.StatusBadRequest, "INVALID_PAYLOAD", "request body must be non-empty JSON")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), s.oai.upstreamTimeout)
	defer cancel()

	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, decision.endpoint+"/chat/completions", bytes.NewReader(rawBody))
	if err != nil {
		writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to build upstream request")
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	if accept := c.GetHeader("Accept"); accept != "" {
		upReq.Header.Set("Accept", accept)
	}
	if decision.apiKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+decision.apiKey)
	}

	resp, err := s.oai.client.Do(upReq)
	if err != nil {
		log.Printf("[moonchan/v3/oai] upstream error (%s): %v", decision.endpoint, err)
		writeError(c, http.StatusBadGateway, "UPSTREAM_ERROR", "failed to reach upstream OAI service")
		return
	}
	defer resp.Body.Close()

	streamUpstreamResponse(c, resp, decision.bypass)
}

// streamUpstreamResponse copies upstream bytes directly using a pooled 32 KiB buffer
// and flushes SSE streams chunk-by-chunk with minimal allocations.
func streamUpstreamResponse(c *gin.Context, resp *http.Response, bypassed bool) {
	if bypassed {
		c.Header("X-OAI-Queue-Bypass", "true")
	} else {
		c.Header("X-OAI-Queue-Bypass", "false")
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json; charset=utf-8"
	}
	c.Header("Content-Type", contentType)
	if enc := resp.Header.Get("Content-Encoding"); enc != "" {
		c.Header("Content-Encoding", enc)
	}

	isSSE := strings.Contains(strings.ToLower(contentType), "text/event-stream")
	if isSSE {
		c.Header("Cache-Control", "no-cache")
		c.Header("X-Accel-Buffering", "no")
	}

	c.Status(resp.StatusCode)

	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	buf := *bufPtr

	if !isSSE {
		_, _ = io.CopyBuffer(c.Writer, resp.Body, buf)
		return
	}

	flusher, canFlush := c.Writer.(http.Flusher)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			if _, wErr := c.Writer.Write(buf[:n]); wErr != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if rErr != nil {
			return
		}
	}
}

// ConsultRequest is the shared input for MCP moonchan_consult and POST /api/v3/agent/consult.
type ConsultRequest struct {
	Prompt     string `json:"prompt"`
	System     string `json:"system,omitempty"`
	TID        uint64 `json:"tid,omitempty"`
	Model      string `json:"model,omitempty"`
	JSONMode   bool   `json:"json_mode,omitempty"`
	Endpoint   string `json:"endpoint,omitempty"`
	Token      string `json:"token,omitempty"`
	MaxTokens  int    `json:"max_tokens,omitempty"`
	QuotaIdent string `json:"-"`
}

// ConsultResult is the structured JSON response returned by text consultation.
type ConsultResult struct {
	Answer        string `json:"answer"`
	ParsedJSON    any    `json:"parsed_json,omitempty"`
	Model         string `json:"model,omitempty"`
	Usage         any    `json:"usage,omitempty"`
	BypassedQueue bool   `json:"bypassed_queue"`
}

// runConsult executes a text consultation through OAIGateway (inheriting queue, rate limit,
// and whitelist BYOK bypass) and parses JSON replies when requested.
func (s *Server) runConsult(ctx context.Context, req ConsultRequest) (*ConsultResult, int, string, error) {
	if s.oai == nil {
		return nil, http.StatusServiceUnavailable, "OAI_DISABLED", errors.New("OAI gateway is not configured")
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return nil, http.StatusBadRequest, "INVALID_PAYLOAD", errors.New("prompt is required")
	}

	decision, err := s.oai.resolveRoute(req.Endpoint, req.Token)
	if err != nil {
		if errors.Is(err, errOAIEndpointNotWhitelisted) {
			return nil, http.StatusForbidden, "ENDPOINT_NOT_WHITELISTED", err
		}
		return nil, http.StatusServiceUnavailable, "OAI_UNCONFIGURED", err
	}

	if decision.bypass {
		s.oai.bypassCount.Add(1)
	} else {
		quotaKey := req.QuotaIdent
		if quotaKey == "" {
			quotaKey = "anon"
		}
		allowed, _, _, _ := s.oai.limiter.Allow(quotaKey)
		if !allowed {
			return nil, http.StatusTooManyRequests, "RATE_LIMIT_EXCEEDED", errors.New("OAI rate limit or daily quota exceeded")
		}
		release, qErr := s.oai.acquireSlot(ctx)
		if qErr != nil {
			if errors.Is(qErr, errOAIQueueFull) {
				return nil, http.StatusTooManyRequests, "QUEUE_FULL", qErr
			}
			return nil, http.StatusGatewayTimeout, "QUEUE_TIMEOUT", qErr
		}
		defer release()
	}

	sysPrompt := strings.TrimSpace(req.System)
	if sysPrompt == "" {
		if req.JSONMode {
			sysPrompt = "You are a concise assistant. Respond strictly with a valid JSON object."
		} else {
			sysPrompt = "You are a concise, helpful assistant."
		}
	}

	// Optional thread context injection when tid > 0 and DB is available.
	userContent := prompt
	if req.TID > 0 && s.db != nil {
		if th, _, tErr := s.getThreadWithReplies(ctx, req.TID, 1, 20); tErr == nil && th != nil {
			var sb strings.Builder
			sb.WriteString("[Thread #")
			sb.WriteString(strconv.FormatUint(th.No, 10))
			sb.WriteString("]\n")
			if th.Title != "" {
				sb.WriteString("Title: ")
				sb.WriteString(th.Title)
				sb.WriteByte('\n')
			}
			sb.WriteString(th.Content)
			sb.WriteByte('\n')
			for _, rep := range th.Replies {
				sb.WriteString("\n[Reply #")
				sb.WriteString(strconv.FormatUint(rep.No, 10))
				sb.WriteString("]: ")
				sb.WriteString(rep.Content)
			}
			sb.WriteString("\n\n[Question]\n")
			sb.WriteString(prompt)
			userContent = sb.String()
		}
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = s.oai.defaultModel
	}

	payload := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": userContent},
		},
		"stream": false,
	}
	if req.JSONMode {
		payload["response_format"] = map[string]string{"type": "json_object"}
	}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, http.StatusInternalServerError, "INTERNAL_ERROR", err
	}

	upCtx, cancel := context.WithTimeout(ctx, s.oai.upstreamTimeout)
	defer cancel()

	upReq, err := http.NewRequestWithContext(upCtx, http.MethodPost, decision.endpoint+"/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, http.StatusInternalServerError, "INTERNAL_ERROR", err
	}
	upReq.Header.Set("Content-Type", "application/json")
	if decision.apiKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+decision.apiKey)
	}

	resp, err := s.oai.client.Do(upReq)
	if err != nil {
		return nil, http.StatusBadGateway, "UPSTREAM_ERROR", fmt.Errorf("upstream request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, http.StatusBadGateway, "UPSTREAM_ERROR", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, http.StatusBadGateway, "UPSTREAM_ERROR", fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}

	var parsed struct {
		Model   string `json:"model"`
		Usage   any    `json:"usage"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil || len(parsed.Choices) == 0 {
		return nil, http.StatusBadGateway, "UPSTREAM_INVALID_RESPONSE", errors.New("upstream returned malformed completion JSON")
	}

	answer := strings.TrimSpace(parsed.Choices[0].Message.Content)
	res := &ConsultResult{
		Answer:        answer,
		Model:         parsed.Model,
		Usage:         parsed.Usage,
		BypassedQueue: decision.bypass,
	}

	// Best-effort JSON extraction when JSONMode is enabled or answer looks like JSON.
	if req.JSONMode || strings.HasPrefix(answer, "{") || strings.HasPrefix(answer, "[") {
		var obj any
		if json.Unmarshal([]byte(answer), &obj) == nil {
			res.ParsedJSON = obj
		}
	}

	return res, http.StatusOK, "", nil
}
