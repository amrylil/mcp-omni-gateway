package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/amrylil/mcp-omni-gateway/internal/security"
)

var envWithDefaultRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// RegistrySpec mirrors the top-level YAML schema for declarative HTTP tools.
type RegistrySpec struct {
	Services map[string]ServiceSpec `yaml:"services"`
	Tools    []ToolSpec             `yaml:"tools"`
}

// ServiceSpec describes a downstream HTTP upstream base URL, timeout, and static headers.
type ServiceSpec struct {
	BaseURL        string            `yaml:"base_url"`
	TimeoutSeconds int               `yaml:"timeout_seconds"`
	Headers        map[string]string `yaml:"headers"`
}

// ParamSpec describes a single tool input parameter and where it binds in HTTP requests.
type ParamSpec struct {
	Type        string   `yaml:"type"`        // string | integer | number | boolean | array
	Description string   `yaml:"description"`
	Required    bool     `yaml:"required"`
	Location    string   `yaml:"location"`    // path | query | body (optional auto-detect)
	Enum        []string `yaml:"enum"`
}

// ToolSpec defines one REST API endpoint exposed as an MCP tool.
type ToolSpec struct {
	Name                 string               `yaml:"name"`
	Description          string               `yaml:"description"`
	Service              string               `yaml:"service"`
	Method               string               `yaml:"method"`
	Path                 string               `yaml:"path"`
	IdempotentRead       bool                 `yaml:"idempotent_read"`
	Write                bool                 `yaml:"write"`
	RequiresConfirmation bool                 `yaml:"requires_confirmation"`
	AllowedRoles         []string             `yaml:"allowed_roles"`
	ProgressMessage      string               `yaml:"progress_message"`
	QRPayloadField       string               `yaml:"qr_payload_field"`
	Headers              map[string]string    `yaml:"headers"`
	Parameters           map[string]ParamSpec `yaml:"parameters"`
}

// Registry stores validated services and dynamic tools loaded from YAML.
type Registry struct {
	Services map[string]ServiceSpec
	Tools    []ToolSpec
	byName   map[string]ToolSpec
}

// LoadRegistry parses YAML file(s) from path (expanding ${VAR:-default}), validates schemas and SSRF policies.
func LoadRegistry(path string, ssrfAllowedHosts []string) (*Registry, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return &Registry{
			Services: map[string]ServiceSpec{},
			byName:   map[string]ToolSpec{},
		}, nil
	}

	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("failed to stat tools config %q: %w", path, err)
	}

	var files []string
	if info.IsDir() {
		entries, readErr := os.ReadDir(path)
		if readErr != nil {
			return nil, fmt.Errorf("failed to read tools dir %q: %w", path, readErr)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(e.Name()))
			if ext == ".yaml" || ext == ".yml" {
				files = append(files, filepath.Join(path, e.Name()))
			}
		}
		sort.Strings(files)
	} else {
		files = []string{path}
	}

	reg := &Registry{
		Services: make(map[string]ServiceSpec),
		byName:   make(map[string]ToolSpec),
	}

	for _, f := range files {
		raw, readErr := os.ReadFile(f)
		if readErr != nil {
			return nil, fmt.Errorf("failed to read %q: %w", f, readErr)
		}
		expanded := expandEnvWithDefaults(string(raw))
		var spec RegistrySpec
		if unmarshalErr := yaml.Unmarshal([]byte(expanded), &spec); unmarshalErr != nil {
			return nil, fmt.Errorf("invalid YAML in %q: %w", f, unmarshalErr)
		}
		for name, svc := range spec.Services {
			svc.BaseURL = strings.TrimRight(strings.TrimSpace(svc.BaseURL), "/")
			if svc.BaseURL != "" {
				if ssrfErr := security.ValidateOutboundURL(svc.BaseURL, ssrfAllowedHosts); ssrfErr != nil {
					return nil, fmt.Errorf("service %q base_url rejected: %w", name, ssrfErr)
				}
			}
			if svc.TimeoutSeconds <= 0 {
				svc.TimeoutSeconds = 30
			}
			reg.Services[name] = svc
		}
		for _, t := range spec.Tools {
			t.Name = strings.TrimSpace(t.Name)
			t.Service = strings.TrimSpace(t.Service)
			t.Method = strings.ToUpper(strings.TrimSpace(t.Method))
			t.Path = strings.TrimSpace(t.Path)
			if t.Name == "" {
				return nil, fmt.Errorf("tool in %q missing required name", f)
			}
			if _, exists := reg.byName[t.Name]; exists {
				return nil, fmt.Errorf("duplicate tool name %q", t.Name)
			}
			if t.Method == "" {
				t.Method = "GET"
			}
			switch t.Method {
			case "GET", "POST", "PUT", "PATCH", "DELETE":
			default:
				return nil, fmt.Errorf("tool %q has unsupported HTTP method %q", t.Name, t.Method)
			}
			svc, ok := reg.Services[t.Service]
			if !ok {
				return nil, fmt.Errorf("tool %q references unknown service %q", t.Name, t.Service)
			}
			if svc.BaseURL == "" {
				// Skip tools belonging to unconfigured optional services.
				continue
			}
			roles, roleErr := normalizeRoles(t.AllowedRoles)
			if roleErr != nil {
				return nil, fmt.Errorf("tool %q invalid allowed_roles: %w", t.Name, roleErr)
			}
			t.AllowedRoles = roles
			if t.Write {
				t.IdempotentRead = false
			}
			reg.Tools = append(reg.Tools, t)
			reg.byName[t.Name] = t
		}
	}

	return reg, nil
}

