package v3

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

const mcpProtocolVersion = "2025-03-26"

// jsonRPCRequest is a lightweight JSON-RPC 2.0 envelope for Streamable HTTP MCP.
type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCResponse struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      any           `json:"id,omitempty"`
	Result  any           `json:"result,omitempty"`
	Error   *jsonRPCError `json:"error,omitempty"`
}

// Pre-marshaled static tools/list result to avoid allocating tool schemas on every call.
var mcpToolsListPayload = []map[string]any{
	{
		"name":        "moonchan_consult",
		"description": "Text consultation magic tool returning structured JSON. Optionally injects a Moonchan thread as context, and supports whitelisted third-party OAI endpoint + token bypass.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt":     map[string]any{"type": "string", "description": "Question or instruction to consult"},
				"system":     map[string]any{"type": "string", "description": "Optional system prompt"},
				"tid":        map[string]any{"type": "integer", "description": "Optional thread number to inject as context"},
				"model":      map[string]any{"type": "string", "description": "Optional model override"},
				"json_mode":  map[string]any{"type": "boolean", "description": "Force JSON object response format (default true)"},
				"endpoint":   map[string]any{"type": "string", "description": "Optional whitelisted third-party OAI base URL"},
				"token":      map[string]any{"type": "string", "description": "Optional third-party API key (bypasses queue & rate limit with whitelisted endpoint)"},
				"max_tokens": map[string]any{"type": "integer", "description": "Optional max completion tokens"},
			},
			"required": []string{"prompt"},
		},
	},
	{
		"name":        "moonchan_list_board",
		"description": "List threads in a Moonchan board with preview replies.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"bid":             map[string]any{"type": "integer", "description": "Board ID"},
				"page":            map[string]any{"type": "integer", "description": "1-based page number"},
				"page_size":       map[string]any{"type": "integer", "description": "Items per page (max 50)"},
				"preview_replies": map[string]any{"type": "integer", "description": "Preview replies per thread (0-10)"},
			},
			"required": []string{"bid"},
		},
	},
	{
		"name":        "moonchan_get_thread",
		"description": "Get a Moonchan thread and its paginated replies.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tid":       map[string]any{"type": "integer", "description": "Thread ID"},
				"page":      map[string]any{"type": "integer", "description": "1-based reply page"},
				"page_size": map[string]any{"type": "integer", "description": "Replies per page (max 100)"},
			},
			"required": []string{"tid"},
		},
	},
	{
		"name":        "moonchan_search_threads",
		"description": "Search non-deleted threads by keyword (optionally scoped to a board).",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Keyword to search in title or content"},
				"bid":   map[string]any{"type": "integer", "description": "Optional board ID filter"},
				"limit": map[string]any{"type": "integer", "description": "Max results (1-50, default 20)"},
			},
			"required": []string{"query"},
		},
	},
	{
		"name":        "moonchan_get_reactions",
		"description": "Get ordered emoji reaction counts for a thread.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tid": map[string]any{"type": "integer", "description": "Thread ID"},
			},
			"required": []string{"tid"},
		},
	},
}

// handleAgentConsult provides a lightweight non-JSON-RPC endpoint for direct text consultation
// returning structured JSON.
func (s *Server) handleAgentConsult(c *gin.Context) {
	var req ConsultRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, "INVALID_PAYLOAD", "request body must be valid JSON")
		return
	}

	if req.Endpoint == "" {
		req.Endpoint = strings.TrimSpace(c.GetHeader("X-OAI-Endpoint"))
	}
	if req.Token == "" {
		req.Token = strings.TrimSpace(c.GetHeader("X-Upstream-Token"))
	}
	req.QuotaIdent = "ip:" + c.ClientIP()
	if uid, ok := s.authenticateRequest(c); ok {
		req.QuotaIdent = "uid:" + uid
	}

	res, status, code, err := s.runConsult(c.Request.Context(), req)
	if err != nil {
		writeError(c, status, code, err.Error())
		return
	}
	if res.BypassedQueue {
		c.Header("X-OAI-Queue-Bypass", "true")
	} else {
		c.Header("X-OAI-Queue-Bypass", "false")
	}
	writeData(c, http.StatusOK, res)
}

