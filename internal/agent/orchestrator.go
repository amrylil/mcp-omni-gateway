package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/llm"
	"github.com/amrylil/mcp-omni-gateway/internal/session"
	"github.com/amrylil/mcp-omni-gateway/internal/tools"
)

// EventType enumerates lifecycle events emitted during orchestration.
type EventType string

const (
	EventStatus EventType = "status"
	EventDelta  EventType = "delta"
	EventDone   EventType = "done"
	EventError  EventType = "error"
)

// Event represents an incremental orchestrator update sent to channel adapters.
type Event struct {
	Type       EventType `json:"type"`
	Step       string    `json:"step,omitempty"`
	Tool       string    `json:"tool,omitempty"`
	Text       string    `json:"text,omitempty"`
	Message    string    `json:"message,omitempty"`
	NotifyUser bool      `json:"notify_user,omitempty"`
}

// RunInput describes a single user turn entering the orchestrator from any channel.
type RunInput struct {
	SessionID   string
	SenderPhone string
	Channel     string // "web" | "whatsapp"
	Message     string
	Model       string // optional custom model override
	RequestID   string
	OnStatus    func(Event) // optional non-streaming status hook (e.g. WhatsApp progress alerts)
}

// RunResult is the final output produced by the orchestrator.
type RunResult struct {
	SessionID string            `json:"session_id"`
	Reply     string            `json:"reply"`
	Model     string            `json:"model,omitempty"`
	ToolsUsed []string          `json:"tools_used,omitempty"`
	Media     []MediaAttachment `json:"media,omitempty"`
	Usage     llm.Usage         `json:"usage,omitempty"`
}

// Orchestrator coordinates session history, pluggable LLM providers, PostgreSQL RAG, and dynamic MCP tools.
type Orchestrator struct {
	provider     llm.Provider
	router       *ToolRouter
	sessions     *session.Manager
	registry     *tools.Registry
	promptSpec   PromptSpec
	ragEnabled   bool
	maxSteps     int
	supportPhone string
	logger       *slog.Logger
}

// NewOrchestrator creates an Orchestrator.
func NewOrchestrator(provider llm.Provider, router *ToolRouter, sessions *session.Manager, ragEnabled bool, maxSteps int, logger *slog.Logger) *Orchestrator {
	if maxSteps <= 0 || maxSteps > 12 {
		maxSteps = 6
	}
	return &Orchestrator{
		provider:   provider,
		router:     router,
		sessions:   sessions,
		promptSpec: DefaultPromptSpec(),
		ragEnabled: ragEnabled,
		maxSteps:   maxSteps,
		logger:     logger,
	}
}

// WithSupportPhone sets the official WhatsApp escalation number exposed in web prompts.
func (o *Orchestrator) WithSupportPhone(phone string) *Orchestrator {
	if o == nil {
		return nil
	}
	o.supportPhone = strings.TrimSpace(phone)
	return o
}

// WithPromptSpec configures the assistant persona and greeting prompt loaded from agent.yaml.
func (o *Orchestrator) WithPromptSpec(spec PromptSpec) *Orchestrator {
	if o == nil {
		return nil
	}
	o.promptSpec = spec
	return o
}

// WithToolRegistry attaches the declarative tool registry so progress messages are resolved dynamically.
func (o *Orchestrator) WithToolRegistry(reg *tools.Registry) *Orchestrator {
	if o == nil {
		return nil
	}
	o.registry = reg
	return o
}

// IsReady reports whether an LLM provider has been configured.
func (o *Orchestrator) IsReady() bool {
	return o != nil && o.provider != nil
}

