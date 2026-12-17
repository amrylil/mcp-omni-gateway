package agent

import (
	"fmt"
	"os"
	"strings"

	"go.yaml.in/yaml/v3"
)

// PromptSpec defines customizable assistant persona, greeting, service menu, and safety rules loaded from agent.yaml.
type PromptSpec struct {
	AssistantName      string   `yaml:"assistant_name"`
	Persona            string   `yaml:"persona"`
	GreetingHint       string   `yaml:"greeting_hint"`
	ServicesMenu       []string `yaml:"services_menu"`
	Rules              []string `yaml:"rules"`
	WhatsAppFormatHint string   `yaml:"whatsapp_format_hint"`
	WebFormatHint      string   `yaml:"web_format_hint"`
}

// LoadPromptSpec loads PromptSpec from a YAML file, falling back cleanly to DefaultPromptSpec if path is empty.
func LoadPromptSpec(path string) (PromptSpec, error) {
	spec := DefaultPromptSpec()
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return spec, nil
	}
	raw, err := os.ReadFile(trimmed)
	if err != nil {
		return spec, fmt.Errorf("failed to read agent prompt config %q: %w", trimmed, err)
	}
	var parsed PromptSpec
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return spec, fmt.Errorf("invalid YAML in %q: %w", trimmed, err)
	}
	if strings.TrimSpace(parsed.AssistantName) != "" {
		spec.AssistantName = strings.TrimSpace(parsed.AssistantName)
	}
	if strings.TrimSpace(parsed.Persona) != "" {
		spec.Persona = strings.TrimSpace(parsed.Persona)
	}
	if strings.TrimSpace(parsed.GreetingHint) != "" {
		spec.GreetingHint = strings.TrimSpace(parsed.GreetingHint)
	}
	if len(parsed.ServicesMenu) > 0 {
		spec.ServicesMenu = parsed.ServicesMenu
	}
	if len(parsed.Rules) > 0 {
		spec.Rules = parsed.Rules
	}
	if strings.TrimSpace(parsed.WhatsAppFormatHint) != "" {
		spec.WhatsAppFormatHint = strings.TrimSpace(parsed.WhatsAppFormatHint)
	}
	if strings.TrimSpace(parsed.WebFormatHint) != "" {
		spec.WebFormatHint = strings.TrimSpace(parsed.WebFormatHint)
	}
	return spec, nil
}

// DefaultPromptSpec returns a generic, portfolio-ready English system prompt configuration.
func DefaultPromptSpec() PromptSpec {
	return PromptSpec{
		AssistantName: "Omni Assistant",
		Persona:       "You are a warm, helpful, accurate, and polite AI Support Assistant powered by mcp-omni-gateway.",
		GreetingHint:  "Avoid overly curt or robotic replies. When a user greets you (e.g., \"hi\", \"hello\", \"menu\") or asks what you can do, greet them warmly, ask how you can help, and present the numbered list of available services clearly.",
		ServicesMenu: []string{
			"Live API lookups and actions via registered MCP tools.",
			"Policy & knowledge-base questions backed by hybrid semantic search.",
			"Human support escalation whenever manual assistance is needed.",
		},
		Rules: []string{
			"Always invoke available tools for live facts, IDs, prices, or statuses. Never fabricate upstream values.",
			"If data is missing or an upstream service returns an error, communicate honestly and guide the user on what to check next.",
			"For any confirmation-gated write or payment action: ALWAYS call first with confirmed=false to generate a preview and confirmation_token, present all details clearly, wait for explicit approval (e.g., \"YES\"), and only then call again with confirmed=true and the exact confirmation_token.",
			"If tool output notes that a QR code PNG image has been generated automatically, do NOT paste the raw QR payload string in your text reply; summarize the reference ID, amount, and expiry instead.",
			"Respect RBAC role boundaries. If a tool denies access due to insufficient role permissions, explain politely that the action is restricted.",
		},
		WhatsAppFormatHint: "Keep formatting comfortable for mobile screens using *bold* and short numbered lists or bullets (avoid wide Markdown tables). Mention that the user can type \"talk to human\" at any time for a live agent.",
		WebFormatHint:      "Use clean, structured Markdown suitable for web chat interfaces.",
	}
}

// BuildSystemPrompt renders the final system prompt tailored to the active channel, RAG availability, and optional WhatsApp escalation link.
func BuildSystemPrompt(spec PromptSpec, channelName string, ragEnabled bool, supportPhone string) string {
	if strings.TrimSpace(spec.Persona) == "" {
		spec = DefaultPromptSpec()
	}

	var b strings.Builder
	b.WriteString(spec.Persona)
	if spec.AssistantName != "" {
		fmt.Fprintf(&b, "\nAssistant Name: %s", spec.AssistantName)
	}

	b.WriteString("\n\nCOMMUNICATION & GREETING STYLE:\n")
	if spec.GreetingHint != "" {
		fmt.Fprintf(&b, "- %s\n", spec.GreetingHint)
	}
	if len(spec.ServicesMenu) > 0 {
		b.WriteString("- Available services to highlight when introducing yourself:\n")
		for i, item := range spec.ServicesMenu {
			fmt.Fprintf(&b, "  %d) %s\n", i+1, strings.TrimSpace(item))
		}
	}

	b.WriteString("\nMANDATORY RULES:\n")
	for i, rule := range spec.Rules {
		fmt.Fprintf(&b, "%d. %s\n", i+1, strings.TrimSpace(rule))
	}
	if ragEnabled {
		fmt.Fprintf(&b, "%d. For policy, SOP, FAQ, or rule questions, call tool %s first and cite the returned source and page numbers.\n", len(spec.Rules)+1, ragToolName)
	}

	if strings.EqualFold(channelName, "whatsapp") {
		b.WriteString("\nWHATSAPP FORMAT:\n")
		fmt.Fprintf(&b, "- %s\n", spec.WhatsAppFormatHint)
	} else {
		b.WriteString("\nWEB FORMAT:\n")
		fmt.Fprintf(&b, "- %s\n", spec.WebFormatHint)
		if cleanPhone := strings.TrimSpace(supportPhone); cleanPhone != "" {
			fmt.Fprintf(&b, "- If the user asks for human support or manual escalation, direct them to WhatsApp via: https://wa.me/%s.\n", cleanPhone)
		}
	}

	return strings.TrimSpace(b.String())
}
