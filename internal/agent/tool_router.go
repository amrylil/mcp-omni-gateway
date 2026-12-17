package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	"github.com/amrylil/mcp-omni-gateway/internal/llm"
	"github.com/amrylil/mcp-omni-gateway/internal/middleware"
	"github.com/amrylil/mcp-omni-gateway/internal/rag"
)

const ragToolName = "rag_search_knowledge_base"

// ToolRouter bridges the Agent Orchestrator to in-process MCP tools and PostgreSQL pgvector RAG search.
type ToolRouter struct {
	inProcessMCP http.Handler // Stateless JSONResponse StreamableHTTPHandler wrapped with ContextExtractor
	ragService   *rag.Service

	mu          sync.RWMutex
	cachedTools []llm.ToolDef
}

// NewToolRouter constructs a ToolRouter backed by in-process MCP + optional pgvector RAG.
func NewToolRouter(inProcessMCP http.Handler, ragSvc *rag.Service) *ToolRouter {
	return &ToolRouter{
		inProcessMCP: inProcessMCP,
		ragService:   ragSvc,
	}
}

// ListTools returns all active tool definitions (MCP tools + internal pgvector RAG tool when enabled).
func (r *ToolRouter) ListTools(ctx context.Context) ([]llm.ToolDef, error) {
	r.mu.RLock()
	if len(r.cachedTools) > 0 {
		out := make([]llm.ToolDef, len(r.cachedTools))
		copy(out, r.cachedTools)
		r.mu.RUnlock()
		return out, nil
	}
	r.mu.RUnlock()

	var defs []llm.ToolDef
	if r.inProcessMCP != nil {
		mcpDefs, err := r.fetchMCPTools(ctx)
		if err != nil {
			return nil, err
		}
		defs = append(defs, mcpDefs...)
	}

	if r.ragService != nil && r.ragService.IsEnabled() {
		defs = append(defs, llm.ToolDef{
			Name:        ragToolName,
			Description: "Search indexed policies, FAQs, guides, and knowledge-base documents from PostgreSQL pgvector.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"query": {"type": "string", "description": "Question or keyword query"},
					"category": {"type": "string", "description": "Optional category filter"},
					"top_k": {"type": "integer", "description": "Optional max results (default 5)"}
				},
				"required": ["query"]
			}`),
		})
	}

	r.mu.Lock()
	r.cachedTools = defs
	r.mu.Unlock()

	out := make([]llm.ToolDef, len(defs))
	copy(out, defs)
	return out, nil
}

// CallTool executes either the internal pgvector RAG tool or an in-process MCP tool with caller identity.
func (r *ToolRouter) CallTool(ctx context.Context, senderPhone, requestID, toolName string, arguments json.RawMessage) (string, error) {
	if toolName == ragToolName {
		if r.ragService == nil || !r.ragService.IsEnabled() {
			return "PostgreSQL RAG service is not configured.", nil
		}
		var in struct {
			Query    string `json:"query"`
			Category string `json:"category"`
			TopK     int    `json:"top_k"`
		}
		if err := json.Unmarshal(arguments, &in); err != nil {
			return "Invalid RAG search query parameters.", nil
		}
		hits, err := r.ragService.Search(ctx, in.Query, in.Category, in.TopK)
		if err != nil {
			return fmt.Sprintf("Failed to search knowledge base: %v", err), nil
		}
		return rag.FormatHits(hits), nil
	}

	if r.inProcessMCP == nil {
		return "", fmt.Errorf("MCP handler is not available")
	}

	args := arguments
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}

	rpcBody, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": json.RawMessage(args),
		},
	})
	if err != nil {
		return "", err
	}

	respBody, status, err := r.invokeInProcess(ctx, senderPhone, requestID, rpcBody)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return fmt.Sprintf("Tool %s execution failed (HTTP %d): %s", toolName, status, strings.TrimSpace(string(respBody))), nil
	}

	var rpcResp struct {
		Result *struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return "", fmt.Errorf("failed to decode MCP tool response for %s: %w", toolName, err)
	}
	if rpcResp.Error != nil {
		return fmt.Sprintf("Tool %s returned protocol error: %s", toolName, rpcResp.Error.Message), nil
	}
	if rpcResp.Result == nil {
		return "Tool returned no content.", nil
	}

	var texts []string
	for _, c := range rpcResp.Result.Content {
		if c.Text != "" {
			texts = append(texts, c.Text)
		}
	}
	if len(texts) == 0 {
		return "Tool completed with no output.", nil
	}
	return strings.Join(texts, "\n"), nil
}

func (r *ToolRouter) fetchMCPTools(ctx context.Context) ([]llm.ToolDef, error) {
	rpcBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	respBody, status, err := r.invokeInProcess(ctx, "628000000000", "internal-tools-list", rpcBody)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("failed to list MCP tools (HTTP %d): %s", status, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode MCP tools/list: %w", err)
	}

	defs := make([]llm.ToolDef, 0, len(parsed.Result.Tools))
	for _, t := range parsed.Result.Tools {
		defs = append(defs, llm.ToolDef{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
		})
	}
	return defs, nil
}

func (r *ToolRouter) invokeInProcess(ctx context.Context, senderPhone, requestID string, body []byte) ([]byte, int, error) {
	phone := strings.TrimSpace(senderPhone)
	if phone == "" {
		phone = "628000000000"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/mcp", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(middleware.HeaderSenderPhone, phone)
	if requestID != "" {
		req.Header.Set(middleware.HeaderRequestID, requestID)
	}

	rec := httptest.NewRecorder()
	r.inProcessMCP.ServeHTTP(rec, req)
	return rec.Body.Bytes(), rec.Code, nil
}
