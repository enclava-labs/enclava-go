package config

import (
	"encoding/base64"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"enclava-go/internal/auth"
)

type Config struct {
	Host                    string
	Port                    int
	DatabaseURL             string
	DataDir                 string
	SessionTTL              time.Duration
	ReadTimeout             time.Duration
	WriteTimeout            time.Duration
	IdleTimeout             time.Duration
	ReadHeaderTimeout       time.Duration
	MaxUploadSizeMB         int64
	Provider                string
	UpstreamOpenAIBaseURL   string
	UpstreamOpenAIAPIKey    string
	OpenAICompatibleBaseURL string
	OpenAICompatibleAPIKey  string
	RedPillBaseURL          string
	RedPillAPIKey           string
	UpstreamTimeout         time.Duration
	ProviderProbeInterval   time.Duration
	ProviderProbeTimeout    time.Duration
	ProviderModelCacheTTL   time.Duration
	QdrantURL               string
	DefaultEmbeddingModel   string
	// DefaultEmbeddingDimensions is the vector size collections on the
	// default model get unless they choose one; 0 = the model's full output.
	DefaultEmbeddingDimensions int
	ConnectorSyncInterval      time.Duration
	JobTimeout                 time.Duration
	JobRetention               time.Duration
	UtilityModel               string
	IndexRetirementSoak        time.Duration
	MetricsToken               string
	MetricsAuthDisabled        bool
	TinfoilAPIKey              string
	TinfoilEnclave             string
	TinfoilRepo                string
	TinfoilVerifyAtStart       bool
	TinfoilVerifyPerCall       bool
	TinfoilVerifyMaxAge        time.Duration
	APIKeyHashAlgo             string
	APIKeyPepper               string
	APIKeyPrefix               string
	CORSAllowedOrigins         []string
	// Dashboard login runs on server sessions only — there is no
	// ADMIN_EMAIL/ADMIN_PASSWORD path; the `enclava bootstrap` CLI is the
	// first-login story (AUTH-01/AUTH-03).
	TrustProxyHeaders bool
	// SessionTenantSlug is the tenant the dashboard session login resolves
	// against (SESSION_TENANT_SLUG); the serve path seeds the "bootstrap"
	// slug and `enclava bootstrap --tenant <slug>` targets it.
	SessionTenantSlug string
	// ExtractWorkerSocket points at the extract-worker sidecar unix socket;
	// empty keeps local bubblewrap-isolated native processing.
	ExtractWorkerSocket string
	// SecretBindings are the operator-approved tenant-bound credential
	// references (SECRET_BINDINGS). Auth owns resolution; config only parses
	// and validates this trusted runtime configuration — a stored
	// credential_ref never names an environment variable itself.
	SecretBindings []auth.SecretBinding
	// SecretsKey (ENCLAVA_SECRETS_KEY, 32 bytes base64) seals connector
	// credentials administrators add in the dashboard; unset disables that
	// store and leaves SECRET_BINDINGS as the only credential source.
	SecretsKey []byte
	// PublicBaseURL (PUBLIC_BASE_URL) is the browser-facing origin OAuth
	// redirect URIs are built from; unset disables connector OAuth.
	PublicBaseURL string

	// Inference admission limits (CON-01): process-local capacity bounds.
	// They bound this process only — shared tenant/billing admission is
	// enforced authoritatively in PostgreSQL, so these values never form a
	// cluster-wide cap; they sum across processes by design.
	InferenceMaxActive    int   // INFERENCE_MAX_ACTIVE — upstream dispatch slots
	InferenceMaxQueued    int   // INFERENCE_MAX_QUEUED — execute queue depth
	InferencePerTenant    int   // INFERENCE_PER_TENANT — active+queued sublimit (0 = none)
	InferenceManageActive int   // INFERENCE_MANAGE_ACTIVE — lifecycle/cancel pool
	InferenceManageQueued int   // INFERENCE_MANAGE_QUEUED
	InferenceFanOutActive int   // INFERENCE_FANOUT_ACTIVE — internal/job fan-out pool
	InferenceFanOutQueued int   // INFERENCE_FANOUT_QUEUED
	InferenceMaxInflight  int   // INFERENCE_MAX_INFLIGHT — /v1 requests executing
	InferenceMaxHTTPQueue int   // INFERENCE_MAX_HTTP_QUEUE — /v1 callers waiting
	InferenceMaxBodyBytes int64 // INFERENCE_MAX_BODY_BYTES — in-flight request-body bytes
	// InferenceDefaultMaxOutputTokens is the generation cap injected into
	// chat/responses payloads that declare none; the reserved hold can
	// never exceed what the provider is asked to produce
	// (INFERENCE_DEFAULT_MAX_OUTPUT_TOKENS, 0 = inject nothing and hold
	// the operation bound).
	InferenceDefaultMaxOutputTokens int64
	// ExtractMaxOutputTokens is the fallback generation cap for extraction
	// templates that declare no max_output_tokens
	// (EXTRACT_MAX_OUTPUT_TOKENS, 0 = send no explicit cap and let the
	// gateway default injection and model-limit clamp apply).
	ExtractMaxOutputTokens int64
	// ExtractWorkerMaxWait bounds how long one ingest job stays continuously
	// deferred for the extraction worker before it fails terminally
	// (EXTRACT_WORKER_MAX_WAIT, default 24h).
	ExtractWorkerMaxWait time.Duration
	// SeedModelPrices (SEED_MODEL_PRICES, default false) makes startup bind
	// the env provider's models and write their price rows. The standalone
	// image sets it; a plain start of the binary seeds nothing.
	SeedModelPrices bool
	// ModelRates is the raw MODEL_RATES rate-card list
	// ("model=input:output[:cached]" in micros per 1,000,000 tokens, entries
	// separated by ';') that seed applies; a model without a card is seeded
	// at rate 0.
	ModelRates string
	// The sign-in provider configured from the environment. OIDCIssuerURL
	// (OIDC_ISSUER_URL), OIDCClientID (OIDC_CLIENT_ID) and the client secret
	// (OIDC_CLIENT_SECRET) are set together or not at all; the secret is
	// never copied here — OIDCClientSecretRef is the "env:OIDC_CLIENT_SECRET"
	// reference auth resolves at login, empty when the variable is unset.
	OIDCIssuerURL       string
	OIDCClientID        string
	OIDCClientSecretRef string
	// OIDCRedirectPath (OIDC_REDIRECT_PATH) is the callback path registered
	// with the issuer, appended to the browser-facing origin.
	OIDCRedirectPath string
	// OIDCAdminSubjects (OIDC_ADMIN_SUBJECTS, comma-separated) are the
	// issuer subjects that hold the admin role.
	OIDCAdminSubjects []string
	// OIDCJITRole (OIDC_JIT_ROLE, default "member") is the role name every
	// other subject receives on first login; set to empty, unknown subjects
	// are refused.
	OIDCJITRole string
	// LocalPasswordLogin (LOCAL_PASSWORD_LOGIN, default true) keeps the
	// dashboard's email+password sign-in; false leaves the configured
	// issuer as the only way in.
	LocalPasswordLogin bool
}

