package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/security"
)

const (
	AuditActorSourceValue = "mcp-omni-gateway"
	defaultMaxRetries     = 2
	maxResponseSnippet    = 3500
)

// UpstreamError captures structured HTTP failures returned by downstream services.
type UpstreamError struct {
	Service    string
	StatusCode int
	RetryAfter string
	Message    string
	Err        error
}

func (e *UpstreamError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("[%s HTTP %d] %s", e.Service, e.StatusCode, e.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("[%s] %s: %v", e.Service, e.Message, e.Err)
	}
	return fmt.Sprintf("[%s] %s", e.Service, e.Message)
}

func (e *UpstreamError) Unwrap() error { return e.Err }

// BaseHTTPClient wraps a shared pooled http.Client with explicit read-only retry and audit header injection.
type BaseHTTPClient struct {
	httpClient *http.Client
	maxRetries int
}

// NewBaseHTTPClient creates a shared HTTP client with keep-alive connection pooling.
func NewBaseHTTPClient() *BaseHTTPClient {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &BaseHTTPClient{
		httpClient: &http.Client{Transport: transport},
		maxRetries: defaultMaxRetries,
	}
}

// HTTPClient exposes the underlying pooled *http.Client for LLM, Embedder, OCR, and channel adapters.
func (c *BaseHTTPClient) HTTPClient() *http.Client {
	return c.httpClient
}

// RequestOptions describes a single downstream HTTP call.
type RequestOptions struct {
	Service            string
	Method             string
	URL                string
	Headers            map[string]string
	Body               []byte
	ContentType        string
	Timeout            time.Duration
	InjectAuditHeaders bool
	// IdempotentRead MUST only be true for explicitly safe read operations.
	// Never infer safety from HTTP Method == GET alone.
	IdempotentRead bool
}

// Do executes an HTTP call with timeout, audit headers, and retries strictly gated by IdempotentRead.
func (c *BaseHTTPClient) Do(ctx context.Context, opts RequestOptions) ([]byte, int, http.Header, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}

	attempts := 1
	if opts.IdempotentRead {
		attempts += c.maxRetries
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if ctx.Err() != nil {
			return nil, 0, nil, &UpstreamError{
				Service: opts.Service,
				Message: "request cancelled or deadline exceeded",
				Err:     ctx.Err(),
			}
		}

		reqCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
		var bodyReader io.Reader
		if len(opts.Body) > 0 {
			bodyReader = bytes.NewReader(opts.Body)
		}

		req, err := http.NewRequestWithContext(reqCtx, opts.Method, opts.URL, bodyReader)
		if err != nil {
			cancel()
			return nil, 0, nil, &UpstreamError{
				Service: opts.Service,
				Message: "failed to construct HTTP request",
				Err:     err,
			}
		}

		for k, v := range opts.Headers {
			req.Header[k] = []string{v}
		}
		if opts.ContentType != "" {
			req.Header.Set("Content-Type", opts.ContentType)
		}
		if opts.InjectAuditHeaders {
			if actor, ok := security.ActorFromContext(ctx); ok {
				req.Header.Set("X-Actor-Source", AuditActorSourceValue)
				if actor.Phone != "" {
					req.Header.Set("X-Actor-Phone", actor.Phone)
				}
				if actor.Role != "" {
					req.Header.Set("X-Actor-Role", string(actor.Role))
				}
				if actor.RequestID != "" {
					req.Header.Set("X-Request-ID", actor.RequestID)
				}
			}
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			cancel()
			lastErr = &UpstreamError{
				Service: opts.Service,
				Message: "upstream unreachable or timed out",
				Err:     err,
			}
			if opts.IdempotentRead && attempt < attempts && isTransientNetErr(err) {
				sleepWithContext(ctx, time.Duration(attempt)*250*time.Millisecond)
				continue
			}
			return nil, 0, nil, lastErr
		}

		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		resp.Body.Close()
		cancel()

		if readErr != nil {
			lastErr = &UpstreamError{
				Service:    opts.Service,
				StatusCode: resp.StatusCode,
				Message:    "failed to read upstream response",
				Err:        readErr,
			}
			if opts.IdempotentRead && attempt < attempts {
				sleepWithContext(ctx, time.Duration(attempt)*250*time.Millisecond)
				continue
			}
			return nil, resp.StatusCode, resp.Header, lastErr
		}

		if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
			lastErr = &UpstreamError{
				Service:    opts.Service,
				StatusCode: resp.StatusCode,
				Message:    extractUpstreamErrMsg(respBody, http.StatusText(resp.StatusCode)),
			}
			if opts.IdempotentRead && attempt < attempts {
				sleepWithContext(ctx, time.Duration(attempt)*300*time.Millisecond)
				continue
			}
			return respBody, resp.StatusCode, resp.Header, lastErr
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
			msg := "upstream rate limit exceeded"
			if retryAfter != "" {
				msg += " (retry after " + retryAfter + "s)"
			}
			return respBody, resp.StatusCode, resp.Header, &UpstreamError{
				Service:    opts.Service,
				StatusCode: resp.StatusCode,
				RetryAfter: retryAfter,
				Message:    msg,
			}
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return respBody, resp.StatusCode, resp.Header, &UpstreamError{
				Service:    opts.Service,
				StatusCode: resp.StatusCode,
				Message:    extractUpstreamErrMsg(respBody, http.StatusText(resp.StatusCode)),
			}
		}

		return respBody, resp.StatusCode, resp.Header, nil
	}

	return nil, 0, nil, lastErr
}

