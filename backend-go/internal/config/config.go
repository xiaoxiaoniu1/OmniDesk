package config

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"strings"

	"github.com/joho/godotenv"
	"github.com/spf13/viper"
)

// Config 聚合 Go 核心后端全部运行配置，支持 config.yaml + .env + 环境变量覆盖。
type Config struct {
	Server   ServerConfig   `mapstructure:"server"`
	Auth     AuthConfig     `mapstructure:"auth"`
	MySQL    MySQLConfig    `mapstructure:"mysql"`
	Redis    RedisConfig    `mapstructure:"redis"`
	Kafka    KafkaConfig    `mapstructure:"kafka"`
	AIEngine AIEngineConfig `mapstructure:"ai_engine"`
	Kodo     KodoConfig     `mapstructure:"kodo"`
	IM       IMConfig       `mapstructure:"im"`
	FAQ      FAQConfig      `mapstructure:"faq"`
	Ticket   TicketConfig   `mapstructure:"ticket"`
	Eval     EvalConfig     `mapstructure:"eval"`
}

type ServerConfig struct {
	HTTPPort     int    `mapstructure:"http_port"`
	WSPort       int    `mapstructure:"ws_port"`
	GRPCToolPort int    `mapstructure:"grpc_tool_port"`
	APIVersion   string `mapstructure:"api_version"`
	CrossOrigin  string `mapstructure:"cross_origin"`
}

type AuthConfig struct {
	Admin    AdminAuthConfig    `mapstructure:"admin"`
	Customer CustomerAuthConfig `mapstructure:"customer"`
}

type AdminAuthConfig struct {
	CodeTTLSeconds        int    `mapstructure:"code_ttl_seconds"`
	CodeCooldownSeconds   int    `mapstructure:"code_cooldown_seconds"`
	CodeMaxAttempts       int    `mapstructure:"code_max_attempts"`
	AccessTokenTTLSeconds int    `mapstructure:"access_token_ttl_seconds"`
	SessionTTLSeconds     int    `mapstructure:"session_ttl_seconds"`
	SessionCookieName     string `mapstructure:"session_cookie_name"`
	SessionCookieSecure   bool   `mapstructure:"session_cookie_secure"`
	MailFrom              string `mapstructure:"mail_from"`
	SMTPHost              string `mapstructure:"smtp_host"`
	SMTPPort              int    `mapstructure:"smtp_port"`
	SMTPUser              string `mapstructure:"smtp_user"`
	SMTPPass              string `mapstructure:"smtp_pass"`
}

type CustomerAuthConfig struct {
	AccessTokenTTLSeconds int    `mapstructure:"access_token_ttl_seconds"`
	SessionTTLSeconds     int    `mapstructure:"session_ttl_seconds"`
	SessionCookieName     string `mapstructure:"session_cookie_name"`
	SessionCookieSecure   bool   `mapstructure:"session_cookie_secure"`
}

type MySQLConfig struct {
	DSN          string `mapstructure:"dsn"`
	MaxOpenConns int    `mapstructure:"max_open_conns"`
	MaxIdleConns int    `mapstructure:"max_idle_conns"`
}

type RedisConfig struct {
	Addr     string `mapstructure:"addr"`
	Password string `mapstructure:"password"`
	DB       int    `mapstructure:"db"`
	PoolSize int    `mapstructure:"pool_size"`
}

type KafkaConfig struct {
	Enabled       bool     `mapstructure:"enabled"`
	Brokers       []string `mapstructure:"brokers"`
	TopicRealtime string   `mapstructure:"topic_realtime"`
	TopicAIReply  string   `mapstructure:"topic_ai_reply"`
	ConsumerGroup string   `mapstructure:"consumer_group"`
}

type AIEngineConfig struct {
	GRPCAddr     string `mapstructure:"grpc_addr"`
	RagModelsURL string `mapstructure:"rag_models_url"`
}

type KodoConfig struct {
	Enabled   bool   `mapstructure:"enabled"`
	AccessKey string `mapstructure:"access_key"`
	SecretKey string `mapstructure:"secret_key"`
	Bucket    string `mapstructure:"bucket"`
	Region    string `mapstructure:"region"`
	Domain    string `mapstructure:"domain"`
	AllowHTTP bool   `mapstructure:"allow_http"`
}

