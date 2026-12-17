package llm

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/amrylil/mcp-omni-gateway/internal/config"
)

// BuildProvider constructs the configured primary Provider (with optional automatic fallback).
// Returns nil if LLM_MODEL is not configured (e.g. MCP-only mode).
func BuildProvider(httpClient *http.Client, cfg config.LLMConfig, logger *slog.Logger) (Provider, error) {
	if cfg.Primary.Model == "" {
		return nil, nil
	}
	primary, err := buildSingle(httpClient, cfg.Primary)
	if err != nil {
		return nil, err
	}
	if cfg.Fallback.Provider != "" && cfg.Fallback.Model != "" {
		fallback, fErr := buildSingle(httpClient, cfg.Fallback)
		if fErr != nil {
			return nil, fmt.Errorf("invalid fallback LLM configuration: %w", fErr)
		}
		return &FallbackProvider{
			primary:  primary,
			fallback: fallback,
			logger:   logger,
		}, nil
	}
	return primary, nil
}

func buildSingle(httpClient *http.Client, cfg config.LLMProviderConfig) (Provider, error) {
	switch cfg.Provider {
	case "", "openai_compat", "openai", "deepseek", "qwen", "groq", "openrouter", "ollama", "vllm":
		return NewOpenAICompatProvider(httpClient, cfg), nil
	case "gemini":
		return NewGeminiProvider(httpClient, cfg), nil
	case "anthropic", "claude":
		return NewAnthropicProvider(httpClient, cfg), nil
	default:
		return nil, fmt.Errorf("unknown LLM_PROVIDER %q (use openai_compat, gemini, or anthropic)", cfg.Provider)
	}
}

// FallbackProvider retries with a secondary Provider if the primary fails before emitting output.
type FallbackProvider struct {
	primary  Provider
	fallback Provider
	logger   *slog.Logger
}

func (f *FallbackProvider) Name() string {
	return f.primary.Name() + " (fallback: " + f.fallback.Name() + ")"
}

func (f *FallbackProvider) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	resp, err := f.primary.Chat(ctx, req)
	if err == nil {
		return resp, nil
	}
	if f.logger != nil {
		f.logger.Warn("llm_primary_failed_using_fallback", "primary", f.primary.Name(), "fallback", f.fallback.Name(), "error", err)
	}
	return f.fallback.Chat(ctx, req)
}

func (f *FallbackProvider) ChatStream(ctx context.Context, req ChatRequest, onDelta func(StreamDelta) error) (ChatResponse, error) {
	emitted := false
	wrapped := func(d StreamDelta) error {
		emitted = true
		if onDelta != nil {
			return onDelta(d)
		}
		return nil
	}
	resp, err := f.primary.ChatStream(ctx, req, wrapped)
	if err == nil || emitted {
		return resp, err
	}
	if f.logger != nil {
		f.logger.Warn("llm_stream_primary_failed_using_fallback", "primary", f.primary.Name(), "fallback", f.fallback.Name(), "error", err)
	}
	return f.fallback.ChatStream(ctx, req, onDelta)
}
