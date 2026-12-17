package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/config"
)

// GeminiProvider calls Google Gemini's native generateContent / streamGenerateContent API.
type GeminiProvider struct {
	client      *http.Client
	baseURL     string
	apiKey      string
	model       string
	temperature float64
	maxTokens   int
	timeout     time.Duration
}

// NewGeminiProvider creates a native Google Gemini LLM adapter.
func NewGeminiProvider(httpClient *http.Client, cfg config.LLMProviderConfig) *GeminiProvider {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://generativelanguage.googleapis.com"
	}
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &GeminiProvider{
		client:      httpClient,
		baseURL:     baseURL,
		apiKey:      cfg.APIKey,
		model:       cfg.Model,
		temperature: cfg.Temperature,
		maxTokens:   cfg.MaxTokens,
		timeout:     cfg.Timeout,
	}
}

func (p *GeminiProvider) Name() string {
	return "gemini:" + p.model
}

type geminiPart struct {
	Text             string              `json:"text,omitempty"`
	FunctionCall     *geminiFunctionCall `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResp `json:"functionResponse,omitempty"`
}

type geminiFunctionCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type geminiFunctionResp struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

func (p *GeminiProvider) buildBody(req ChatRequest) ([]byte, string, error) {
	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = p.model
	}
	if modelName == "" {
		return nil, "", fmt.Errorf("LLM_MODEL is not configured for Gemini")
	}

	var sysParts []geminiPart
	var contents []geminiContent
	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			if m.Content != "" {
				sysParts = append(sysParts, geminiPart{Text: m.Content})
			}
		case RoleUser:
			contents = append(contents, geminiContent{
				Role:  "user",
				Parts: []geminiPart{{Text: m.Content}},
			})
		case RoleAssistant:
			var parts []geminiPart
			if m.Content != "" {
				parts = append(parts, geminiPart{Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				args := tc.Arguments
				if len(args) == 0 {
					args = json.RawMessage(`{}`)
				}
				parts = append(parts, geminiPart{
					FunctionCall: &geminiFunctionCall{Name: tc.Name, Args: args},
				})
			}
			if len(parts) > 0 {
				contents = append(contents, geminiContent{Role: "model", Parts: parts})
			}
		case RoleTool:
			name := m.ToolName
			if name == "" {
				name = "tool"
			}
			contents = append(contents, geminiContent{
				Role: "user",
				Parts: []geminiPart{{
					FunctionResponse: &geminiFunctionResp{
						Name:     name,
						Response: map[string]any{"result": m.Content},
					},
				}},
			})
		}
	}

	body := map[string]any{
		"contents": contents,
	}
	if len(sysParts) > 0 {
		body["systemInstruction"] = map[string]any{"parts": sysParts}
	}
	if len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			d := map[string]any{
				"name":        t.Name,
				"description": t.Description,
			}
			if len(t.InputSchema) > 0 {
				d["parameters"] = sanitizeGeminiSchema(t.InputSchema)
			}
			decls = append(decls, d)
		}
		body["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}

	temp := req.Temperature
	if temp <= 0 {
		temp = p.temperature
	}
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = p.maxTokens
	}
	body["generationConfig"] = map[string]any{
		"temperature":     temp,
		"maxOutputTokens": maxTok,
	}

	raw, err := json.Marshal(body)
	return raw, modelName, err
}

func sanitizeGeminiSchema(raw json.RawMessage) any {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return map[string]any{"type": "object"}
	}
	cleanSchemaNode(v)
	return v
}

func cleanSchemaNode(v any) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	delete(m, "$schema")
	delete(m, "additionalProperties")
	for _, child := range m {
		switch typed := child.(type) {
		case map[string]any:
			cleanSchemaNode(typed)
		case []any:
			for _, elem := range typed {
				cleanSchemaNode(elem)
			}
		}
	}
}

type geminiResponse struct {
	Candidates []struct {
		FinishReason string        `json:"finishReason"`
		Content      geminiContent `json:"content"`
	} `json:"candidates"`
	UsageMetadata struct {
		PromptTokenCount     int `json:"promptTokenCount"`
		CandidatesTokenCount int `json:"candidatesTokenCount"`
		TotalTokenCount      int `json:"totalTokenCount"`
	} `json:"usageMetadata"`
}

func (p *GeminiProvider) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	payload, modelName, err := p.buildBody(req)
	if err != nil {
		return ChatResponse{}, err
	}
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent?key=%s",
		p.baseURL, url.PathEscape(modelName), url.QueryEscape(p.apiKey))

	timeout := p.timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return ChatResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return ChatResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return ChatResponse{}, fmt.Errorf("llm gemini HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var parsed geminiResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return ChatResponse{}, err
	}
	return parseGeminiCandidate(parsed, modelName), nil
}

func (p *GeminiProvider) ChatStream(ctx context.Context, req ChatRequest, onDelta func(StreamDelta) error) (ChatResponse, error) {
	payload, modelName, err := p.buildBody(req)
	if err != nil {
		return ChatResponse{}, err
	}
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:streamGenerateContent?alt=sse&key=%s",
		p.baseURL, url.PathEscape(modelName), url.QueryEscape(p.apiKey))

	timeout := p.timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return ChatResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return ChatResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return ChatResponse{}, fmt.Errorf("llm gemini stream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var out ChatResponse
	out.Model = modelName
	var textBuf strings.Builder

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
		var chunk geminiResponse
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		partial := parseGeminiCandidate(chunk, modelName)
		if partial.Content != "" {
			textBuf.WriteString(partial.Content)
			if onDelta != nil {
				if err := onDelta(StreamDelta{Text: partial.Content}); err != nil {
					return ChatResponse{}, err
				}
			}
		}
		out.ToolCalls = append(out.ToolCalls, partial.ToolCalls...)
		if partial.FinishReason != "" {
			out.FinishReason = partial.FinishReason
		}
		if partial.Usage.TotalTokens > 0 {
			out.Usage = partial.Usage
		}
	}
	if err := scanner.Err(); err != nil {
		return ChatResponse{}, err
	}
	out.Content = textBuf.String()
	return out, nil
}

func parseGeminiCandidate(parsed geminiResponse, modelName string) ChatResponse {
	out := ChatResponse{
		Model: modelName,
		Usage: Usage{
			PromptTokens:     parsed.UsageMetadata.PromptTokenCount,
			CompletionTokens: parsed.UsageMetadata.CandidatesTokenCount,
			TotalTokens:      parsed.UsageMetadata.TotalTokenCount,
		},
	}
	if len(parsed.Candidates) == 0 {
		return out
	}
	cand := parsed.Candidates[0]
	out.FinishReason = cand.FinishReason
	var text strings.Builder
	for i, part := range cand.Content.Parts {
		if part.Text != "" {
			text.WriteString(part.Text)
		}
		if part.FunctionCall != nil {
			args := part.FunctionCall.Args
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:        fmt.Sprintf("gemini_call_%d", i),
				Name:      part.FunctionCall.Name,
				Arguments: args,
			})
		}
	}
	out.Content = text.String()
	return out
}