// Run executes the multi-step tool-calling loop, streaming deltas if onEvent != nil.
func (o *Orchestrator) Run(ctx context.Context, in RunInput, onEvent func(Event) error) (*RunResult, error) {
	if !o.IsReady() {
		return nil, errors.New("LLM provider is not configured (set LLM_PROVIDER, LLM_MODEL, and LLM_API_KEY)")
	}
	userMsg := strings.TrimSpace(in.Message)
	if userMsg == "" {
		return nil, errors.New("message must not be empty")
	}

	emit := func(e Event) error {
		if e.Type == EventStatus && in.OnStatus != nil {
			in.OnStatus(e)
		}
		if onEvent != nil {
			return onEvent(e)
		}
		return nil
	}

	var toolDefs []llm.ToolDef
	if o.router != nil {
		if t, err := o.router.ListTools(ctx); err == nil {
			toolDefs = t
		} else if o.logger != nil {
			o.logger.Warn("agent_list_tools_failed", "error", err)
		}
	}

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: BuildSystemPrompt(o.promptSpec, in.Channel, o.ragEnabled, o.supportPhone)},
	}

	if o.sessions != nil && in.SessionID != "" {
		if history, err := o.sessions.GetHistory(ctx, in.SessionID); err == nil {
			for _, turn := range history {
				messages = append(messages, llm.Message{
					Role:    turn.Role,
					Content: turn.Content,
				})
			}
		}
	}
	messages = append(messages, llm.Message{Role: llm.RoleUser, Content: userMsg})

	var (
		finalReply  string
		modelUsed   string
		toolsUsed   []string
		attachments []MediaAttachment
		totalUsage  llm.Usage
	)

	for step := 1; step <= o.maxSteps; step++ {
		if err := emit(Event{Type: EventStatus, Step: "thinking", Message: "Processing request..."}); err != nil {
			return nil, err
		}

		req := llm.ChatRequest{
			Messages: messages,
			Tools:    toolDefs,
			Model:    in.Model,
		}

		var (
			resp llm.ChatResponse
			err  error
		)
		if onEvent != nil {
			resp, err = o.provider.ChatStream(ctx, req, func(d llm.StreamDelta) error {
				if d.Text != "" {
					return emit(Event{Type: EventDelta, Text: d.Text})
				}
				return nil
			})
		} else {
			resp, err = o.provider.Chat(ctx, req)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to invoke LLM (%s): %w", o.provider.Name(), err)
		}

		if resp.Model != "" {
			modelUsed = resp.Model
		}
		totalUsage.PromptTokens += resp.Usage.PromptTokens
		totalUsage.CompletionTokens += resp.Usage.CompletionTokens
		totalUsage.TotalTokens += resp.Usage.TotalTokens

		if len(resp.ToolCalls) == 0 {
			finalReply = strings.TrimSpace(resp.Content)
			break
		}

		messages = append(messages, llm.Message{
			Role:      llm.RoleAssistant,
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})

		for _, tc := range resp.ToolCalls {
			toolsUsed = append(toolsUsed, tc.Name)
			statusMsg, notifyUser := o.toolStatusMessage(tc.Name, tc.Arguments)
			if err := emit(Event{
				Type:       EventStatus,
				Step:       "calling_tool",
				Tool:       tc.Name,
				Message:    statusMsg,
				NotifyUser: notifyUser,
			}); err != nil {
				return nil, err
			}

			var toolOutput string
			if o.router == nil {
				toolOutput = "Tool router is not available."
			} else {
				out, callErr := o.router.CallTool(ctx, in.SenderPhone, in.RequestID, tc.Name, tc.Arguments)
				if callErr != nil {
					toolOutput = fmt.Sprintf("Error invoking tool %s: %v", tc.Name, callErr)
				} else {
					var media *MediaAttachment
					media, toolOutput = extractQRFromToolOutput(out)
					if media != nil {
						attachments = append(attachments, *media)
					}
				}
			}

			messages = append(messages, llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Content:    toolOutput,
			})
		}

		if step == o.maxSteps {
			finalReply = "Sorry, your request required too many processing steps. Please refine your question."
		}
	}

	if o.sessions != nil && in.SessionID != "" && finalReply != "" {
		now := time.Now()
		_ = o.sessions.Append(ctx, in.SessionID,
			session.Turn{Role: llm.RoleUser, Content: userMsg, CreatedAt: now},
			session.Turn{Role: llm.RoleAssistant, Content: finalReply, CreatedAt: time.Now()},
		)
	}

	return &RunResult{
		SessionID: in.SessionID,
		Reply:     finalReply,
		Model:     modelUsed,
		ToolsUsed: toolsUsed,
		Media:     attachments,
		Usage:     totalUsage,
	}, nil
}

func (o *Orchestrator) toolStatusMessage(toolName string, rawArgs json.RawMessage) (string, bool) {
	if o.registry != nil {
		if msg, ok := o.registry.ProgressMessageFor(toolName, rawArgs); ok {
			return msg, true
		}
	}
	return fmt.Sprintf("Running %s...", toolName), false
}