// Executor binds dynamic YAML ToolSpecs into guarded outbound HTTP calls.
type Executor struct {
	base             *BaseHTTPClient
	registry         *Registry
	ssrfAllowedHosts []string
}

// NewExecutor creates a dynamic HTTP tool Executor.
func NewExecutor(base *BaseHTTPClient, registry *Registry, ssrfAllowedHosts []string) *Executor {
	return &Executor{
		base:             base,
		registry:         registry,
		ssrfAllowedHosts: ssrfAllowedHosts,
	}
}

// ExecuteResult holds the formatted tool response text.
type ExecuteResult struct {
	Formatted string
	QRPayload string
}

// Execute validates the target URL against SSRF policy, binds path/query/body arguments,
// executes the request, and optionally extracts a QR payload field.
func (e *Executor) Execute(ctx context.Context, spec ToolSpec, args map[string]any) (*ExecuteResult, error) {
	if e.registry == nil {
		return nil, fmt.Errorf("tool registry is not initialized")
	}
	svc, ok := e.registry.Services[spec.Service]
	if !ok {
		return nil, fmt.Errorf("service %q not found", spec.Service)
	}
	if svc.BaseURL == "" {
		return nil, fmt.Errorf("service %q base_url is not configured", spec.Service)
	}

	targetURL, bodyBytes, contentType, err := buildRequestTarget(svc, spec, args)
	if err != nil {
		return nil, err
	}
	if err := security.ValidateOutboundURL(targetURL, e.ssrfAllowedHosts); err != nil {
		return nil, fmt.Errorf("outbound request blocked by SSRF policy: %w", err)
	}

	headers := map[string]string{
		"Accept": "application/json",
	}
	for k, v := range svc.Headers {
		headers[k] = v
	}
	for k, v := range spec.Headers {
		headers[k] = v
	}

	respBody, _, _, err := e.base.Do(ctx, RequestOptions{
		Service:            spec.Service,
		Method:             spec.Method,
		URL:                targetURL,
		Headers:            headers,
		Body:               bodyBytes,
		ContentType:        contentType,
		Timeout:            svc.Timeout(),
		InjectAuditHeaders: true,
		IdempotentRead:     spec.IdempotentRead && !spec.Write && !spec.RequiresConfirmation,
	})
	if err != nil {
		return nil, err
	}

	var qrPayload string
	if strings.TrimSpace(spec.QRPayloadField) != "" {
		qrPayload = extractJSONPath(respBody, spec.QRPayloadField)
	}

	formatted := formatDynamicResponse(spec.Name, respBody, qrPayload)
	return &ExecuteResult{
		Formatted: formatted,
		QRPayload: qrPayload,
	}, nil
}