type IMConfig struct {
	TicketTTLSeconds     int            `mapstructure:"ticket_ttl_seconds"`
	SessionTTLSeconds    int            `mapstructure:"session_ttl_seconds"`
	MessageMaxLength     int            `mapstructure:"message_max_length"`
	FAQSuggestionsLimit  int            `mapstructure:"faq_suggestions_limit"`
	NoteMaxLength        int            `mapstructure:"note_max_length"`
	HistoryPageSize      int            `mapstructure:"history_page_size"`
	OutboxPollMillis     int            `mapstructure:"outbox_poll_millis"`
	OutboxBatchSize      int            `mapstructure:"outbox_batch_size"`
	OutboxLeaseSeconds   int            `mapstructure:"outbox_lease_seconds"`
	OutboxMaxAttempts    int            `mapstructure:"outbox_max_attempts"`
	OutboxRetentionHours int            `mapstructure:"outbox_retention_hours"`
	MaintenanceMillis    int            `mapstructure:"maintenance_millis"`
	ReaderIdleSeconds    int            `mapstructure:"reader_idle_seconds"`
	WriterIdleSeconds    int            `mapstructure:"writer_idle_seconds"`
	AuthCacheSeconds     int            `mapstructure:"auth_cache_seconds"`
	MaxFrameBytes        int            `mapstructure:"max_frame_bytes"`
	MaxPendingSyncEvents int            `mapstructure:"max_pending_sync_events"`
	SendPermitsPerSecond int            `mapstructure:"send_permits_per_second"`
	LocalReplyEnabled    bool           `mapstructure:"local_reply_enabled"`
	ReplyLeaseSeconds    int            `mapstructure:"reply_lease_seconds"`
	ReplyTimeoutSeconds  int            `mapstructure:"reply_timeout_seconds"`
	HistoryLimit         int            `mapstructure:"history_limit"`
	Assign               IMAssignConfig `mapstructure:"assign"`
}

type IMAssignConfig struct {
	Enabled          bool `mapstructure:"enabled"`
	LeaseSeconds     int  `mapstructure:"lease_seconds"`
	SweepMillis      int  `mapstructure:"sweep_millis"`
	SweepBatch       int  `mapstructure:"sweep_batch"`
	MaxWaitMinutes   int  `mapstructure:"max_wait_minutes"`
	AlertWaitMinutes int  `mapstructure:"alert_wait_minutes"`
}

type FAQConfig struct {
	Enabled                 bool    `mapstructure:"enabled"`
	SuggestionsLimit        int     `mapstructure:"suggestions_limit"`
	IndexRefreshMillis      int     `mapstructure:"index_refresh_millis"`
	TopK                    int     `mapstructure:"top_k"`
	MinExactLength          int     `mapstructure:"min_exact_length"`
	HighScore               float64 `mapstructure:"high_score"`
	LowScore                float64 `mapstructure:"low_score"`
	HighMargin              float64 `mapstructure:"high_margin"`
	LowMargin               float64 `mapstructure:"low_margin"`
	MinCoverage             float64 `mapstructure:"min_coverage"`
	MinCharSim              float64 `mapstructure:"min_char_sim"`
	SemanticEnabled         bool    `mapstructure:"semantic_enabled"`
	SemanticHighScore       float64 `mapstructure:"semantic_high_score"`
	SemanticHybridScore     float64 `mapstructure:"semantic_hybrid_score"`
	SemanticMinGap          float64 `mapstructure:"semantic_min_gap"`
	SemanticCandidateScore  float64 `mapstructure:"semantic_candidate_score"`
	SemanticTopK            int     `mapstructure:"semantic_top_k"`
	RagBridgeLimit          int     `mapstructure:"rag_bridge_limit"`
	QueryLogEnabled         bool    `mapstructure:"query_log_enabled"`
	LogRawQuestion          bool    `mapstructure:"log_raw_question"`
	QueryLogRetentionDays   int     `mapstructure:"query_log_retention_days"`
	HotEnabled              bool    `mapstructure:"hot_enabled"`
	HotFirstScreenSlots     int     `mapstructure:"hot_first_screen_slots"`
	HotTTLDays              int     `mapstructure:"hot_ttl_days"`
	HotTopLimit             int     `mapstructure:"hot_top_limit"`
	NegativeCacheEnabled    bool    `mapstructure:"negative_cache_enabled"`
	NegativeCacheTTLSeconds int     `mapstructure:"negative_cache_ttl_seconds"`
	HitCacheEnabled         bool    `mapstructure:"hit_cache_enabled"`
	HitCacheTTLSeconds      int     `mapstructure:"hit_cache_ttl_seconds"`
	LocalCacheMaxSize       int     `mapstructure:"local_cache_max_size"`
}

type TicketConfig struct {
	Enabled                bool `mapstructure:"enabled"`
	InvoiceRequireConfirm  bool `mapstructure:"invoice_require_confirm"`
	DedupWindowMinutes     int  `mapstructure:"dedup_window_minutes"`
	StatusQueryLimit       int  `mapstructure:"status_query_limit"`
	SessionStateTTLSeconds int  `mapstructure:"session_state_ttl_seconds"`
}

type EvalConfig struct {
	Enabled            bool   `mapstructure:"enabled"`
	ScoreTimeoutSecs   int    `mapstructure:"score_timeout_seconds"`
	ScoreConcurrency   int    `mapstructure:"score_concurrency"`
	DefaultCasesPath   string `mapstructure:"default_cases_path"`
	TraceEnabled       bool   `mapstructure:"trace_enabled"`
	TraceRetentionDays int    `mapstructure:"trace_retention_days"`
}