// ProgressMessageFor returns an optional user-facing status alert configured for a tool.
// For confirmation-gated tools, the alert only fires once confirmed=true.
func (r *Registry) ProgressMessageFor(toolName string, rawArgs json.RawMessage) (string, bool) {
	if r == nil {
		return "", false
	}
	spec, ok := r.byName[toolName]
	if !ok || strings.TrimSpace(spec.ProgressMessage) == "" {
		return "", false
	}
	if spec.RequiresConfirmation {
		var args struct {
			Confirmed bool `json:"confirmed"`
		}
		if len(rawArgs) > 0 {
			_ = json.Unmarshal(rawArgs, &args)
		}
		if !args.Confirmed {
			return "", false
		}
	}
	return strings.TrimSpace(spec.ProgressMessage), true
}

// IsMutation reports whether this tool writes, requires confirmation, or is not marked idempotent_read.
func (t ToolSpec) IsMutation() bool {
	return t.Write || t.RequiresConfirmation || !t.IdempotentRead
}

// Timeout returns the effective timeout duration for the tool's service.
func (s ServiceSpec) Timeout() time.Duration {
	if s.TimeoutSeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(s.TimeoutSeconds) * time.Second
}

// ParsedRoles converts configured string roles into typed security.Role values.
func (t ToolSpec) ParsedRoles() []security.Role {
	out := make([]security.Role, 0, len(t.AllowedRoles))
	for _, r := range t.AllowedRoles {
		out = append(out, security.Role(r))
	}
	return out
}

// BuildInputSchema generates a JSON Schema object suitable for MCP tool registration.
func (t ToolSpec) BuildInputSchema() json.RawMessage {
	props := make(map[string]any, len(t.Parameters)+2)
	var required []string

	names := make([]string, 0, len(t.Parameters))
	for k := range t.Parameters {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, name := range names {
		p := t.Parameters[name]
		typ := strings.ToLower(strings.TrimSpace(p.Type))
		if typ == "" {
			typ = "string"
		}
		prop := map[string]any{
			"type":        typ,
			"description": p.Description,
		}
		if typ == "array" {
			prop["items"] = map[string]any{"type": "string"}
		}
		if len(p.Enum) > 0 {
			prop["enum"] = p.Enum
		}
		props[name] = prop
		if p.Required {
			required = append(required, name)
		}
	}

	if t.RequiresConfirmation {
		props["confirmed"] = map[string]any{
			"type":        "boolean",
			"description": "Set false first to preview parameters and obtain a confirmation_token; set true only after explicit user approval.",
		}
		props["confirmation_token"] = map[string]any{
			"type":        "string",
			"description": "Single-use confirmation token returned during the preview step.",
		}
		required = append(required, "confirmed")
	}

	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	raw, _ := json.Marshal(schema)
	return raw
}

func normalizeRoles(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{string(security.RolePublic), string(security.RoleMember), string(security.RoleAdmin)}, nil
	}
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		role := strings.ToLower(strings.TrimSpace(r))
		switch security.Role(role) {
		case security.RolePublic, security.RoleMember, security.RoleAdmin:
			out = append(out, role)
		default:
			return nil, fmt.Errorf("unknown role %q (use public, member, or admin)", r)
		}
	}
	return out, nil
}

func expandEnvWithDefaults(input string) string {
	return envWithDefaultRe.ReplaceAllStringFunc(input, func(match string) string {
		sub := envWithDefaultRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		key := sub[1]
		if val, ok := os.LookupEnv(key); ok && val != "" {
			return val
		}
		if len(sub) >= 3 {
			return sub[2]
		}
		return ""
	})
}