func Load() (Config, error) {
	privatemodeAPIKey := getEnv("PRIVATEMODE_API_KEY", "")
	privatemodeBaseURL := getEnv("PRIVATEMODE_BASE_URL", "")

	cfg := Config{
		Host:                getEnv("APP_HOST", "0.0.0.0"),
		Port:                getEnvInt("APP_PORT", 8080),
		DatabaseURL:         getEnv("DATABASE_URL", ""),
		ExtractWorkerSocket: strings.TrimSpace(getEnv("ENCLAVA_EXTRACT_WORKER_SOCKET", "")),
		DataDir:             getEnv("ENCLAVA_DATA_DIR", "./data"),
		SessionTTL:          getEnvDuration("SESSION_TTL", 12*time.Hour),
		ReadTimeout:         getEnvDuration("HTTP_READ_TIMEOUT", 30*time.Second),
		// Streaming (SSE) can exceed fixed write timeouts; prefer disabling unless you know you don't need streaming.
		WriteTimeout:            getEnvDuration("HTTP_WRITE_TIMEOUT", 0),
		IdleTimeout:             getEnvDuration("HTTP_IDLE_TIMEOUT", 60*time.Second),
		ReadHeaderTimeout:       getEnvDuration("HTTP_READ_HEADER_TIMEOUT", 10*time.Second),
		MaxUploadSizeMB:         int64(getEnvInt("MAX_UPLOAD_SIZE_MB", 15)),
		Provider:                strings.ToLower(strings.TrimSpace(getEnv("INFERENCE_PROVIDER", "privatemode"))),
		UpstreamOpenAIBaseURL:   privatemodeBaseURL,
		UpstreamOpenAIAPIKey:    privatemodeAPIKey,
		OpenAICompatibleBaseURL: strings.TrimSpace(getEnv("OPENAI_COMPATIBLE_BASE_URL", privatemodeBaseURL)),
		OpenAICompatibleAPIKey:  strings.TrimSpace(getEnv("OPENAI_COMPATIBLE_API_KEY", privatemodeAPIKey)),
		RedPillBaseURL:          strings.TrimSpace(getEnv("REDPILL_BASE_URL", "")),
		RedPillAPIKey:           strings.TrimSpace(getEnv("REDPILL_API_KEY", "")),
		UpstreamTimeout:         getEnvDuration("PRIVATEMODE_TIMEOUT", 120*time.Second),
		ProviderProbeInterval:   getEnvDuration("PROVIDER_PROBE_INTERVAL", 5*time.Second),
		ProviderProbeTimeout:    getEnvDuration("PROVIDER_PROBE_TIMEOUT", 10*time.Second),
		ProviderModelCacheTTL:   getEnvDuration("PROVIDER_MODEL_CACHE_TTL", 5*time.Minute),
		QdrantURL:               strings.TrimSpace(getEnv("QDRANT_URL", "http://localhost:6333")),
		DefaultEmbeddingModel:   strings.TrimSpace(getEnv("DEFAULT_EMBEDDING_MODEL", "qwen3-embedding-4b")),
		ConnectorSyncInterval:   getEnvDuration("CONNECTOR_SYNC_INTERVAL", 0),
		JobTimeout:              2 * time.Hour,
		JobRetention:            30 * 24 * time.Hour,
		UtilityModel:            strings.TrimSpace(getEnv("UTILITY_MODEL", "")),
		IndexRetirementSoak:     24 * time.Hour,
		MetricsToken:            getEnv("METRICS_TOKEN", ""),
		MetricsAuthDisabled:     getEnvBool("METRICS_AUTH_DISABLED", false),
		TinfoilAPIKey:           getEnv("TINFOIL_API_KEY", ""),
		TinfoilEnclave:          getEnv("TINFOIL_ENCLAVE", ""),
		TinfoilRepo:             getEnv("TINFOIL_REPO", ""),
		TinfoilVerifyAtStart:    getEnvBool("TINFOIL_VERIFY_AT_START", true),
		TinfoilVerifyPerCall:    getEnvBool("TINFOIL_VERIFY_PER_CALL", false),
		TinfoilVerifyMaxAge:     getEnvDuration("TINFOIL_VERIFY_MAX_AGE", 10*time.Minute),
		APIKeyHashAlgo:          getEnv("API_KEY_HASH_ALGO", "sha256"),
		APIKeyPepper:            getEnv("API_KEY_PEPPER", ""),
		APIKeyPrefix:            getEnv("API_KEY_PREFIX", "enc_"),
		CORSAllowedOrigins:      getEnvList("CORS_ALLOWED_ORIGINS"),
		TrustProxyHeaders:       getEnvBool("TRUST_PROXY_HEADERS", false),
		SessionTenantSlug:       strings.TrimSpace(getEnv("SESSION_TENANT_SLUG", "bootstrap")),

		InferenceMaxActive:              getEnvInt("INFERENCE_MAX_ACTIVE", 32),
		InferenceMaxQueued:              getEnvInt("INFERENCE_MAX_QUEUED", 128),
		InferencePerTenant:              getEnvInt("INFERENCE_PER_TENANT", 0),
		InferenceManageActive:           getEnvInt("INFERENCE_MANAGE_ACTIVE", 8),
		InferenceManageQueued:           getEnvInt("INFERENCE_MANAGE_QUEUED", 64),
		InferenceFanOutActive:           getEnvInt("INFERENCE_FANOUT_ACTIVE", 8),
		InferenceFanOutQueued:           getEnvInt("INFERENCE_FANOUT_QUEUED", 256),
		InferenceMaxInflight:            getEnvInt("INFERENCE_MAX_INFLIGHT", 64),
		InferenceMaxHTTPQueue:           getEnvInt("INFERENCE_MAX_HTTP_QUEUE", 128),
		InferenceMaxBodyBytes:           getEnvInt64("INFERENCE_MAX_BODY_BYTES", 256<<20),
		InferenceDefaultMaxOutputTokens: getEnvInt64("INFERENCE_DEFAULT_MAX_OUTPUT_TOKENS", 16384),
		ExtractMaxOutputTokens:          getEnvInt64("EXTRACT_MAX_OUTPUT_TOKENS", 0),
	}
	for name, target := range map[string]*time.Duration{
		"JOB_TIMEOUT":             &cfg.JobTimeout,
		"JOB_RETENTION":           &cfg.JobRetention,
		"INDEX_RETIREMENT_SOAK":   &cfg.IndexRetirementSoak,
		"EXTRACT_WORKER_MAX_WAIT": &cfg.ExtractWorkerMaxWait,
	} {
		if raw := os.Getenv(name); raw != "" {
			value, err := time.ParseDuration(raw)
			if err != nil || value < 0 {
				return Config{}, fmt.Errorf("%s must be a non-negative duration", name)
			}
			*target = value
		}
	}
	if cfg.ExtractWorkerMaxWait == 0 {
		cfg.ExtractWorkerMaxWait = 24 * time.Hour
	}
	if raw := os.Getenv("METRICS_AUTH_DISABLED"); raw != "" {
		if _, err := strconv.ParseBool(raw); err != nil {
			return Config{}, fmt.Errorf("METRICS_AUTH_DISABLED must be a boolean")
		}
	}
	if raw := os.Getenv("SEED_MODEL_PRICES"); raw != "" {
		seed, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("SEED_MODEL_PRICES must be a boolean")
		}
		cfg.SeedModelPrices = seed
	}
	cfg.ModelRates = strings.TrimSpace(os.Getenv("MODEL_RATES"))
	// The PRIVATEMODE_* fallback covers the OPENAI_COMPATIBLE_* pair only as
	// a whole: pairing one explicit value with the other provider's key or
	// origin would send a credential to the wrong host.
	if (os.Getenv("OPENAI_COMPATIBLE_BASE_URL") == "") != (os.Getenv("OPENAI_COMPATIBLE_API_KEY") == "") {
		cfg.OpenAICompatibleBaseURL = strings.TrimSpace(os.Getenv("OPENAI_COMPATIBLE_BASE_URL"))
		cfg.OpenAICompatibleAPIKey = strings.TrimSpace(os.Getenv("OPENAI_COMPATIBLE_API_KEY"))
	}
	if cfg.Provider == "openai" {
		cfg.Provider = "privatemode"
	}
	if cfg.SessionTenantSlug == "" {
		return Config{}, fmt.Errorf("SESSION_TENANT_SLUG must be non-empty")
	}
	// Admission bounds are process-local capacity controls: actives must be
	// positive (zero would refuse all dispatch), queue/byte/tenant bounds may
	// be zero to mean "no queue"/"no bound"/"no sublimit" respectively —
	// but they may never be negative.
	if cfg.InferenceMaxActive <= 0 || cfg.InferenceManageActive <= 0 ||
		cfg.InferenceFanOutActive <= 0 || cfg.InferenceMaxInflight <= 0 {
		return Config{}, fmt.Errorf("INFERENCE_*_ACTIVE and INFERENCE_MAX_INFLIGHT must be > 0")
	}
	if cfg.InferenceMaxQueued < 0 || cfg.InferenceManageQueued < 0 ||
		cfg.InferenceFanOutQueued < 0 || cfg.InferenceMaxHTTPQueue < 0 ||
		cfg.InferencePerTenant < 0 || cfg.InferenceMaxBodyBytes < 0 ||
		cfg.InferenceDefaultMaxOutputTokens < 0 {
		return Config{}, fmt.Errorf("INFERENCE_* queue/byte/tenant limits must be >= 0")
	}
	if cfg.ExtractMaxOutputTokens < 0 || cfg.ExtractMaxOutputTokens > 32768 {
		return Config{}, fmt.Errorf("EXTRACT_MAX_OUTPUT_TOKENS must be 0 or between 1 and 32768")
	}
	if cfg.Port <= 0 {
		return Config{}, fmt.Errorf("APP_PORT must be > 0")
	}
	if err := validatePostgresDSN(cfg.DatabaseURL); err != nil {
		return Config{}, err
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return Config{}, fmt.Errorf("ENCLAVA_DATA_DIR must be non-empty")
	}
	if cfg.SessionTTL <= 0 {
		return Config{}, fmt.Errorf("SESSION_TTL must be > 0")
	}
	if cfg.MaxUploadSizeMB <= 0 {
		return Config{}, fmt.Errorf("MAX_UPLOAD_SIZE_MB must be > 0")
	}
	if cfg.ProviderProbeInterval <= 0 {
		return Config{}, fmt.Errorf("PROVIDER_PROBE_INTERVAL must be > 0")
	}
	if cfg.ProviderProbeTimeout <= 0 {
		return Config{}, fmt.Errorf("PROVIDER_PROBE_TIMEOUT must be > 0")
	}
	if cfg.ProviderModelCacheTTL < 0 {
		return Config{}, fmt.Errorf("PROVIDER_MODEL_CACHE_TTL must be >= 0")
	}
	if cfg.QdrantURL == "" {
		return Config{}, fmt.Errorf("QDRANT_URL must be non-empty")
	}
	if cfg.DefaultEmbeddingModel == "" {
		return Config{}, fmt.Errorf("DEFAULT_EMBEDDING_MODEL must be non-empty")
	}
	// 1024 belongs to qwen3-embedding-4b (measured: same retrieval as its full
	// 2560 at 40% of the storage); other models default to full size because
	// only Matryoshka-trained ones shorten safely.
	defaultDims := 0
	if cfg.DefaultEmbeddingModel == "qwen3-embedding-4b" {
		defaultDims = 1024
	}
	cfg.DefaultEmbeddingDimensions = getEnvInt("DEFAULT_EMBEDDING_DIMENSIONS", defaultDims)
	if d := cfg.DefaultEmbeddingDimensions; d != 0 && (d < 32 || d > 8192) {
		return Config{}, fmt.Errorf("DEFAULT_EMBEDDING_DIMENSIONS must be 0 (full size) or between 32 and 8192")
	}
	if cfg.ConnectorSyncInterval < 0 {
		return Config{}, fmt.Errorf("CONNECTOR_SYNC_INTERVAL must be >= 0")
	}
	switch cfg.APIKeyHashAlgo {
	case "sha256":
	case "hmac_sha256":
		if cfg.APIKeyPepper == "" {
			return Config{}, fmt.Errorf("API_KEY_PEPPER is required when API_KEY_HASH_ALGO=hmac_sha256")
		}
	default:
		return Config{}, fmt.Errorf("API_KEY_HASH_ALGO must be one of: sha256, hmac_sha256")
	}
	if cfg.APIKeyPrefix == "" {
		return Config{}, fmt.Errorf("API_KEY_PREFIX must be non-empty")
	}

	if cfg.SessionTenantSlug == "" {
		return Config{}, fmt.Errorf("SESSION_TENANT_SLUG must be non-empty")
	}
	if cfg.Provider != "privatemode" && cfg.Provider != "tinfoil" && cfg.Provider != "openai_compatible" && cfg.Provider != "redpill" {
		return Config{}, fmt.Errorf("INFERENCE_PROVIDER must be one of: privatemode, tinfoil, openai_compatible, redpill")
	}
	if cfg.Provider == "privatemode" && strings.TrimSpace(cfg.UpstreamOpenAIAPIKey) == "" {
		return Config{}, fmt.Errorf("PRIVATEMODE_API_KEY is required when INFERENCE_PROVIDER=privatemode")
	}
	if cfg.Provider == "privatemode" && strings.TrimSpace(cfg.UpstreamOpenAIBaseURL) == "" {
		return Config{}, fmt.Errorf("PRIVATEMODE_BASE_URL is required when INFERENCE_PROVIDER=privatemode")
	}
	if cfg.Provider == "openai_compatible" && strings.TrimSpace(cfg.OpenAICompatibleAPIKey) == "" {
		return Config{}, fmt.Errorf("OPENAI_COMPATIBLE_API_KEY is required when INFERENCE_PROVIDER=openai_compatible")
	}
	if cfg.Provider == "openai_compatible" && strings.TrimSpace(cfg.OpenAICompatibleBaseURL) == "" {
		return Config{}, fmt.Errorf("OPENAI_COMPATIBLE_BASE_URL is required when INFERENCE_PROVIDER=openai_compatible")
	}
	if cfg.Provider == "redpill" && strings.TrimSpace(cfg.RedPillAPIKey) == "" {
		return Config{}, fmt.Errorf("REDPILL_API_KEY is required when INFERENCE_PROVIDER=redpill")
	}
	if cfg.Provider == "redpill" && strings.TrimSpace(cfg.RedPillBaseURL) == "" {
		return Config{}, fmt.Errorf("REDPILL_BASE_URL is required when INFERENCE_PROVIDER=redpill")
	}
	if cfg.Provider == "tinfoil" {
		if strings.TrimSpace(cfg.TinfoilAPIKey) == "" {
			return Config{}, fmt.Errorf("TINFOIL_API_KEY is required when INFERENCE_PROVIDER=tinfoil")
		}
		hasEnclave := strings.TrimSpace(cfg.TinfoilEnclave) != ""
		hasRepo := strings.TrimSpace(cfg.TinfoilRepo) != ""
		if hasEnclave != hasRepo {
			return Config{}, fmt.Errorf("TINFOIL_ENCLAVE and TINFOIL_REPO must be set together when either is set")
		}
	}

	bindings, err := parseSecretBindings(os.Getenv("SECRET_BINDINGS"))
	if err != nil {
		return Config{}, err
	}
	cfg.SecretBindings = bindings

	if raw := strings.TrimSpace(os.Getenv("ENCLAVA_SECRETS_KEY")); raw != "" {
		key, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || len(key) != 32 {
			return Config{}, fmt.Errorf("ENCLAVA_SECRETS_KEY must be 32 bytes, base64-encoded (openssl rand -base64 32)")
		}
		cfg.SecretsKey = key
	}
	if raw := strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), "/"); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.RawQuery != "" {
			return Config{}, fmt.Errorf("PUBLIC_BASE_URL must be an absolute origin such as https://enclava.example.com")
		}
		cfg.PublicBaseURL = raw
	}
	if err := loadSignIn(&cfg); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// loadSignIn reads the OIDC_* sign-in provider and LOCAL_PASSWORD_LOGIN.
