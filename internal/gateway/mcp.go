package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/media"
	"github.com/vilk/robin2api/internal/toolproto"
	"github.com/vilk/robin2api/internal/usage"
)

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

const maxMCPBodyBytes = 4 * 1024 * 1024

// handleMCP 处理 JSON-RPC 2.0 协议的 MCP 工具调用请求。
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	keyRec, ok := s.authenticateBearer(r)
	if !ok || keyRec.IsReadOnly() {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "ROBIN_APIKEY_INVALID", "missing or invalid API key")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBodyBytes+1))
	if err != nil {
		writeMCPError(w, nil, -32700, "failed to read body")
		return
	}
	if len(body) > maxMCPBodyBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
			"jsonrpc": "2.0",
			"id":      nil,
			"error": map[string]any{
				"code":    -32600,
				"message": "request body exceeds 4 MiB limit",
			},
		})
		return
	}
	var req jsonRPCRequest
	if err := json.Unmarshal(body, &req); err != nil || req.JSONRPC != "2.0" {
		writeMCPError(w, nil, -32600, "invalid JSON-RPC 2.0 request")
		return
	}

	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		protoVer := "2025-06-18"
		switch params.ProtocolVersion {
		case "2025-06-18", "2025-03-26", "2024-11-05":
			protoVer = params.ProtocolVersion
		}
		writeMCPResult(w, req.ID, map[string]any{
			"protocolVersion": protoVer,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    "robin2api-mcp",
				"version": Version,
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "ping":
		writeMCPResult(w, req.ID, map[string]any{})
	case "tools/list":
		writeMCPResult(w, req.ID, map[string]any{
			"tools": s.mcpToolDefinitions(),
		})
	case "tools/call":
		s.handleMCPToolCall(w, r, keyRec.ID, req)
	default:
		writeMCPError(w, req.ID, -32601, "method not found: "+req.Method)
	}
}

func (s *Server) mcpToolDefinitions() []map[string]any {
	catalog := s.Engine.ActiveCatalog()
	modelIDs := make([]string, 0, len(catalog))
	for _, m := range catalog {
		modelIDs = append(modelIDs, m.ID)
	}
	return []map[string]any{
		{
			"name":        "robin_ask",
			"description": "向 Robin2API 发起多轮推理、代码分析或图文多模态问答。",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"message"},
				"properties": map[string]any{
					"message":     map[string]any{"type": "string", "description": "用户输入文本。"},
					"instruction": map[string]any{"type": "string", "description": "可选系统指令。"},
					"model":       map[string]any{"type": "string", "enum": modelIDs},
					"effort": map[string]any{
						"description": "思考强度：0..2 或 off/low/medium/high。",
					},
					"attachments": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"url": map[string]any{"type": "string"},
							},
						},
					},
				},
			},
		},
		{
			"name":        "robin_search",
			"description": "通过 Robin2API 原生联网检索能力执行实时搜索问答。",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"keyword"},
				"properties": map[string]any{
					"keyword":     map[string]any{"type": "string", "description": "检索问题或关键词。"},
					"instruction": map[string]any{"type": "string", "description": "可选系统指令。"},
				},
			},
		},
		{
			"name":        "robin_status",
			"description": "查看 Robin2API 账号池状态、订阅等级、排队指标与缓存统计。",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{},
			},
		},
	}
}

