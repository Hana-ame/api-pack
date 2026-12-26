package v3

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/glebarez/go-sqlite"
)

func newTestEngine(t *testing.T, coverDB *sql.DB) (*gin.Engine, *Server) {
	t.Helper()
	return newTestEngineWithOAI(t, coverDB, OAIConfig{})
}

func newTestEngineWithOAI(t *testing.T, coverDB *sql.DB, oaiCfg OAIConfig) (*gin.Engine, *Server) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	srv := New(Config{
		CoverDB:           coverDB,
		Salt:              "test-secret-salt",
		AdminToken:        "super-secret-admin",
		AllowedOrigins:    []string{"https://moonchan.xyz"},
		InsecureCookie:    true,
		AllowLegacyCookie: true,
		CacheTTL:          2 * time.Second,
		OAI:               oaiCfg,
	})
	r := gin.New()
	r.Use(gin.Recovery())
	srv.RegisterRoutes(r.Group("/api/v3"))
	return r, srv
}

func TestSessionIssuanceIgnoresSpoofedID(t *testing.T) {
	r, srv := newTestEngine(t, nil)

	req := httptest.NewRequest(http.MethodPost, "/api/v3/sessions?id=admin123", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d, want 201 (body=%s)", w.Code, w.Body.String())
	}

	var resp struct {
		Data SessionDTO `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Data.ID == "" || resp.Data.ID == "admin123" {
		t.Fatalf("unexpected issued id=%q", resp.Data.ID)
	}
	if gotID, ok := srv.verifyToken(resp.Data.Token); !ok || gotID != resp.Data.ID {
		t.Fatalf("issued token failed verification: ok=%v gotID=%q", ok, gotID)
	}

	cookies := w.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != v3CookieName || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly %s cookie, got %+v", v3CookieName, cookies)
	}
}

func TestAuthRejectsMalformedCookieWithoutPanic(t *testing.T) {
	r, _ := newTestEngine(t, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/v3/sessions/me", nil)
	req.AddCookie(&http.Cookie{Name: v3CookieName, Value: "malformed_no_dot"})
	req.AddCookie(&http.Cookie{Name: legacyCookieName, Value: "malformed_no_pipe"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d, want 401", w.Code)
	}
}

func TestAuthSupportsLegacyV2CookieCompat(t *testing.T) {
	r, _ := newTestEngine(t, nil)

	sum := sha256.Sum256([]byte("LEGACY01test-secret-salt"))
	legacyVal := "LEGACY01|" + hex.EncodeToString(sum[:])

	req := httptest.NewRequest(http.MethodGet, "/api/v3/sessions/me", nil)
	req.AddCookie(&http.Cookie{Name: legacyCookieName, Value: legacyVal})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200 (body=%s)", w.Code, w.Body.String())
	}
}

func TestCORSAllowlist(t *testing.T) {
	r, _ := newTestEngine(t, nil)

	reqAllowed := httptest.NewRequest(http.MethodOptions, "/api/v3/health", nil)
	reqAllowed.Header.Set("Origin", "https://moonchan.xyz")
	wAllowed := httptest.NewRecorder()
	r.ServeHTTP(wAllowed, reqAllowed)
	if got := wAllowed.Header().Get("Access-Control-Allow-Origin"); got != "https://moonchan.xyz" {
		t.Fatalf("allowed origin header=%q, want https://moonchan.xyz", got)
	}

	reqBlocked := httptest.NewRequest(http.MethodOptions, "/api/v3/health", nil)
	reqBlocked.Header.Set("Origin", "https://evil.example")
	wBlocked := httptest.NewRecorder()
	r.ServeHTTP(wBlocked, reqBlocked)
	if got := wBlocked.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed origin was reflected: %q", got)
	}
}

func TestRandomPoolRejectsSQLInjectionAndWorksSafely(t *testing.T) {
	coverDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer coverDB.Close()

	r, srv := newTestEngine(t, coverDB)
	token := srv.formatToken("USER0001")

	body := bytes.NewBufferString(`{"url":"https://example.com/a.jpg"}`)
	reqInject := httptest.NewRequest(http.MethodPost, "/api/v3/pools/foo;DROP%20TABLE%20cover", body)
	reqInject.Header.Set("Authorization", "Bearer "+token)
	reqInject.Header.Set("Content-Type", "application/json")
	wInject := httptest.NewRecorder()
	r.ServeHTTP(wInject, reqInject)
	if wInject.Code != http.StatusBadRequest {
		t.Fatalf("sql injection pool name status=%d, want 400", wInject.Code)
	}

	bodyOK := bytes.NewBufferString(`{"url":"https://example.com/pic.png"}`)
	reqOK := httptest.NewRequest(http.MethodPost, "/api/v3/pools/anime_bg", bodyOK)
	reqOK.Header.Set("Authorization", "Bearer "+token)
	reqOK.Header.Set("Content-Type", "application/json")
	wOK := httptest.NewRecorder()
	r.ServeHTTP(wOK, reqOK)
	if wOK.Code != http.StatusCreated {
		t.Fatalf("valid pool insert status=%d, want 201 (body=%s)", wOK.Code, wOK.Body.String())
	}

	reqGet := httptest.NewRequest(http.MethodGet, "/api/v3/pools/anime_bg/random?format=json", nil)
	wGet := httptest.NewRecorder()
	r.ServeHTTP(wGet, reqGet)
	if wGet.Code != http.StatusOK {
		t.Fatalf("pool random status=%d, want 200 (body=%s)", wGet.Code, wGet.Body.String())
	}
}

func TestRecentCacheConcurrency(t *testing.T) {
	rc := NewRecentCache(10)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(v uint64) {
			defer wg.Done()
			rc.Touch(v)
			_ = rc.List(5)
			if v%3 == 0 {
				rc.Delete(v)
			}
		}(uint64(i + 1))
	}
	wg.Wait()
	if got := len(rc.List(50)); got > 10 {
		t.Fatalf("cache exceeded capacity: %d", got)
	}
}

func TestAdminDeleteRecentReactionRequiresToken(t *testing.T) {
	r, srv := newTestEngine(t, nil)
	srv.recentReactions.Touch(42)

	reqNoAuth := httptest.NewRequest(http.MethodDelete, "/api/v3/reactions/recent/42", nil)
	wNoAuth := httptest.NewRecorder()
	r.ServeHTTP(wNoAuth, reqNoAuth)
	if wNoAuth.Code != http.StatusForbidden {
		t.Fatalf("status=%d, want 403", wNoAuth.Code)
	}

	reqAdmin := httptest.NewRequest(http.MethodDelete, "/api/v3/reactions/recent/42", nil)
	reqAdmin.Header.Set("X-Admin-Token", "super-secret-admin")
	wAdmin := httptest.NewRecorder()
	r.ServeHTTP(wAdmin, reqAdmin)
	if wAdmin.Code != http.StatusNoContent {
		t.Fatalf("status=%d, want 204", wAdmin.Code)
	}
}

func TestOAIGatewayRateLimitAndWhitelistBypass(t *testing.T) {
	// Mock default upstream and whitelisted third-party upstream
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","model":"mock-model","choices":[{"message":{"role":"assistant","content":"{\"ok\":true,\"source\":\"` + r.Header.Get("Authorization") + `\"}"}}]}`))
	}))
	defer upstream.Close()

	thirdParty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-3p","model":"third-party-model","choices":[{"message":{"role":"assistant","content":"{\"ok\":true,\"bypass\":true}"}}]}`))
	}))
	defer thirdParty.Close()

	r, _ := newTestEngineWithOAI(t, nil, OAIConfig{
		DefaultEndpoint:    upstream.URL + "/v1",
		DefaultAPIKey:      "server-key",
		DefaultModel:       "mock-model",
		WhitelistEndpoints: []string{thirdParty.URL + "/v1"},
		MaxConcurrent:      2,
		MaxQueue:           2,
		RPM:                1,
		DailyLimit:         10,
	})

	// 1st request to default pool -> 200
	req1 := httptest.NewRequest(http.MethodPost, "/api/v3/oai/v1/chat/completions", bytes.NewBufferString(`{"model":"mock-model","messages":[{"role":"user","content":"hi"}]}`))
	req1.Header.Set("Content-Type", "application/json")
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK || w1.Header().Get("X-OAI-Queue-Bypass") != "false" {
		t.Fatalf("1st default request: status=%d bypass=%q body=%s", w1.Code, w1.Header().Get("X-OAI-Queue-Bypass"), w1.Body.String())
	}

	// 2nd request within same minute -> 429 RATE_LIMIT_EXCEEDED
	req2 := httptest.NewRequest(http.MethodPost, "/api/v3/oai/v1/chat/completions", bytes.NewBufferString(`{"model":"mock-model","messages":[{"role":"user","content":"hi again"}]}`))
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusTooManyRequests {
		t.Fatalf("2nd default request: status=%d, want 429", w2.Code)
	}

	// Non-whitelisted endpoint -> 403 ENDPOINT_NOT_WHITELISTED
	reqEvil := httptest.NewRequest(http.MethodPost, "/api/v3/oai/v1/chat/completions", bytes.NewBufferString(`{"model":"x","messages":[]}`))
	reqEvil.Header.Set("Content-Type", "application/json")
	reqEvil.Header.Set("X-OAI-Endpoint", "https://evil.internal/v1")
	reqEvil.Header.Set("X-Upstream-Token", "sk-user")
	wEvil := httptest.NewRecorder()
	r.ServeHTTP(wEvil, reqEvil)
	if wEvil.Code != http.StatusForbidden {
		t.Fatalf("non-whitelisted endpoint: status=%d, want 403", wEvil.Code)
	}

	// Whitelisted third-party endpoint + user token -> bypasses exhausted RPM & queue -> 200
	reqBypass := httptest.NewRequest(http.MethodPost, "/api/v3/oai/v1/chat/completions", bytes.NewBufferString(`{"model":"third-party-model","messages":[{"role":"user","content":"bypass"}]}`))
	reqBypass.Header.Set("Content-Type", "application/json")
	reqBypass.Header.Set("X-OAI-Endpoint", thirdParty.URL+"/v1")
	reqBypass.Header.Set("X-Upstream-Token", "sk-byok-123")
	wBypass := httptest.NewRecorder()
	r.ServeHTTP(wBypass, reqBypass)
	if wBypass.Code != http.StatusOK || wBypass.Header().Get("X-OAI-Queue-Bypass") != "true" {
		t.Fatalf("whitelisted BYOK bypass: status=%d bypass=%q body=%s", wBypass.Code, wBypass.Header().Get("X-OAI-Queue-Bypass"), wBypass.Body.String())
	}
}

func TestMCPAndAgentConsultJSON(t *testing.T) {
	thirdParty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-mcp","model":"gpt-mock","choices":[{"message":{"role":"assistant","content":"{\"summary\":\"all good\",\"score\":95}"}}]}`))
	}))
	defer thirdParty.Close()

	r, _ := newTestEngineWithOAI(t, nil, OAIConfig{
		DefaultEndpoint:    thirdParty.URL + "/v1",
		DefaultAPIKey:      "srv-key",
		DefaultModel:       "gpt-mock",
		WhitelistEndpoints: []string{thirdParty.URL + "/v1"},
		RPM:                10,
		DailyLimit:         100,
	})

	// 1. MCP initialize
	reqInit := httptest.NewRequest(http.MethodPost, "/api/v3/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	reqInit.Header.Set("Content-Type", "application/json")
	wInit := httptest.NewRecorder()
	r.ServeHTTP(wInit, reqInit)
	if wInit.Code != http.StatusOK {
		t.Fatalf("mcp initialize status=%d body=%s", wInit.Code, wInit.Body.String())
	}

	// 2. MCP tools/list
	reqList := httptest.NewRequest(http.MethodPost, "/api/v3/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	reqList.Header.Set("Content-Type", "application/json")
	wList := httptest.NewRecorder()
	r.ServeHTTP(wList, reqList)
	if wList.Code != http.StatusOK || !bytes.Contains(wList.Body.Bytes(), []byte("moonchan_consult")) {
		t.Fatalf("mcp tools/list failed: status=%d body=%s", wList.Code, wList.Body.String())
	}

	// 3. MCP tools/call moonchan_consult with BYOK bypass
	callBody := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"moonchan_consult","arguments":{"prompt":"analyze","json_mode":true,"endpoint":"` + thirdParty.URL + `/v1","token":"sk-user"}}}`
	reqCall := httptest.NewRequest(http.MethodPost, "/api/v3/mcp", bytes.NewBufferString(callBody))
	reqCall.Header.Set("Content-Type", "application/json")
	wCall := httptest.NewRecorder()
	r.ServeHTTP(wCall, reqCall)
	if wCall.Code != http.StatusOK || !bytes.Contains(wCall.Body.Bytes(), []byte(`"bypassed_queue":true`)) {
		t.Fatalf("mcp tools/call moonchan_consult failed: status=%d body=%s", wCall.Code, wCall.Body.String())
	}

	// 4. Direct /api/v3/agent/consult
	reqConsult := httptest.NewRequest(http.MethodPost, "/api/v3/agent/consult", bytes.NewBufferString(`{"prompt":"hello","json_mode":true}`))
	reqConsult.Header.Set("Content-Type", "application/json")
	wConsult := httptest.NewRecorder()
	r.ServeHTTP(wConsult, reqConsult)
	if wConsult.Code != http.StatusOK || !bytes.Contains(wConsult.Body.Bytes(), []byte(`"score":95`)) {
		t.Fatalf("agent consult failed: status=%d body=%s", wConsult.Code, wConsult.Body.String())
	}
}

func TestMicroCacheAndZeroAllocValidators(t *testing.T) {
	mc := NewMicroCache(50*time.Millisecond, 8)
	mc.Set("board:1:15:5", []byte(`{"data":[]}`))
	if got, ok := mc.Get("board:1:15:5"); !ok || string(got) != `{"data":[]}` {
		t.Fatalf("expected cache hit, got ok=%v val=%q", ok, string(got))
	}
	mc.DeletePrefix("board:1:")
	if _, ok := mc.Get("board:1:15:5"); ok {
		t.Fatalf("expected cache miss after prefix delete")
	}

	if !isValidPoolName("anime_bg-01") || isValidPoolName("foo;DROP TABLE") || isValidPoolName("") {
		t.Fatalf("isValidPoolName returned unexpected result")
	}
	if !containsSearchBot("Mozilla/5.0 (compatible; Googlebot/2.1)") || containsSearchBot("Chrome/130.0") {
		t.Fatalf("containsSearchBot returned unexpected result")
	}
}