// handleMCP implements a stateless Streamable HTTP MCP JSON-RPC 2.0 endpoint
// designed for zero idle connection overhead and minimal CPU usage.
func (s *Server) handleMCP(c *gin.Context) {
	var rpc jsonRPCRequest
	if err := c.ShouldBindJSON(&rpc); err != nil || rpc.JSONRPC != "2.0" || rpc.Method == "" {
		c.JSON(http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   &jsonRPCError{Code: -32600, Message: "invalid JSON-RPC 2.0 request"},
		})
		return
	}

	// JSON-RPC notifications have no id and expect 202 Accepted with no body.
	if rpc.ID == nil && strings.HasPrefix(rpc.Method, "notifications/") {
		c.Status(http.StatusAccepted)
		return
	}

	switch rpc.Method {
	case "initialize":
		c.JSON(http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      rpc.ID,
			Result: map[string]any{
				"protocolVersion": mcpProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    "moonchan-v3-mcp",
					"version": "3.0.0",
				},
			},
		})
	case "ping":
		c.JSON(http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      rpc.ID,
			Result:  map[string]any{},
		})
	case "tools/list":
		c.JSON(http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      rpc.ID,
			Result:  map[string]any{"tools": mcpToolsListPayload},
		})
	case "tools/call":
		s.handleMCPToolCall(c, rpc)
	default:
		c.JSON(http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      rpc.ID,
			Error:   &jsonRPCError{Code: -32601, Message: "method not found: " + rpc.Method},
		})
	}
}