func buildRequestTarget(svc ServiceSpec, spec ToolSpec, args map[string]any) (targetURL string, bodyBytes []byte, contentType string, err error) {
	resolvedPath := spec.Path
	query := url.Values{}
	bodyMap := make(map[string]any)

	for name, p := range spec.Parameters {
		val, exists := args[name]
		if !exists || val == nil {
			continue
		}
		loc := strings.ToLower(strings.TrimSpace(p.Location))
		if loc == "" {
			if strings.Contains(resolvedPath, "{{"+name+"}}") {
				loc = "path"
			} else if spec.Method == http.MethodGet || spec.Method == http.MethodDelete {
				loc = "query"
			} else {
				loc = "body"
			}
		}

		switch loc {
		case "path":
			resolvedPath = strings.ReplaceAll(resolvedPath, "{{"+name+"}}", url.PathEscape(stringifyArg(val)))
		case "query":
			query.Set(name, stringifyArg(val))
		case "body":
			bodyMap[name] = val
		default:
			return "", nil, "", fmt.Errorf("unsupported parameter location %q for %s", loc, name)
		}
	}

	if strings.Contains(resolvedPath, "{{") && strings.Contains(resolvedPath, "}}") {
		return "", nil, "", fmt.Errorf("unresolved path placeholder in %q", resolvedPath)
	}

	if resolvedPath != "" && !strings.HasPrefix(resolvedPath, "/") {
		resolvedPath = "/" + resolvedPath
	}
	targetURL = strings.TrimRight(svc.BaseURL, "/") + resolvedPath
	if len(query) > 0 {
		sep := "?"
		if strings.Contains(targetURL, "?") {
			sep = "&"
		}
		targetURL += sep + query.Encode()
	}

	if len(bodyMap) > 0 && spec.Method != http.MethodGet && spec.Method != http.MethodDelete {
		bodyBytes, err = json.Marshal(bodyMap)
		if err != nil {
			return "", nil, "", fmt.Errorf("failed to marshal JSON request body: %w", err)
		}
		contentType = "application/json"
	}
	return targetURL, bodyBytes, contentType, nil
}

func formatDynamicResponse(toolName string, respBody []byte, qrPayload string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%s*\n", strings.ToUpper(strings.ReplaceAll(toolName, "_", " ")))

	trimmed := strings.TrimSpace(string(respBody))
	if trimmed == "" {
		b.WriteString("(empty response)")
	} else {
		var pretty any
		if json.Unmarshal(respBody, &pretty) == nil {
			if obj, ok := pretty.(map[string]any); ok {
				if dataObj, ok := obj["data"].(map[string]any); ok {
					writeSummaryFields(&b, dataObj)
				} else {
					writeSummaryFields(&b, obj)
				}
			} else {
				appendCompact(&b, trimmed)
			}
		} else {
			appendCompact(&b, trimmed)
		}
	}

	if qrPayload != "" {
		fmt.Fprintf(&b, "- QR Payload: `%s`\n", qrPayload)
	}
	return strings.TrimSpace(b.String())
}

func writeSummaryFields(b *strings.Builder, obj map[string]any) {
	if len(obj) == 0 {
		b.WriteString("(no fields)")
		return
	}
	// Flatten simple scalar keys cleanly, keeping nested objects compact JSON.
	raw, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return
	}
	appendCompact(b, string(raw))
}

func appendCompact(b *strings.Builder, text string) {
	if len(text) > maxResponseSnippet {
		text = text[:maxResponseSnippet] + "\n... [truncated]"
	}
	b.WriteString(text)
	b.WriteByte('\n')
}

func extractJSONPath(raw []byte, path string) string {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return ""
	}
	cur := root
	for _, part := range strings.Split(strings.TrimSpace(path), ".") {
		if part == "" {
			continue
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur, ok = m[part]
		if !ok {
			return ""
		}
	}
	s, ok := cur.(string)
	if ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func stringifyArg(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case bool:
		return strconv.FormatBool(val)
	default:
		b, _ := json.Marshal(val)
		return string(b)
	}
}

func extractUpstreamErrMsg(body []byte, fallback string) string {
	var parsed map[string]any
	if json.Unmarshal(body, &parsed) == nil {
		for _, k := range []string{"message", "error", "detail"} {
			if s, ok := parsed[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	if s := strings.TrimSpace(string(body)); s != "" && len(s) < 300 {
		return s
	}
	return fallback
}

func isTransientNetErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func sleepWithContext(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
