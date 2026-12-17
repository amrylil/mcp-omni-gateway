package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/amrylil/mcp-omni-gateway/internal/agent"
	"github.com/amrylil/mcp-omni-gateway/internal/channel"
	"github.com/amrylil/mcp-omni-gateway/internal/config"
	"github.com/amrylil/mcp-omni-gateway/internal/db"
	"github.com/amrylil/mcp-omni-gateway/internal/handler"
	"github.com/amrylil/mcp-omni-gateway/internal/llm"
	mcpserver "github.com/amrylil/mcp-omni-gateway/internal/mcp"
	"github.com/amrylil/mcp-omni-gateway/internal/middleware"
	"github.com/amrylil/mcp-omni-gateway/internal/rag"
	"github.com/amrylil/mcp-omni-gateway/internal/security"
	"github.com/amrylil/mcp-omni-gateway/internal/session"
	"github.com/amrylil/mcp-omni-gateway/internal/store"
	"github.com/amrylil/mcp-omni-gateway/internal/tools"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("config_load_failed", "error", err)
		os.Exit(1)
	}

	logger := initLogger(cfg.Server.LogLevel)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 1. Key-value store (Memory or Redis)
	st := initStore(cfg, logger)
	defer func() { _ = st.Close() }()

	// 2. PostgreSQL + pgvector (optional; required for hybrid RAG)
	var pgPool *pgxpool.Pool
	if cfg.Database.URL != "" {
		pool, dbErr := db.NewPool(ctx, cfg.Database)
		if dbErr != nil {
			logger.Error("database_init_failed", "error", dbErr)
			os.Exit(1)
		}
		pgPool = pool
		defer pgPool.Close()

		if cfg.Database.AutoMigrate {
			if migErr := db.Migrate(ctx, pgPool, cfg.Embedding.Dim); migErr != nil {
				logger.Error("database_migration_failed", "error", migErr)
				os.Exit(1)
			}
			logger.Info("database_migrated", "embedding_dim", cfg.Embedding.Dim)
		}
	}

	// 3. Shared HTTP client, declarative YAML tool registry, RBAC & Two-Step Confirmation
	baseHTTP := tools.NewBaseHTTPClient()
	registry, err := tools.LoadRegistry(cfg.Tools.ConfigPath, cfg.Tools.SSRFAllowedHosts)
	if err != nil {
		logger.Error("tools_registry_load_failed", "path", cfg.Tools.ConfigPath, "error", err)
		os.Exit(1)
	}
	executor := tools.NewExecutor(baseHTTP, registry, cfg.Tools.SSRFAllowedHosts)
	roleGuard := security.NewRoleGuard(cfg.RBAC.AdminPhones, cfg.RBAC.MemberPhones)
	confirmMgr := security.NewConfirmationManager(st, cfg.MCP.ConfirmTTL)

	// 4. Stateless MCP Server
	var mcpStreamHandler http.Handler
	var inProcessMCPHandler http.Handler

	if cfg.ServiceMode == "all" || cfg.ServiceMode == "mcp" {
		mcpSrv := mcpserver.NewServer(mcpserver.Dependencies{
			Logger:     logger,
			ReadOnly:   cfg.MCP.ReadOnly,
			RoleGuard:  roleGuard,
			ConfirmMgr: confirmMgr,
			Registry:   registry,
			Executor:   executor,
		})

		mcpStreamHandler = sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server {
			return mcpSrv
		}, &sdkmcp.StreamableHTTPOptions{
			Stateless:    true,
			JSONResponse: cfg.MCP.JSONResponse,
		})

		// Dedicated in-process JSON-mode handler for zero-hop Agent Orchestrator execution
		inProcessRaw := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server {
			return mcpSrv
		}, &sdkmcp.StreamableHTTPOptions{
			Stateless:    true,
			JSONResponse: true,
		})
		inProcessMCPHandler = middleware.ContextExtractor(roleGuard)(inProcessRaw)
	}

	// 5. RAG Engine (PostgreSQL + pgvector + OCR)
	embedder, err := rag.BuildEmbedder(baseHTTP.HTTPClient(), cfg.Embedding)
	if err != nil {
		logger.Error("embedder_init_failed", "error", err)
		os.Exit(1)
	}
	pgStore := rag.NewPGVectorStore(pgPool, cfg.Database.Timeout)
	ocrClient := rag.NewPaddleOCRClient(baseHTTP.HTTPClient(), cfg.OCR)
	ragSvc := rag.NewService(pgStore, embedder, cfg.RAG.TopK, cfg.RAG.ScoreThreshold).WithOCR(ocrClient)

	// 6. AI Orchestrator + Channel Adapters (Web SSE & WhatsApp)
	var orchestrator *agent.Orchestrator
	var webHandler *channel.WebHandler
	var waHandler *channel.WhatsAppHandler

	if cfg.ServiceMode == "all" || cfg.ServiceMode == "orchestrator" {
		llmProvider, llmErr := llm.BuildProvider(baseHTTP.HTTPClient(), cfg.LLM, logger)
		if llmErr != nil {
			logger.Error("llm_provider_init_failed", "error", llmErr)
			os.Exit(1)
		}
		promptSpec, promptErr := agent.LoadPromptSpec(cfg.Agent.ConfigPath)
		if promptErr != nil {
			logger.Error("agent_prompt_load_failed", "path", cfg.Agent.ConfigPath, "error", promptErr)
			os.Exit(1)
		}

		toolRouter := agent.NewToolRouter(inProcessMCPHandler, ragSvc)
		sessionMgr := session.NewManager(st, cfg.Session.HistoryLimit, cfg.Session.TTL)
		orchestrator = agent.NewOrchestrator(llmProvider, toolRouter, sessionMgr, ragSvc.IsEnabled(), cfg.LLM.MaxSteps, logger).
			WithPromptSpec(promptSpec).
			WithToolRegistry(registry).
			WithSupportPhone(security.NormalizePhone(cfg.WhatsApp.SupportPhone))

		webHandler = channel.NewWebHandler(orchestrator)
		waHandler = channel.NewWhatsAppHandler(orchestrator, st, cfg.WhatsApp, baseHTTP.HTTPClient(), logger).
			WithRoleGuard(roleGuard)
	}

	adminRAGHandler := handler.NewAdminRAGHandler(ragSvc, cfg.Admin.APIKey, cfg.OCR.MaxUploadMB, logger)
	healthHandler := handler.NewHealthHandler(handler.HealthStatus{
		ServiceMode: cfg.ServiceMode,
		ReadOnly:    cfg.MCP.ReadOnly,
		ToolsLoaded: len(registry.Tools),
		DB:          pgPool,
		LLMReady:    orchestrator != nil && orchestrator.IsReady(),
		RAGEnabled:  ragSvc.IsEnabled(),
		OCREnabled:  ragSvc.OCREnabled(),
	})

	// 7. HTTP Router & Middlewares
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthHandler.Healthz)
	mux.HandleFunc("GET /readyz", healthHandler.Readyz)

	if mcpStreamHandler != nil {
		var mcpEndpoint http.Handler = middleware.ContextExtractor(roleGuard)(mcpStreamHandler)
		if cfg.MCP.GatewayToken != "" {
			mcpEndpoint = middleware.BearerAuth(cfg.MCP.GatewayToken)(mcpEndpoint)
		}
		mux.Handle("/mcp", mcpEndpoint)
		mux.Handle("/mcp/", mcpEndpoint)
	}

	if webHandler != nil {
		rateLimiter := middleware.RateLimit(cfg.Web.RateLimitRPM)
		var streamH http.Handler = rateLimiter(http.HandlerFunc(webHandler.ChatStream))
		var chatH http.Handler = rateLimiter(http.HandlerFunc(webHandler.ChatJSON))
		if cfg.Web.AuthToken != "" {
			webAuth := middleware.BearerAuth(cfg.Web.AuthToken)
			streamH = webAuth(streamH)
			chatH = webAuth(chatH)
		}
		mux.Handle("POST /api/v1/chat/stream", streamH)
		mux.Handle("POST /api/v1/chat", chatH)
	}

	if waHandler != nil {
		mux.HandleFunc("GET /webhook/whatsapp", waHandler.Verify)
		mux.HandleFunc("POST /webhook/whatsapp", waHandler.Webhook)
	}

	mux.HandleFunc("GET /api/v1/admin/rag/documents", adminRAGHandler.RequireAdminAuth(adminRAGHandler.ListDocuments))
	mux.HandleFunc("POST /api/v1/admin/rag/documents", adminRAGHandler.RequireAdminAuth(adminRAGHandler.IngestDocument))
	mux.HandleFunc("POST /api/v1/admin/rag/upload", adminRAGHandler.RequireAdminAuth(adminRAGHandler.UploadDocument))
	mux.HandleFunc("PATCH /api/v1/admin/rag/documents/{docID}", adminRAGHandler.RequireAdminAuth(adminRAGHandler.SetDocumentActive))
	mux.HandleFunc("DELETE /api/v1/admin/rag/documents/{docID}", adminRAGHandler.RequireAdminAuth(adminRAGHandler.DeleteDocument))

	rootHandler := middleware.Recovery(logger)(
		middleware.Logging(logger)(
			middleware.CORS(cfg.Web.AllowedOrigins)(mux),
		),
	)

	srv := &http.Server{
		Addr:         cfg.Server.Addr,
		Handler:      rootHandler,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
		IdleTimeout:  cfg.Server.IdleTimeout,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("gateway_started",
			"addr", cfg.Server.Addr,
			"service_mode", cfg.ServiceMode,
			"read_only", cfg.MCP.ReadOnly,
			"tools_loaded", len(registry.Tools),
			"rag_enabled", ragSvc.IsEnabled(),
			"ocr_enabled", ragSvc.OCREnabled(),
			"wa_provider", cfg.WhatsApp.Provider,
		)
		if serveErr := srv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		logger.Info("gateway_shutting_down")
		shutCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
		defer cancel()
		if shutErr := srv.Shutdown(shutCtx); shutErr != nil {
			logger.Error("graceful_shutdown_failed", "error", shutErr)
		}
	case serveErr := <-errCh:
		if serveErr != nil {
			logger.Error("http_server_failed", "error", serveErr)
			os.Exit(1)
		}
	}
}

func initStore(cfg *config.Config, logger *slog.Logger) store.Store {
	if cfg.Store.Driver == "redis" {
		rs := store.NewRedisStore(cfg.Store.RedisAddr, cfg.Store.RedisPassword, cfg.Store.RedisDB)
		logger.Info("store_initialized", "driver", "redis", "addr", cfg.Store.RedisAddr)
		return rs
	}
	logger.Info("store_initialized", "driver", "memory")
	return store.NewMemoryStore(time.Minute)
}

func initLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
