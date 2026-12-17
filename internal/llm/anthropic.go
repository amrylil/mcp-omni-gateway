package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/config"
)

// AnthropicProvider calls Anthropic's Messages API (/v1/messages) with tool use & SSE streaming.
type AnthropicProvider struct {
	client      *http.Client
	baseURL     string
	apiKey      string
	model       string
	temperature float64
	maxTokens   int
	timeout     time.Duration
}

// NewAnthropicProvider creates a native Anthropic Claude LLM adapter.
func NewAnthropicProvider(httpClient *http.Client, cfg config.LLMProviderConfig) *AnthropicProvider {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &AnthropicProvider{
		client:      httpClient,
		baseURL:     baseURL,
		apiKey:      cfg.APIKey,
		model:       cfg.Model,
		temperature: cfg.Temperature,
		maxTokens:   cfg.MaxTokens,
		timeout:     cfg.Timeout,
	}
}

func (p *AnthropicProvider) Name() string {
	return "anthropic:" + p.model
}

func (p *AnthropicProvider) buildBody(req ChatRequest, stream bool) ([]byte, string, error) {
	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = p.model
	}
	if modelName == "" {
		return nil, "", fmt.Errorf("LLM_MODEL is not configured for Anthropic")
	}

	var sysLines []string
	var msgs []map[string]any
	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			if m.Content != "" {
				sysLines = append(sysLines, m.Content)
			}
		case RoleUser:
			msgs = append(msgs, map[string]any{
				"role":    "user",
				"content": m.Content,
			})
		case RoleAssistant:
			var blocks []map[string]any
			if m.Content != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				var inputObj any = map[string]any{}
				if len(tc.Arguments) > 0 {
					_ = json.Unmarshal(tc.Arguments, &inputObj)
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Name,
					"input": inputObj,
				})
			}
			if len(blocks) > 0 {
				msgs = append(msgs, map[string]any{"role": "assistant", "content": blocks})
			}
		case RoleTool:
			msgs = append(msgs, map[string]any{
				"role": "user",
				"content": []map[string]any{{
					"type":        "tool_result",
					"tool_use_id": m.ToolCallID,
					"content":     m.Content,
				}},
			})
		}
	}

	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = p.maxTokens
	}
	if maxTok <= 0 {
		maxTok = 2048
	}
	temp := req.Temperature
	if temp <= 0 {
		temp = p.temperature
	}

	body := map[string]any{
		"model":       modelName,
		"max_tokens":  maxTok,
		"temperature": temp,
		"messages":    msgs,
		"stream":      stream,
	}
	if len(sysLines) > 0 {
		body["system"] = strings.Join(sysLines, "\n\n")
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": json.RawMessage(schema),
			})
		}
		body["tools"] = tools
	}

	raw, err := json.Marshal(body)
	return raw, modelName, err
}

func (p *AnthropicProvider) doHTTP(ctx context.Context, payload []byte) (*http.Response, context.CancelFunc, error) {
	timeout := p.timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(payload))
	if err != nil {
		cancel()
		return nil, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", p.apiKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")

	resp, err := p.client.Do(httpReq)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		cancel()
		return nil, nil, fmt.Errorf("llm anthropic HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	return resp, cancel, nil
}

func (p *AnthropicProvider) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	payload, modelName, err := p.buildBody(req, false)
	if err != nil {
		return ChatResponse{}, err
	}
	resp, cancel, err := p.doHTTP(ctx, payload)
	if err != nil {
		return ChatResponse{}, err
	}
	defer cancel()
	defer resp.Body.Close()

	var parsed struct {
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return ChatResponse{}, err
	}

	out := ChatResponse{
		Model:        parsed.Model,
		FinishReason: parsed.StopReason,
		Usage: Usage{
			PromptTokens:     parsed.Usage.InputTokens,
			CompletionTokens: parsed.Usage.OutputTokens,
			TotalTokens:      parsed.Usage.InputTokens + parsed.Usage.OutputTokens,
		},
	}
	if out.Model == "" {
		out.Model = modelName
	}
	var text strings.Builder
	for _, blk := range parsed.Content {
		switch blk.Type {
		case "text":
			text.WriteString(blk.Text)
		case "tool_use":
			args := blk.Input
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:        blk.ID,
				Name:      blk.Name,
				Arguments: args,
			})
		}
	}
	out.Content = text.String()
	return out, nil
}

func (p *AnthropicProvider) ChatStream(ctx context.Context, req ChatRequest, onDelta func(StreamDelta) error) (ChatResponse, error) {
	payload, modelName, err := p.buildBody(req, true)
	if err != nil {
		return ChatResponse{}, err
	}
	resp, cancel, err := p.doHTTP(ctx, payload)
	if err != nil {
		return ChatResponse{}, err
	}
	defer cancel()
	defer resp.Body.Close()

	var out ChatResponse
	out.Model = modelName
	var textBuf strings.Builder

	type activeTool struct {
		id   string
		name string
		args strings.Builder
	}
	var currentTool *activeTool

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		var evt struct {
			Type         string `json:"type"`
			ContentBlock *struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &evt); err != nil {
			continue
		}
		switch evt.Type {
		case "content_block_start":
			if evt.ContentBlock != nil && evt.ContentBlock.Type == "tool_use" {
				currentTool = &activeTool{id: evt.ContentBlock.ID, name: evt.ContentBlock.Name}
			}
		case "content_block_delta":
			if evt.Delta == nil {
				continue
			}
			if evt.Delta.Type == "text_delta" && evt.Delta.Text != "" {
				textBuf.WriteString(evt.Delta.Text)
				if onDelta != nil {
					if err := onDelta(StreamDelta{Text: evt.Delta.Text}); err != nil {
						return ChatResponse{}, err
					}
				}
			}
			if evt.Delta.Type == "input_json_delta" && currentTool != nil {
				currentTool.args.WriteString(evt.Delta.PartialJSON)
			}
		case "content_block_stop":
			if currentTool != nil {
				args := strings.TrimSpace(currentTool.args.String())
				if args == "" {
					args = "{}"
				}
				out.ToolCalls = append(out.ToolCalls, ToolCall{
					ID:        currentTool.id,
					Name:      currentTool.name,
					Arguments: json.RawMessage(args),
				})
				currentTool = nil
			}
		case "message_delta":
			if evt.Delta != nil && evt.Delta.StopReason != "" {
				out.FinishReason = evt.Delta.StopReason
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return ChatResponse{}, err
	}
	out.Content = textBuf.String()
	return out, nil
}
