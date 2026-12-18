package config

import (
	"os"
	"strconv"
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
	TicketTTLSeconds       int            `mapstructure:"ticket_ttl_seconds"`
	SessionTTLSeconds      int            `mapstructure:"session_ttl_seconds"`
	MessageMaxLength       int            `mapstructure:"message_max_length"`
	FAQSuggestionsLimit    int            `mapstructure:"faq_suggestions_limit"`
	NoteMaxLength          int            `mapstructure:"note_max_length"`
	HistoryPageSize        int            `mapstructure:"history_page_size"`
	OutboxPollMillis       int            `mapstructure:"outbox_poll_millis"`
	OutboxBatchSize        int            `mapstructure:"outbox_batch_size"`
	OutboxLeaseSeconds     int            `mapstructure:"outbox_lease_seconds"`
	OutboxMaxAttempts      int            `mapstructure:"outbox_max_attempts"`
	OutboxRetentionHours   int            `mapstructure:"outbox_retention_hours"`
	MaintenanceMillis      int            `mapstructure:"maintenance_millis"`
	ReaderIdleSeconds      int            `mapstructure:"reader_idle_seconds"`
	WriterIdleSeconds      int            `mapstructure:"writer_idle_seconds"`
	AuthCacheSeconds       int            `mapstructure:"auth_cache_seconds"`
	MaxFrameBytes          int            `mapstructure:"max_frame_bytes"`
	MaxPendingSyncEvents   int            `mapstructure:"max_pending_sync_events"`
	SendPermitsPerSecond   int            `mapstructure:"send_permits_per_second"`
	LocalReplyEnabled      bool           `mapstructure:"local_reply_enabled"`
	ReplyLeaseSeconds      int            `mapstructure:"reply_lease_seconds"`
	ReplyTimeoutSeconds    int            `mapstructure:"reply_timeout_seconds"`
	HistoryLimit           int            `mapstructure:"history_limit"`
	Assign                 IMAssignConfig `mapstructure:"assign"`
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
	Enabled               bool `mapstructure:"enabled"`
	InvoiceRequireConfirm bool `mapstructure:"invoice_require_confirm"`
	DedupWindowMinutes    int  `mapstructure:"dedup_window_minutes"`
	StatusQueryLimit      int  `mapstructure:"status_query_limit"`
	SessionStateTTLSeconds int `mapstructure:"session_state_ttl_seconds"`
}

type EvalConfig struct {
	Enabled            bool   `mapstructure:"enabled"`
	ScoreTimeoutSecs   int    `mapstructure:"score_timeout_seconds"`
	ScoreConcurrency   int    `mapstructure:"score_concurrency"`
	DefaultCasesPath   string `mapstructure:"default_cases_path"`
	TraceEnabled       bool   `mapstructure:"trace_enabled"`
	TraceRetentionDays int    `mapstructure:"trace_retention_days"`
}

// Load 加载 YAML 配置并融合项目根目录 .env 与系统环境变量。
func Load(configPath string) (*Config, error) {
	_ = godotenv.Load("../.env", ".env")

	v := viper.New()
	if configPath != "" {
		v.SetConfigFile(configPath)
	} else {
		v.SetConfigName("config")
		v.SetConfigType("yaml")
		v.AddConfigPath("./configs")
		v.AddConfigPath("../configs")
		v.AddConfigPath(".")
	}
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	if err := v.ReadInConfig(); err != nil && !os.IsNotExist(err) {
		// 若未传配置文件则允许走默认值
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, err
		}
	}

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, err
	}
	applyEnvOverrides(&cfg)
	applyDefaults(&cfg)
	return &cfg, nil
}