// A half-configured provider and a deployment with no way to sign in both
// fail at Load instead of at the first login.
func loadSignIn(cfg *Config) error {
	cfg.OIDCIssuerURL = strings.TrimSpace(os.Getenv("OIDC_ISSUER_URL"))
	cfg.OIDCClientID = strings.TrimSpace(os.Getenv("OIDC_CLIENT_ID"))
	if os.Getenv("OIDC_CLIENT_SECRET") != "" {
		cfg.OIDCClientSecretRef = "env:OIDC_CLIENT_SECRET"
	}
	configured := cfg.OIDCIssuerURL != ""
	if configured != (cfg.OIDCClientID != "") || configured != (cfg.OIDCClientSecretRef != "") {
		return fmt.Errorf("OIDC_ISSUER_URL, OIDC_CLIENT_ID and OIDC_CLIENT_SECRET must be set together")
	}
	if configured {
		u, err := url.Parse(cfg.OIDCIssuerURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("OIDC_ISSUER_URL must be an absolute URL such as https://id.example.com")
		}
	}
	// The dashboard routes only /auth/oidc/.../callback to the callback handler.
	cfg.OIDCRedirectPath = strings.TrimSpace(getEnv("OIDC_REDIRECT_PATH", "/auth/oidc/"+auth.EnvOIDCProviderID+"/callback"))
	if !strings.HasPrefix(cfg.OIDCRedirectPath, "/auth/oidc/") || !strings.HasSuffix(cfg.OIDCRedirectPath, "/callback") {
		return fmt.Errorf("OIDC_REDIRECT_PATH must have the form /auth/oidc/<name>/callback")
	}
	cfg.OIDCAdminSubjects = getEnvList("OIDC_ADMIN_SUBJECTS")
	// Set-but-empty is a value here (refuse unknown subjects), so getEnv's
	// empty-means-default does not fit.
	cfg.OIDCJITRole = "member"
	if raw, ok := os.LookupEnv("OIDC_JIT_ROLE"); ok {
		cfg.OIDCJITRole = strings.TrimSpace(raw)
	}
	cfg.LocalPasswordLogin = true
	if raw := os.Getenv("LOCAL_PASSWORD_LOGIN"); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return fmt.Errorf("LOCAL_PASSWORD_LOGIN must be a boolean")
		}
		cfg.LocalPasswordLogin = enabled
	}
	if !cfg.LocalPasswordLogin && !configured {
		return fmt.Errorf("LOCAL_PASSWORD_LOGIN=false requires OIDC_ISSUER_URL, OIDC_CLIENT_ID and OIDC_CLIENT_SECRET")
	}
	return nil
}

