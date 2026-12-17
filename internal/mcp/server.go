package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/amrylil/mcp-omni-gateway/internal/security"
	"github.com/amrylil/mcp-omni-gateway/internal/tools"
)

// Dependencies bundles all services required to dynamically register and execute MCP tools.
type Dependencies struct {
	Logger     *slog.Logger
	ReadOnly   bool
	RoleGuard  *security.RoleGuard
	ConfirmMgr *security.ConfirmationManager
	Registry   *tools.Registry
	Executor   *tools.Executor
}

// NewServer assembles the MCP Server from declarative YAML tools, enforcing
// MCP_READ_ONLY filtering, RBAC role guards, and SHA-256 Two-Step Confirmation.
func NewServer(deps Dependencies) *sdkmcp.Server {
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    "mcp-omni-gateway",
		Version: "0.1.0",
	}, &sdkmcp.ServerOptions{
		Logger: deps.Logger,
	})

	registered := 0
	if deps.Registry != nil {
		for _, spec := range deps.Registry.Tools {
			if deps.ReadOnly && spec.IsMutation() {
				continue
			}
			registerDynamicTool(srv, deps, spec)
			registered++
		}
	}

	if deps.Logger != nil {
		deps.Logger.Info("mcp_server_initialized", "read_only", deps.ReadOnly, "tools_registered", registered)
	}
	return srv
}

func registerDynamicTool(srv *sdkmcp.Server, deps Dependencies, spec tools.ToolSpec) {
	allowedRoles := spec.ParsedRoles()
	toolDef := &sdkmcp.Tool{
		Name:        spec.Name,
		Description: spec.Description,
		InputSchema: spec.BuildInputSchema(),
	}

	srv.AddTool(toolDef, func(ctx context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		actor, err := authorizeTool(ctx, deps, spec.Name, allowedRoles...)
		if err != nil {
			return errorResult(err), nil
		}

		args := make(map[string]any)
		if len(req.Params.Arguments) > 0 {
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return errorResult(fmt.Errorf("invalid JSON arguments for %s: %w", spec.Name, err)), nil
			}
		}

		// Validate required parameters declared in tools.yaml.
		for paramName, p := range spec.Parameters {
			if !p.Required {
				continue
			}
			val, exists := args[paramName]
			if !exists || val == nil || strings.TrimSpace(fmt.Sprint(val)) == "" {
				return errorResult(fmt.Errorf("parameter %q is required", paramName)), nil
			}
		}

		if spec.RequiresConfirmation {
			confirmed, _ := args["confirmed"].(bool)
			confirmToken, _ := args["confirmation_token"].(string)

			canonicalPayload := make(map[string]any, len(args))
			var previewFields []PreviewField
			paramNames := make([]string, 0, len(args))
			for k := range args {
				if k == "confirmed" || k == "confirmation_token" {
					continue
				}
				paramNames = append(paramNames, k)
			}
			sort.Strings(paramNames)
			for _, k := range paramNames {
				canonicalPayload[k] = args[k]
				previewFields = append(previewFields, PreviewField{
					Label: k,
					Value: fmt.Sprint(args[k]),
				})
			}

			if preview, proceed := handleTwoStep(ctx, deps, actor, spec.Name, strings.ToUpper(strings.ReplaceAll(spec.Name, "_", " ")), confirmed, confirmToken, canonicalPayload, previewFields); !proceed {
				return preview, nil
			}
		}

		res, execErr := deps.Executor.Execute(ctx, spec, args)
		if execErr != nil {
			return errorResult(execErr), nil
		}
		return textResult(res.Formatted), nil
	})
}

func textResult(text string) *sdkmcp.CallToolResult {
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{
			&sdkmcp.TextContent{Text: text},
		},
	}
}

func errorResult(err error) *sdkmcp.CallToolResult {
	return &sdkmcp.CallToolResult{
		IsError: true,
		Content: []sdkmcp.Content{
			&sdkmcp.TextContent{Text: FormatError(err)},
		},
	}
}

func authorizeTool(ctx context.Context, deps Dependencies, toolName string, allowed ...security.Role) (security.Actor, error) {
	if err := deps.RoleGuard.Authorize(ctx, toolName, allowed...); err != nil {
		if deps.Logger != nil {
			actor, _ := security.ActorFromContext(ctx)
			deps.Logger.Warn("mcp_tool_access_denied",
				"tool", toolName,
				"sender_phone", actor.Phone,
				"role", actor.Role,
				"request_id", actor.RequestID,
			)
		}
		return security.Actor{}, err
	}
	actor, _ := security.ActorFromContext(ctx)
	return actor, nil
}

func handleTwoStep(
	ctx context.Context,
	deps Dependencies,
	actor security.Actor,
	toolName string,
	actionTitle string,
	confirmed bool,
	confirmToken string,
	canonicalPayload any,
	previewFields []PreviewField,
) (*sdkmcp.CallToolResult, bool) {
	if !confirmed {
		token, expiresAt, err := deps.ConfirmMgr.CreateToken(ctx, actor.Phone, toolName, canonicalPayload)
		if err != nil {
			return errorResult(err), false
		}
		return textResult(FormatConfirmationPreview(ConfirmationPreview{
			ToolName:          toolName,
			ActionTitle:       actionTitle,
			SummaryFields:     previewFields,
			ConfirmationToken: token,
			ExpiresAt:         expiresAt,
		})), false
	}

	if err := deps.ConfirmMgr.VerifyAndConsume(ctx, strings.TrimSpace(confirmToken), actor.Phone, toolName, canonicalPayload); err != nil {
		return errorResult(err), false
	}
	return nil, true
}