func applyEnvOverrides(cfg *Config) {
	if dsn := os.Getenv("MYSQL_DSN"); dsn != "" {
		cfg.MySQL.DSN = dsn
	}
	if addr := os.Getenv("REDIS_ADDR"); addr != "" {
		cfg.Redis.Addr = addr
	}
	if brokers := os.Getenv("KAFKA_BROKERS"); brokers != "" {
		cfg.Kafka.Brokers = strings.Split(brokers, ",")
	}
	if ke := os.Getenv("KAFKA_ENABLED"); ke != "" {
		if b, err := strconv.ParseBool(ke); err == nil {
			cfg.Kafka.Enabled = b
		}
	}
	if aiAddr := os.Getenv("AI_ENGINE_GRPC_ADDR"); aiAddr != "" {
		cfg.AIEngine.GRPCAddr = aiAddr
	}
	if rm := os.Getenv("RAG_MODELS_BASE_URL"); rm != "" {
		cfg.AIEngine.RagModelsURL = rm
	}
	if ak := os.Getenv("QINIU_KODO_ACCESS_KEY"); ak != "" {
		cfg.Kodo.AccessKey = ak
	}
	if sk := os.Getenv("QINIU_KODO_SECRET_KEY"); sk != "" {
		cfg.Kodo.SecretKey = sk
	}
	if dom := os.Getenv("QINIU_KODO_DOMAIN"); dom != "" {
		cfg.Kodo.Domain = dom
	}
	if ke := os.Getenv("QINIU_KODO_ENABLED"); ke != "" {
		if b, err := strconv.ParseBool(ke); err == nil {
			cfg.Kodo.Enabled = b
		}
	}
	if sp := os.Getenv("SMTP_PASSWORD"); sp != "" {
		cfg.Auth.Admin.SMTPPass = sp
	}
}

func applyDefaults(cfg *Config) {
	if cfg.Server.HTTPPort == 0 {
		cfg.Server.HTTPPort = 8091
	}
	if cfg.Server.WSPort == 0 {
		cfg.Server.WSPort = 8092
	}
	if cfg.Server.GRPCToolPort == 0 {
		cfg.Server.GRPCToolPort = 50052
	}
	if cfg.Auth.Admin.SessionCookieName == "" {
		cfg.Auth.Admin.SessionCookieName = "admin_session"
	}
	if cfg.Auth.Admin.AccessTokenTTLSeconds == 0 {
		cfg.Auth.Admin.AccessTokenTTLSeconds = 1800
	}
	if cfg.Auth.Admin.SessionTTLSeconds == 0 {
		cfg.Auth.Admin.SessionTTLSeconds = 604800
	}
	if cfg.Auth.Admin.CodeTTLSeconds == 0 {
		cfg.Auth.Admin.CodeTTLSeconds = 300
	}
	if cfg.Auth.Admin.CodeCooldownSeconds == 0 {
		cfg.Auth.Admin.CodeCooldownSeconds = 60
	}
	if cfg.Auth.Admin.CodeMaxAttempts == 0 {
		cfg.Auth.Admin.CodeMaxAttempts = 5
	}
	if cfg.Auth.Customer.SessionCookieName == "" {
		cfg.Auth.Customer.SessionCookieName = "customer_session"
	}
	if cfg.Auth.Customer.AccessTokenTTLSeconds == 0 {
		cfg.Auth.Customer.AccessTokenTTLSeconds = 1800
	}
	if cfg.Auth.Customer.SessionTTLSeconds == 0 {
		cfg.Auth.Customer.SessionTTLSeconds = 604800
	}
	if cfg.IM.HistoryPageSize == 0 {
		cfg.IM.HistoryPageSize = 50
	}
	if cfg.IM.MessageMaxLength == 0 {
		cfg.IM.MessageMaxLength = 4000
	}
	if cfg.IM.NoteMaxLength == 0 {
		cfg.IM.NoteMaxLength = 2000
	}
	if cfg.IM.TicketTTLSeconds == 0 {
		cfg.IM.TicketTTLSeconds = 60
	}
	if cfg.IM.OutboxBatchSize == 0 {
		cfg.IM.OutboxBatchSize = 20
	}
	if cfg.IM.OutboxLeaseSeconds == 0 {
		cfg.IM.OutboxLeaseSeconds = 30
	}
	if cfg.IM.OutboxMaxAttempts == 0 {
		cfg.IM.OutboxMaxAttempts = 10
	}
	if cfg.IM.ReplyLeaseSeconds == 0 {
		cfg.IM.ReplyLeaseSeconds = 120
	}
	if cfg.IM.ReplyTimeoutSeconds == 0 {
		cfg.IM.ReplyTimeoutSeconds = 60
	}
	if cfg.FAQ.TopK == 0 {
		cfg.FAQ.TopK = 10
	}
	if cfg.FAQ.SuggestionsLimit == 0 {
		cfg.FAQ.SuggestionsLimit = 8
	}
	if cfg.FAQ.HighScore == 0 {
		cfg.FAQ.HighScore = 3.5
	}
	if cfg.FAQ.LowScore == 0 {
		cfg.FAQ.LowScore = 2.5
	}
}