// Load 读取 YAML 和可选的 .env。环境变量优先，加载过程不改写进程环境。
func Load(configPath string) (*Config, error) {
	v := viper.New()
	if configPath != "" {
		v.SetConfigFile(configPath)
	} else {
		v.SetConfigName("config")
		v.SetConfigType("yaml")
		for _, dir := range []string{"./configs", "../configs", "."} {
			v.AddConfigPath(dir)
		}
	}
	if err := v.ReadInConfig(); err != nil {
		var missing viper.ConfigFileNotFoundError
		if !errors.As(err, &missing) && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("read configuration: %w", err)
		}
	}
	if err := applyEnvOverrides(v); err != nil {
		return nil, err
	}

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("decode configuration: %w", err)
	}
	applyDefaults(&cfg)
	return &cfg, nil
}

func applyEnvOverrides(v *viper.Viper) error {
	env := make(map[string]string)
	for _, path := range []string{".env", "../.env"} {
		values, err := godotenv.Read(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			var pathErr *fs.PathError
			if errors.As(err, &pathErr) {
				return fmt.Errorf("read environment: %w", err)
			}
			// 解析器的错误文本可能包含整行密钥。
			return fmt.Errorf("invalid environment assignment in %s", path)
		}
		maps.Copy(env, values)
	}

	// 这些部署变量即使没有 YAML 对应项也生效，其余字段沿用大写下划线命名。
	aliases := map[string]string{
		"mysql.dsn":                "MYSQL_DSN",
		"redis.addr":               "REDIS_ADDR",
		"kafka.brokers":            "KAFKA_BROKERS",
		"kafka.enabled":            "KAFKA_ENABLED",
		"ai_engine.grpc_addr":      "AI_ENGINE_GRPC_ADDR",
		"ai_engine.rag_models_url": "RAG_MODELS_BASE_URL",
		"kodo.access_key":          "QINIU_KODO_ACCESS_KEY",
		"kodo.secret_key":          "QINIU_KODO_SECRET_KEY",
		"kodo.domain":              "QINIU_KODO_DOMAIN",
		"kodo.enabled":             "QINIU_KODO_ENABLED",
		"auth.admin.smtp_pass":     "SMTP_PASSWORD",
	}
	for _, key := range v.AllKeys() {
		if _, ok := aliases[key]; !ok {
			aliases[key] = ""
		}
	}
	for key, alias := range aliases {
		name := strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
		alias = cmp.Or(alias, name)
		if value := cmp.Or(os.Getenv(alias), os.Getenv(name), env[alias], env[name]); value != "" {
			v.Set(key, value)
		}
	}
	return nil
}

func applyDefaults(cfg *Config) {
	server := &cfg.Server
	server.HTTPPort = cmp.Or(server.HTTPPort, 8091)
	server.WSPort = cmp.Or(server.WSPort, 8092)
	server.GRPCToolPort = cmp.Or(server.GRPCToolPort, 50052)

	admin := &cfg.Auth.Admin
	admin.SessionCookieName = cmp.Or(admin.SessionCookieName, "admin_session")
	admin.AccessTokenTTLSeconds = cmp.Or(admin.AccessTokenTTLSeconds, 1800)
	admin.SessionTTLSeconds = cmp.Or(admin.SessionTTLSeconds, 604800)
	admin.CodeTTLSeconds = cmp.Or(admin.CodeTTLSeconds, 300)
	admin.CodeCooldownSeconds = cmp.Or(admin.CodeCooldownSeconds, 60)
	admin.CodeMaxAttempts = cmp.Or(admin.CodeMaxAttempts, 5)

	customer := &cfg.Auth.Customer
	customer.SessionCookieName = cmp.Or(customer.SessionCookieName, "customer_session")
	customer.AccessTokenTTLSeconds = cmp.Or(customer.AccessTokenTTLSeconds, 1800)
	customer.SessionTTLSeconds = cmp.Or(customer.SessionTTLSeconds, 604800)

	im := &cfg.IM
	im.HistoryPageSize = cmp.Or(im.HistoryPageSize, 50)
	im.MessageMaxLength = cmp.Or(im.MessageMaxLength, 4000)
	im.NoteMaxLength = cmp.Or(im.NoteMaxLength, 2000)
	im.TicketTTLSeconds = cmp.Or(im.TicketTTLSeconds, 60)
	im.OutboxBatchSize = cmp.Or(im.OutboxBatchSize, 20)
	im.OutboxLeaseSeconds = cmp.Or(im.OutboxLeaseSeconds, 30)
	im.OutboxMaxAttempts = cmp.Or(im.OutboxMaxAttempts, 10)
	im.ReplyLeaseSeconds = cmp.Or(im.ReplyLeaseSeconds, 120)
	im.ReplyTimeoutSeconds = cmp.Or(im.ReplyTimeoutSeconds, 60)

	faq := &cfg.FAQ
	faq.TopK = cmp.Or(faq.TopK, 10)
	faq.SuggestionsLimit = cmp.Or(faq.SuggestionsLimit, 8)
	faq.HighScore = cmp.Or(faq.HighScore, 3.5)
	faq.LowScore = cmp.Or(faq.LowScore, 2.5)
}
