package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds the complete runtime configuration for mcp-omni-gateway.
type Config struct {
	ServiceMode string // "all" | "mcp" | "orchestrator"
	Server      ServerConfig
	MCP         MCPConfig
	RBAC        RBACConfig
	Tools       ToolsConfig
	Agent       AgentConfig
	Store       StoreConfig
	LLM         LLMConfig
	Embedding   EmbeddingConfig
	Database    DatabaseConfig
	RAG         RAGConfig
	OCR         OCRConfig
	Session     SessionConfig
	Web         WebConfig
	WhatsApp    WhatsAppConfig
	Admin       AdminConfig
}

type ServerConfig struct {
	Addr            string
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	LogLevel        string
}

type MCPConfig struct {
	ReadOnly     bool
	GatewayToken string
	JSONResponse bool
	ConfirmTTL   time.Duration
}

type RBACConfig struct {
	AdminPhones  []string
	MemberPhones []string
}

type ToolsConfig struct {
	ConfigPath       string
	SSRFAllowedHosts []string
}

type AgentConfig struct {
	ConfigPath string
}

type StoreConfig struct {
	Driver        string // "memory" | "redis"
	RedisAddr     string
	RedisPassword string
	RedisDB       int
}

type LLMProviderConfig struct {
	Provider    string // "openai_compat" | "gemini" | "anthropic"
	BaseURL     string
	APIKey      string
	Model       string
	Temperature float64
	MaxTokens   int
	Timeout     time.Duration
}

type LLMConfig struct {
	Primary  LLMProviderConfig
	Fallback LLMProviderConfig
	MaxSteps int
}

type EmbeddingConfig struct {
	Provider string // "openai_compat" | "gemini" | "ollama"
	BaseURL  string
	APIKey   string
	Model    string
	Dim      int
	Timeout  time.Duration
}

type DatabaseConfig struct {
	URL         string
	MaxConns    int32
	Timeout     time.Duration
	AutoMigrate bool
}

type RAGConfig struct {
	TopK           int
	ScoreThreshold float64
}

type OCRConfig struct {
	BaseURL       string
	APIKey        string
	Timeout       time.Duration
	PDFBatchPages int
	MaxUploadMB   int64
}

type SessionConfig struct {
	HistoryLimit int
	TTL          time.Duration
}

type WebConfig struct {
	AuthToken      string
	AllowedOrigins []string
	RateLimitRPM   int
}

type WhatsAppConfig struct {
	Provider         string // "generic" | "openwa" | "waha" | "meta_cloud"
	WebhookSecret    string
	VerifyToken      string
	APIBaseURL       string
	APIToken         string
	SessionID        string
	SupportPhone     string
	AdminNotifyPhone string
	HandoverTTL      time.Duration
	SyncReply        bool
	Timeout          time.Duration
}

type AdminConfig struct {
	APIKey string
}