// parseSecretBindings decodes the SECRET_BINDINGS list. Format:
// ref_id|tenant_id|purpose|origins|env_name entries separated by ';',
// origins comma-separated. The resolver re-validates everything; the checks
// here reject structurally malformed entries and reserved names at Load so
// bad operator configuration fails before dispatch. The error text never
// includes secret values (there are none in this variable).
func parseSecretBindings(raw string) ([]auth.SecretBinding, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []auth.SecretBinding
	seen := make(map[string]struct{})
	for _, entry := range strings.Split(raw, ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return nil, fmt.Errorf("SECRET_BINDINGS contains an empty entry")
		}
		fields := strings.Split(entry, "|")
		if len(fields) != 5 {
			return nil, fmt.Errorf("SECRET_BINDINGS entry must have the form ref_id|tenant_id|purpose|origins|env_name")
		}
		b := auth.SecretBinding{
			RefID:    strings.TrimSpace(fields[0]),
			TenantID: strings.TrimSpace(fields[1]),
			Purpose:  strings.TrimSpace(fields[2]),
			EnvName:  strings.TrimSpace(fields[4]),
		}
		if b.RefID == "" || b.TenantID == "" {
			return nil, fmt.Errorf("SECRET_BINDINGS entry requires a reference id and tenant id")
		}
		switch b.Purpose {
		case auth.SecretPurposeInference, auth.SecretPurposeConnector,
			auth.SecretPurposeMCP, auth.SecretPurposeEmbeddings:
		default:
			return nil, fmt.Errorf("SECRET_BINDINGS entry has unknown purpose %q", b.Purpose)
		}
		if strings.HasPrefix(b.RefID, "env:") {
			return nil, fmt.Errorf("SECRET_BINDINGS reference ids are opaque; %q is reserved", "env:")
		}
		for _, o := range strings.Split(fields[3], ",") {
			o = strings.TrimSpace(o)
			if o == "" {
				return nil, fmt.Errorf("SECRET_BINDINGS entry has an empty origin")
			}
			if _, err := auth.CanonicalizeSecretOrigin(o); err != nil {
				return nil, fmt.Errorf("SECRET_BINDINGS entry has a malformed origin")
			}
			b.Origins = append(b.Origins, o)
		}
		key := b.TenantID + "\x00" + b.Purpose + "\x00" + b.RefID
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("SECRET_BINDINGS contains a duplicate binding")
		}
		seen[key] = struct{}{}
		out = append(out, b)
	}
	return out, nil
}