func (s *Server) handleMCPToolCall(c *gin.Context, rpc jsonRPCRequest) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rpc.Params, &params); err != nil || params.Name == "" {
		c.JSON(http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      rpc.ID,
			Error:   &jsonRPCError{Code: -32602, Message: "invalid tools/call params"},
		})
		return
	}

	switch params.Name {
	case "moonchan_consult":
		var args struct {
			Prompt    string `json:"prompt"`
			System    string `json:"system"`
			TID       uint64 `json:"tid"`
			Model     string `json:"model"`
			JSONMode  *bool  `json:"json_mode"`
			Endpoint  string `json:"endpoint"`
			Token     string `json:"token"`
			MaxTokens int    `json:"max_tokens"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil {
			writeMCPToolError(c, rpc.ID, "invalid arguments for moonchan_consult")
			return
		}
		jsonMode := true
		if args.JSONMode != nil {
			jsonMode = *args.JSONMode
		}
		endpoint := strings.TrimSpace(args.Endpoint)
		if endpoint == "" {
			endpoint = strings.TrimSpace(c.GetHeader("X-OAI-Endpoint"))
		}
		token := strings.TrimSpace(args.Token)
		if token == "" {
			token = strings.TrimSpace(c.GetHeader("X-Upstream-Token"))
		}
		quotaKey := "ip:" + c.ClientIP()
		if uid, ok := s.authenticateRequest(c); ok {
			quotaKey = "uid:" + uid
		}
		res, _, _, err := s.runConsult(c.Request.Context(), ConsultRequest{
			Prompt:     args.Prompt,
			System:     args.System,
			TID:        args.TID,
			Model:      args.Model,
			JSONMode:   jsonMode,
			Endpoint:   endpoint,
			Token:      token,
			MaxTokens:  args.MaxTokens,
			QuotaIdent: quotaKey,
		})
		if err != nil {
			writeMCPToolError(c, rpc.ID, err.Error())
			return
		}
		writeMCPToolJSON(c, rpc.ID, res)

	case "moonchan_list_board":
		var args struct {
			BID            uint64 `json:"bid"`
			Page           int    `json:"page"`
			PageSize       int    `json:"page_size"`
			PreviewReplies int    `json:"preview_replies"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil || args.BID == 0 {
			writeMCPToolError(c, rpc.ID, "bid must be a positive integer")
			return
		}
		if args.Page < 1 {
			args.Page = 1
		}
		if args.PageSize < 1 {
			args.PageSize = DefaultBoardPageSize
		} else if args.PageSize > MaxBoardPageSize {
			args.PageSize = MaxBoardPageSize
		}
		if args.PreviewReplies < 0 {
			args.PreviewReplies = DefaultPreviewReplies
		} else if args.PreviewReplies > MaxPreviewReplies {
			args.PreviewReplies = MaxPreviewReplies
		}
		threads, hasMore, err := s.listBoardThreads(c.Request.Context(), args.BID, args.Page, args.PageSize, args.PreviewReplies)
		if err != nil {
			writeMCPToolError(c, rpc.ID, err.Error())
			return
		}
		writeMCPToolJSON(c, rpc.ID, map[string]any{
			"threads":  threads,
			"page":     args.Page,
			"page_size": args.PageSize,
			"has_more": hasMore,
		})

	case "moonchan_get_thread":
		var args struct {
			TID      uint64 `json:"tid"`
			Page     int    `json:"page"`
			PageSize int    `json:"page_size"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil || args.TID == 0 {
			writeMCPToolError(c, rpc.ID, "tid must be a positive integer")
			return
		}
		if args.Page < 1 {
			args.Page = 1
		}
		if args.PageSize < 1 {
			args.PageSize = DefaultReplyPageSize
		} else if args.PageSize > MaxReplyPageSize {
			args.PageSize = MaxReplyPageSize
		}
		thread, hasMore, err := s.getThreadWithReplies(c.Request.Context(), args.TID, args.Page, args.PageSize)
		if err != nil {
			writeMCPToolError(c, rpc.ID, err.Error())
			return
		}
		writeMCPToolJSON(c, rpc.ID, map[string]any{
			"thread":   thread,
			"page":     args.Page,
			"page_size": args.PageSize,
			"has_more": hasMore,
		})

	case "moonchan_search_threads":
		var args struct {
			Query string `json:"query"`
			BID   uint64 `json:"bid"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil || strings.TrimSpace(args.Query) == "" {
			writeMCPToolError(c, rpc.ID, "query is required")
			return
		}
		if args.Limit < 1 {
			args.Limit = 20
		} else if args.Limit > 50 {
			args.Limit = 50
		}
		threads, err := s.searchThreads(c.Request.Context(), strings.TrimSpace(args.Query), args.BID, args.Limit)
		if err != nil {
			writeMCPToolError(c, rpc.ID, err.Error())
			return
		}
		writeMCPToolJSON(c, rpc.ID, map[string]any{"threads": threads})

	case "moonchan_get_reactions":
		var args struct {
			TID uint64 `json:"tid"`
		}
		if err := json.Unmarshal(params.Arguments, &args); err != nil || args.TID == 0 {
			writeMCPToolError(c, rpc.ID, "tid must be a positive integer")
			return
		}
		items, err := s.getReactions(c.Request.Context(), args.TID)
		if err != nil {
			writeMCPToolError(c, rpc.ID, err.Error())
			return
		}
		writeMCPToolJSON(c, rpc.ID, map[string]any{"tid": args.TID, "reactions": items})

	default:
		c.JSON(http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      rpc.ID,
			Error:   &jsonRPCError{Code: -32602, Message: "unknown tool: " + params.Name},
		})
	}
}

func writeMCPToolJSON(c *gin.Context, id any, payload any) {
	raw, _ := json.Marshal(payload)
	c.JSON(http.StatusOK, jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": string(raw)},
			},
			"structuredContent": payload,
			"isError":           false,
		},
	})
}

func writeMCPToolError(c *gin.Context, id any, msg string) {
	c.JSON(http.StatusOK, jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": msg},
			},
			"isError": true,
		},
	})
}