func (s *Server) handleMCPToolCall(w http.ResponseWriter, r *http.Request, ownerID string, req jsonRPCRequest) {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeMCPError(w, req.ID, -32602, "invalid tools/call params")
		return
	}

	switch params.Name {
	case "robin_status":
		accounts := s.Engine.Store.PublicAccounts()
		enabledCount := 0
		tierCounts := make(map[string]int)
		for _, acc := range accounts {
			if acc.Enabled {
				enabledCount++
				tier := acc.Subscription.ConfirmedTier()
				if tier == "" {
					tier = "unknown"
				}
				tierCounts[tier]++
			}
		}
		summary, _ := json.MarshalIndent(map[string]any{
			"accounts_total":   len(accounts),
			"accounts_enabled": enabledCount,
			"tiers":            tierCounts,
			"queue":            s.Engine.Queue.Snapshot(),
			"prefix_cache":     s.Engine.PrefixCache.Snapshot(s.Engine.Store.Settings().PrefixCacheEnabled),
		}, "", "  ")
		writeMCPToolText(w, req.ID, string(summary), false)
		return

	case "robin_ask":
		message, _ := params.Arguments["message"].(string)
		if strings.TrimSpace(message) == "" {
			writeMCPToolText(w, req.ID, "Error: `message` must be a non-empty string", true)
			return
		}
		instruction, _ := params.Arguments["instruction"].(string)
		modelStr, _ := params.Arguments["model"].(string)
		if modelStr == "" {
			modelStr = "gemini-neon"
		}
		spec, suffixEffort, validModel, disabledModel := s.resolveRequestedModel(modelStr)
		if disabledModel {
			writeMCPToolText(w, req.ID, "Error: model is disabled in gateway rules: "+modelStr, true)
			return
		}
		if !validModel {
			writeMCPToolText(w, req.ID, "Error: unsupported model: "+modelStr, true)
			return
		}
		if eligErr := s.Engine.CheckModelEligibility(spec.ID); eligErr != nil {
			writeMCPToolText(w, req.ID, "Error: "+eligErr.Error(), true)
			return
		}
		var explicitThink *int
		reqEffort := ""
		if rawT, ok := params.Arguments["effort"]; ok {
			switch tv := rawT.(type) {
			case float64:
				iv := int(tv)
				explicitThink = &iv
			case string:
				reqEffort = tv
			}
		}
		thinkLvl, err := s.resolveEffectiveThinking(spec, suffixEffort, explicitThink, reqEffort)
		if err != nil {
			writeMCPToolText(w, req.ID, "Error: "+err.Error(), true)
			return
		}
		var imgs []*media.ImageInput
		maxImages := s.Engine.Store.Settings().MaxRequestImages
		if maxImages == 0 {
			maxImages = media.MaxImagesHardLimit
		}
		if rawImgs, ok := params.Arguments["attachments"].([]any); ok {
			for _, item := range rawImgs {
				if im, ok := item.(map[string]any); ok {
					if u, _ := im["url"].(string); u != "" {
						if len(imgs) >= maxImages {
							writeMCPToolText(w, req.ID, "Error: image count exceeds context window budget", true)
							return
						}
						parsed, err := media.ParseImageReference(u)
						if err != nil {
							writeMCPToolText(w, req.ID, "Error: "+err.Error(), true)
							return
						}
						imgs = append(imgs, parsed)
					}
				}
			}
		}
		msgs := []cache.ChatMessage{}
		if strings.TrimSpace(instruction) != "" {
			msgs = append(msgs, cache.ChatMessage{Role: "system", Content: instruction})
		}
		msgs = append(msgs, cache.ChatMessage{Role: "user", Content: message})
		pol, _ := toolproto.CompilePolicy(nil, "none")
		sysPrompt, fullPrompt, err := assembleTurnPrompt(msgs, pol, nil)
		if err != nil {
			writeMCPToolText(w, req.ID, "Error: "+err.Error(), true)
			return
		}
		usageStarted := s.nowFunc()
		usageLogicalID := newLogicalRequestID()
		turnReq := engine.TurnRequest{
			OwnerID:                ownerID,
			Partition:              "mcp",
			Model:                  spec.ID,
			ThinkingLevel:          thinkLvl,
			Messages:               msgs,
			SystemPrompt:           sysPrompt,
			FullPrompt:             fullPrompt,
			Images:                 imgs,
			Policy:                 pol,
			MarkGenerating:         s.markGenerating,
			OnConversationObserved: s.conversationObserver(),
		}
		res, err := s.Engine.ExecuteTurn(r.Context(), turnReq)
		if err != nil {
			writeMCPToolText(w, req.ID, "Error: "+err.Error(), true)
			return
		}
		s.recordTurnUsage("mcp", res)
		s.recordTurnUsageV2(usage.OperationMCPAsk, turnReq, res, usageStarted, usageLogicalID)
		writeMCPToolText(w, req.ID, res.Text, false)

	case "robin_search":
		keyword, _ := params.Arguments["keyword"].(string)
		if strings.TrimSpace(keyword) == "" {
			writeMCPToolText(w, req.ID, "Error: `keyword` is required", true)
			return
		}
		instruction, _ := params.Arguments["instruction"].(string)
		msgs := []cache.ChatMessage{}
		if strings.TrimSpace(instruction) != "" {
			msgs = append(msgs, cache.ChatMessage{Role: "system", Content: instruction})
		}
		msgs = append(msgs, cache.ChatMessage{Role: "user", Content: keyword})
		pol, _ := toolproto.CompilePolicy(nil, "none")
		sysPrompt, fullPrompt, err := assembleTurnPrompt(msgs, pol, nil)
		if err != nil {
			writeMCPToolText(w, req.ID, "Error: "+err.Error(), true)
			return
		}
		searchSpec, searchSuffix, validSearchModel, disabledSearchModel := s.resolveRequestedModel("gemini-neon")
		if disabledSearchModel {
			writeMCPToolText(w, req.ID, "Error: model is disabled in gateway rules: gemini-neon", true)
			return
		}
		if !validSearchModel {
			writeMCPToolText(w, req.ID, "Error: unsupported model: gemini-neon", true)
			return
		}
		if eligErr := s.Engine.CheckModelEligibility(searchSpec.ID); eligErr != nil {
			writeMCPToolText(w, req.ID, "Error: "+eligErr.Error(), true)
			return
		}
		searchThink, _ := s.resolveEffectiveThinking(searchSpec, searchSuffix, nil, "")
		usageStarted := s.nowFunc()
		usageLogicalID := newLogicalRequestID()
		turnReq := engine.TurnRequest{
			OwnerID:                ownerID,
			Partition:              "mcp",
			Model:                  searchSpec.ID,
			ThinkingLevel:          searchThink,
			Messages:               msgs,
			SystemPrompt:           sysPrompt,
			FullPrompt:             fullPrompt,
			Policy:                 pol,
			NativeSearch:           true,
			MarkGenerating:         s.markGenerating,
			OnConversationObserved: s.conversationObserver(),
		}
		res, err := s.Engine.ExecuteTurn(r.Context(), turnReq)
		if err != nil {
			writeMCPToolText(w, req.ID, "Error: "+err.Error(), true)
			return
		}
		s.recordTurnUsage("mcp", res)
		s.recordTurnUsageV2(usage.OperationMCPSearch, turnReq, res, usageStarted, usageLogicalID)
		writeMCPToolText(w, req.ID, res.Text, false)

	default:
		writeMCPError(w, req.ID, -32602, "unknown tool: "+params.Name)
	}
}

func writeMCPResult(w http.ResponseWriter, id any, result any) {
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func writeMCPToolText(w http.ResponseWriter, id any, text string, isError bool) {
	writeMCPResult(w, id, map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": text},
		},
		"isError": isError,
	})
}

func writeMCPError(w http.ResponseWriter, id any, code int, msg string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
}