func (c Config) Addr() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

func (c Config) MaxUploadBytes() int64 {
	return c.MaxUploadSizeMB * 1024 * 1024
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		log.Printf("warning: invalid value %q for %s, using default %d", v, key, fallback) //nolint:gosec // operator-set env value in a startup warning, not a trust boundary
		return fallback
	}
	return i
}

func getEnvInt64(key string, fallback int64) int64 {
	return int64(getEnvInt(key, int(fallback)))
}
func getEnvDuration(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("warning: invalid duration %q for %s, using default %v", v, key, fallback) //nolint:gosec // operator-set env value in a startup warning, not a trust boundary
		return fallback
	}
	return d
}

func getEnvList(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

func getEnvBool(key string, fallback bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return parsed
}

// validatePostgresDSN fails closed on anything that is not a PostgreSQL DSN:
// only postgres://, postgresql:// or key=value connection strings pass;
// postgres.Open re-checks the same rule before opening the pool.
func validatePostgresDSN(dsn string) error {
	v := strings.TrimSpace(dsn)
	if v == "" {
		return fmt.Errorf("DATABASE_URL must be a PostgreSQL DSN (postgres://, postgresql:// or key=value); got empty")
	}
	if strings.HasPrefix(v, "postgres://") || strings.HasPrefix(v, "postgresql://") {
		return nil
	}
	if strings.HasPrefix(v, "file:") || strings.HasSuffix(v, ".db") || strings.ContainsAny(v, "/\\") {
		return fmt.Errorf("DATABASE_URL must be a PostgreSQL DSN (postgres://, postgresql:// or key=value); got %q", dsn)
	}
	if !strings.Contains(v, "=") {
		return fmt.Errorf("DATABASE_URL must be a PostgreSQL DSN (postgres://, postgresql:// or key=value); got %q", dsn)
	}
	return nil
}