// Load reads an optional .env file (without overriding existing OS env vars) and parses Config.
func Load() (*Config, error) {
	_ = loadDotEnv(".env")

	waSession := strings.TrimSpace(os.Getenv("WA_SESSION_ID"))
	if waSession == "" {
		waSession = getEnv("WA_WAHA_SESSION", "default")
	}

	cfg := &Config{
		ServiceMode: strings.ToLower(getEnv("SERVICE_MODE", "all")),
		Server: ServerConfig{
			Addr:            getEnv("SERVER_ADDR", ":8080"),
			ReadTimeout:     getDurationSeconds("SERVER_READ_TIMEOUT", 15),
			WriteTimeout:    getDurationSeconds("SERVER_WRITE_TIMEOUT", 120),
			IdleTimeout:     getDurationSeconds("SERVER_IDLE_TIMEOUT", 120),
			ShutdownTimeout: getDurationSeconds("SERVER_SHUTDOWN_TIMEOUT", 15),
			LogLevel:        strings.ToLower(getEnv("LOG_LEVEL", "info")),
		},
		MCP: MCPConfig{
			ReadOnly:     getBool("MCP_READ_ONLY", true),
			GatewayToken: strings.TrimSpace(os.Getenv("MCP_GATEWAY_TOKEN")),
			JSONResponse: getBool("MCP_JSON_RESPONSE", false),
			ConfirmTTL:   getDurationSeconds("MCP_CONFIRM_TTL_SECONDS", 300),
		},
		RBAC: RBACConfig{
			AdminPhones:  splitCSV(os.Getenv("RBAC_ADMIN_PHONES")),
			MemberPhones: splitCSV(os.Getenv("RBAC_MEMBER_PHONES")),
		},
		Tools: ToolsConfig{
			ConfigPath:       getEnv("TOOLS_CONFIG_PATH", "config/tools.yaml"),
			SSRFAllowedHosts: splitCSV(os.Getenv("SSRF_ALLOWED_HOSTS")),
		},
		Agent: AgentConfig{
			ConfigPath: getEnv("AGENT_CONFIG_PATH", "config/agent.yaml"),
		},
		Store: StoreConfig{
			Driver:        strings.ToLower(getEnv("STORE_DRIVER", "memory")),
			RedisAddr:     getEnv("REDIS_ADDR", "localhost:6379"),
			RedisPassword: os.Getenv("REDIS_PASSWORD"),
			RedisDB:       getInt("REDIS_DB", 0),
		},
		LLM: LLMConfig{
			Primary: LLMProviderConfig{
				Provider:    strings.ToLower(getEnv("LLM_PROVIDER", "openai_compat")),
				BaseURL:     strings.TrimRight(strings.TrimSpace(os.Getenv("LLM_BASE_URL")), "/"),
				APIKey:      strings.TrimSpace(os.Getenv("LLM_API_KEY")),
				Model:       strings.TrimSpace(os.Getenv("LLM_MODEL")),
				Temperature: getFloat("LLM_TEMPERATURE", 0.3),
				MaxTokens:   getInt("LLM_MAX_TOKENS", 2048),
				Timeout:     getDurationSeconds("LLM_TIMEOUT", 60),
			},
			Fallback: LLMProviderConfig{
				Provider:    strings.ToLower(strings.TrimSpace(os.Getenv("LLM_FALLBACK_PROVIDER"))),
				BaseURL:     strings.TrimRight(strings.TrimSpace(os.Getenv("LLM_FALLBACK_BASE_URL")), "/"),
				APIKey:      strings.TrimSpace(os.Getenv("LLM_FALLBACK_API_KEY")),
				Model:       strings.TrimSpace(os.Getenv("LLM_FALLBACK_MODEL")),
				Temperature: getFloat("LLM_TEMPERATURE", 0.3),
				MaxTokens:   getInt("LLM_MAX_TOKENS", 2048),
				Timeout:     getDurationSeconds("LLM_TIMEOUT", 60),
			},
			MaxSteps: getInt("AGENT_MAX_STEPS", 6),
		},
		Embedding: EmbeddingConfig{
			Provider: strings.ToLower(getEnv("EMBEDDING_PROVIDER", "gemini")),
			BaseURL:  strings.TrimRight(strings.TrimSpace(os.Getenv("EMBEDDING_BASE_URL")), "/"),
			APIKey:   strings.TrimSpace(os.Getenv("EMBEDDING_API_KEY")),
			Model:    strings.TrimSpace(os.Getenv("EMBEDDING_MODEL")),
			Dim:      getInt("EMBEDDING_DIM", 768),
			Timeout:  getDurationSeconds("EMBEDDING_TIMEOUT", 30),
		},
		Database: DatabaseConfig{
			URL:         strings.TrimSpace(os.Getenv("DATABASE_URL")),
			MaxConns:    int32(getInt("DATABASE_MAX_CONNS", 10)),
			Timeout:     getDurationSeconds("DATABASE_TIMEOUT", 15),
			AutoMigrate: getBool("DATABASE_AUTO_MIGRATE", true),
		},
		RAG: RAGConfig{
			TopK:           getInt("RAG_TOP_K", 5),
			ScoreThreshold: getFloat("RAG_SCORE_THRESHOLD", 0.55),
		},
		OCR: OCRConfig{
			BaseURL:       strings.TrimRight(strings.TrimSpace(os.Getenv("OCR_BASE_URL")), "/"),
			APIKey:        strings.TrimSpace(os.Getenv("OCR_API_KEY")),
			Timeout:       getDurationSeconds("OCR_TIMEOUT", 95),
			PDFBatchPages: getInt("OCR_PDF_BATCH_PAGES", 8),
			MaxUploadMB:   int64(getInt("OCR_MAX_UPLOAD_MB", 50)),
		},
		Session: SessionConfig{
			HistoryLimit: getInt("SESSION_HISTORY_LIMIT", 20),
			TTL:          getDurationSeconds("SESSION_TTL_SECONDS", 86400),
		},
		Web: WebConfig{
			AuthToken:      strings.TrimSpace(os.Getenv("WEB_AUTH_TOKEN")),
			AllowedOrigins: splitCSV(os.Getenv("WEB_ALLOWED_ORIGINS")),
			RateLimitRPM:   getInt("RATE_LIMIT_RPM", 60),
		},
		WhatsApp: WhatsAppConfig{
			Provider:         strings.ToLower(getEnv("WA_PROVIDER", "generic")),
			WebhookSecret:    strings.TrimSpace(os.Getenv("WA_WEBHOOK_SECRET")),
			VerifyToken:      strings.TrimSpace(os.Getenv("WA_VERIFY_TOKEN")),
			APIBaseURL:       strings.TrimRight(strings.TrimSpace(os.Getenv("WA_API_BASE_URL")), "/"),
			APIToken:         strings.TrimSpace(os.Getenv("WA_API_TOKEN")),
			SessionID:        waSession,
			SupportPhone:     strings.TrimSpace(os.Getenv("WA_SUPPORT_PHONE")),
			AdminNotifyPhone: strings.TrimSpace(os.Getenv("WA_ADMIN_NOTIFY_PHONE")),
			HandoverTTL:      getDurationSeconds("WA_HANDOVER_TTL_SECONDS", 3600),
			SyncReply:        getBool("WA_SYNC_REPLY", true),
			Timeout:          getDurationSeconds("WA_TIMEOUT", 15),
		},
		Admin: AdminConfig{
			APIKey: strings.TrimSpace(os.Getenv("ADMIN_API_KEY")),
		},
	}

	if cfg.LLM.Primary.Provider == "gemini" && cfg.LLM.Primary.APIKey == "" {
		cfg.LLM.Primary.APIKey = strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	}
	if cfg.Embedding.Provider == "gemini" && cfg.Embedding.APIKey == "" {
		cfg.Embedding.APIKey = strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
		if cfg.Embedding.APIKey == "" && cfg.LLM.Primary.Provider == "gemini" {
			cfg.Embedding.APIKey = cfg.LLM.Primary.APIKey
		}
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks mandatory gateway configuration invariants.
func (c *Config) Validate() error {
	switch c.ServiceMode {
	case "all", "mcp", "orchestrator":
	default:
		return fmt.Errorf("invalid SERVICE_MODE: %q (expected 'all', 'mcp', or 'orchestrator')", c.ServiceMode)
	}
	if (c.ServiceMode == "all" || c.ServiceMode == "mcp") && c.MCP.GatewayToken == "" {
		return errors.New("MCP_GATEWAY_TOKEN is required when MCP server is enabled")
	}
	if c.Store.Driver != "memory" && c.Store.Driver != "redis" {
		return fmt.Errorf("invalid STORE_DRIVER: %q (expected 'memory' or 'redis')", c.Store.Driver)
	}
	if c.MCP.ConfirmTTL <= 0 {
		return errors.New("MCP_CONFIRM_TTL_SECONDS must be > 0")
	}
	if c.Embedding.Dim <= 0 || c.Embedding.Dim > 4096 {
		return fmt.Errorf("EMBEDDING_DIM must be between 1 and 4096, got %d", c.Embedding.Dim)
	}
	return nil
}

func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return scanner.Err()
}

func getEnv(key, fallback string) string {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		return val
	}
	return fallback
}

func getBool(key string, fallback bool) bool {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(val)
	if err != nil {
		return fallback
	}
	return parsed
}

func getInt(key string, fallback int) int {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(val)
	if err != nil {
		return fallback
	}
	return parsed
}

func getFloat(key string, fallback float64) float64 {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(val, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func getDurationSeconds(key string, fallbackSeconds int) time.Duration {
	secs := getInt(key, fallbackSeconds)
	if secs <= 0 {
		secs = fallbackSeconds
	}
	return time.Duration(secs) * time.Second
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
