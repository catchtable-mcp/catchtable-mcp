package config

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config holds runtime configuration for the sniper engine and MCP server.
type Config struct {
	TLS     TLSConfig     `yaml:"tls"`
	Clock   ClockConfig   `yaml:"clock"`
	Sniper  SniperConfig  `yaml:"sniper"`
	Notify  NotifyConfig  `yaml:"notify"`
	Captcha CaptchaConfig `yaml:"captcha"`

	// Environment-driven runtime fields (never logged in plaintext).
	MCPTransport            string `yaml:"-"`
	MCPHTTPAddr             string `yaml:"-"`
	MCPAuthToken            string `yaml:"-"`
	DatabaseURL             string `yaml:"-"`
	CatchTableCookie        string `yaml:"-"`
	CatchTableAuthorization string `yaml:"-"`
	CatchTableDeviceID      string `yaml:"-"`
	WebhookURL              string `yaml:"-"`
	TelegramBotToken        string `yaml:"-"`
	TelegramChatID          string `yaml:"-"`
	LogLevel                string `yaml:"-"`
}

// TLSConfig configures tls-client fingerprinting and Keep-Alive behavior.
type TLSConfig struct {
	ClientProfile      string `yaml:"client_profile"`
	TimeoutMS          int    `yaml:"timeout_ms"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
	KeepAlive          bool   `yaml:"keep_alive"`
}

// ClockConfig configures RTT/2 server clock calibration.
type ClockConfig struct {
	Samples          int `yaml:"samples"`
	SampleIntervalMS int `yaml:"sample_interval_ms"`
}

// SniperConfig configures timing, GC guard, and retry bounds.
type SniperConfig struct {
	SessionPrecheckLeadSec int `yaml:"session_precheck_lead_sec"`
	PrepareLeadSec         int `yaml:"prepare_lead_sec"`
	PrewarmLeadMS          int `yaml:"prewarm_lead_ms"`
	GCFreezeLeadMS         int `yaml:"gc_freeze_lead_ms"`
	SpinWaitThresholdMS    int `yaml:"spin_wait_threshold_ms"`
	DefaultLeadTimeMS      int `yaml:"default_lead_time_ms"`
	MaxAttempts            int `yaml:"max_attempts"`
	EarlyRetryLimit        int `yaml:"early_retry_limit"`
	EarlyRetryIntervalMS   int `yaml:"early_retry_interval_ms"`
	HotWindowMS            int `yaml:"hot_window_ms"`
}

// NotifyConfig configures webhook delivery.
type NotifyConfig struct {
	Provider  string `yaml:"provider"`
	TimeoutMS int    `yaml:"timeout_ms"`
}

// CaptchaConfig configures the Cloudflare Turnstile / anti-bot solver.
type CaptchaConfig struct {
	Enabled      bool   `yaml:"enabled"`
	SolverScript string `yaml:"solver_script"`
	PythonBin    string `yaml:"python_bin"`
	TimeoutMS    int    `yaml:"timeout_ms"`
	SiteKey      string `yaml:"sitekey"`
}

// EndpointsConfig holds API endpoint templates loaded from endpoints.yaml.
type EndpointsConfig struct {
	BaseURL        string            `yaml:"base_url"`
	HeaderOrder    []string          `yaml:"header_order"`
	DefaultHeaders map[string]string `yaml:"default_headers"`
	Endpoints      EndpointSet       `yaml:"endpoints"`
}

// EndpointSet groups all pluggable CatchTable endpoint definitions.
type EndpointSet struct {
	ClockProbe        ClockProbeEndpoint          `yaml:"clock_probe"`
	CheckSession      CheckSessionEndpoint        `yaml:"check_session"`
	SearchRestaurants SearchRestaurantsEndpoint   `yaml:"search_restaurants"`
	ResolveShop       ResolveShopEndpoint         `yaml:"resolve_shop"`
	HoldSlot          HoldSlotEndpoint            `yaml:"hold_slot"`
	HoldModes         map[string]HoldSlotEndpoint `yaml:"hold_modes"`
	ConfirmSlot       ConfirmSlotEndpoint         `yaml:"confirm_slot"`
}

// ConfirmSlotEndpoint defines an optional post-hold confirmation endpoint (e.g. 0-deposit reservations).
type ConfirmSlotEndpoint struct {
	Enabled                bool               `yaml:"enabled"`
	PreConfirm             PreConfirmEndpoint `yaml:"pre_confirm"`
	Method                 string             `yaml:"method"`
	Path                   string             `yaml:"path"`
	BodyTemplate           string             `yaml:"body_template"`
	ReservationIDJSONField string             `yaml:"reservation_id_json_field"`
}

// PreConfirmEndpoint defines an optional step run before confirm_slot (e.g. form/token fetch).
type PreConfirmEndpoint struct {
	Enabled             bool              `yaml:"enabled"`
	Method              string            `yaml:"method"`
	Path                string            `yaml:"path"`
	BodyTemplate        string            `yaml:"body_template"`
	ExtractFields       map[string]string `yaml:"extract_fields"`
	PrecautionJSONField string            `yaml:"precaution_json_field"`
}

// ResolveShopEndpoint defines optional shop slug -> internal shopRef/name resolution.
type ResolveShopEndpoint struct {
	Method        string `yaml:"method"`
	PathTemplate  string `yaml:"path_template"`
	ShopIDField   string `yaml:"shop_id_field"`
	ShopNameField string `yaml:"shop_name_field"`
}

// ClockProbeEndpoint defines the lightweight endpoint used for RTT/clock sync and pre-warming.
type ClockProbeEndpoint struct {
	Method              string `yaml:"method"`
	Path                string `yaml:"path"`
	ServerTimeJSONField string `yaml:"server_time_json_field"`
}

// CheckSessionEndpoint defines session validation mapping.
type CheckSessionEndpoint struct {
	Method             string `yaml:"method"`
	Path               string `yaml:"path"`
	ValidJSONField     string `yaml:"valid_json_field"`
	UserLabelJSONField string `yaml:"user_label_json_field"`
}

// SearchRestaurantsEndpoint defines restaurant search mapping.
type SearchRestaurantsEndpoint struct {
	Method          string `yaml:"method"`
	Path            string `yaml:"path"`
	QueryParam      string `yaml:"query_param"`
	ItemsJSONField  string `yaml:"items_json_field"`
	ShopIDField     string `yaml:"shop_id_field"`
	ShopNameField   string `yaml:"shop_name_field"`
	OpenPolicyField string `yaml:"open_policy_field"`
}

// HoldSlotEndpoint defines reservation hold request/response mapping.
type HoldSlotEndpoint struct {
	Method                string            `yaml:"method"`
	Path                  string            `yaml:"path"`
	BodyTemplate          string            `yaml:"body_template"`
	ResponseCodeJSONField string            `yaml:"response_code_json_field"`
	HoldIDJSONField       string            `yaml:"hold_id_json_field"`
	PaymentURLJSONField   string            `yaml:"payment_url_json_field"`
	PaymentURLTemplate    string            `yaml:"payment_url_template"`
	ExpiresAtJSONField    string            `yaml:"expires_at_json_field"`
	Resp2JSONField        string            `yaml:"resp2_json_field"`
	StatusCodes           HoldStatusMapping `yaml:"status_codes"`
}

// HoldStatusMapping maps provider response codes to sniper state transitions.
type HoldStatusMapping struct {
	Held           []string `yaml:"held"`
	NotOpenYet     []string `yaml:"not_open_yet"`
	SoldOut        []string `yaml:"sold_out"`
	SessionExpired []string `yaml:"session_expired"`
}

// DefaultConfig returns a Config populated with safe production defaults.
func DefaultConfig() Config {
	return Config{
		TLS: TLSConfig{
			ClientProfile: "safari_ios_18_0",
			TimeoutMS:     5000,
			KeepAlive:     true,
		},
		Clock: ClockConfig{
			Samples:          5,
			SampleIntervalMS: 150,
		},
		Sniper: SniperConfig{
			SessionPrecheckLeadSec: 1800,
			PrepareLeadSec:         30,
			PrewarmLeadMS:          2500,
			GCFreezeLeadMS:         1500,
			SpinWaitThresholdMS:    20,
			DefaultLeadTimeMS:      5,
			MaxAttempts:            12,
			EarlyRetryLimit:        5,
			EarlyRetryIntervalMS:   20,
			HotWindowMS:            5000,
		},
		Notify: NotifyConfig{
			Provider:  "none",
			TimeoutMS: 5000,
		},
		Captcha: CaptchaConfig{
			Enabled:      true,
			SolverScript: "scripts/solve_turnstile.py",
			PythonBin:    "python3",
			TimeoutMS:    45000,
		},
		MCPTransport: "http",
		MCPHTTPAddr:  ":8080",
		LogLevel:     "info",
	}
}

// LoadDotEnv loads KEY=VALUE pairs from a .env file into the process
// environment when the variable is not already set. Values are taken verbatim
// after the first '=' so cookies containing spaces/semicolons work safely.
func LoadDotEnv(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 {
			if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
				value = value[1 : len(value)-1]
			}
		}
		_ = os.Setenv(key, value)
	}
}

// LoadConfig reads config.yaml (if path is non-empty and exists) and overlays environment variables.
func LoadConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read config %q: %w", path, err)
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parse config %q: %w", path, err)
		}
	}

	if v := strings.TrimSpace(os.Getenv("MCP_TRANSPORT")); v != "" {
		cfg.MCPTransport = strings.ToLower(v)
	}
	if v := strings.TrimSpace(os.Getenv("MCP_HTTP_ADDR")); v != "" {
		cfg.MCPHTTPAddr = v
	}
	cfg.MCPAuthToken = os.Getenv("MCP_AUTH_TOKEN")
	cfg.DatabaseURL = os.Getenv("DATABASE_URL")
	cfg.CatchTableCookie = os.Getenv("CATCHTABLE_COOKIE")
	cfg.CatchTableAuthorization = os.Getenv("CATCHTABLE_AUTHORIZATION")
	cfg.CatchTableDeviceID = os.Getenv("CATCHTABLE_DEVICE_ID")
	cfg.WebhookURL = os.Getenv("WEBHOOK_URL")
	cfg.TelegramBotToken = os.Getenv("TELEGRAM_BOT_TOKEN")
	cfg.TelegramChatID = os.Getenv("TELEGRAM_CHAT_ID")
	if v := strings.TrimSpace(os.Getenv("LOG_LEVEL")); v != "" {
		cfg.LogLevel = strings.ToLower(v)
	}
	if v := strings.TrimSpace(os.Getenv("CAPTCHA_SOLVER_ENABLED")); v != "" {
		cfg.Captcha.Enabled = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
	}
	if v := strings.TrimSpace(os.Getenv("CAPTCHA_SOLVER_SCRIPT")); v != "" {
		cfg.Captcha.SolverScript = v
	}
	if v := strings.TrimSpace(os.Getenv("CAPTCHA_SOLVER_PYTHON")); v != "" {
		cfg.Captcha.PythonBin = v
	}
	if v := strings.TrimSpace(os.Getenv("CAPTCHA_SOLVER_TIMEOUT_MS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.Captcha.TimeoutMS = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("CAPTCHA_TURNSTILE_SITEKEY")); v != "" {
		cfg.Captcha.SiteKey = v
	}

	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Validate checks basic config invariants.
func (c Config) Validate() error {
	if c.MCPTransport != "http" && c.MCPTransport != "stdio" {
		return fmt.Errorf("invalid MCP_TRANSPORT %q: must be 'http' or 'stdio'", c.MCPTransport)
	}
	if c.Sniper.MaxAttempts <= 0 {
		return fmt.Errorf("sniper.max_attempts must be > 0")
	}
	if c.Clock.Samples <= 0 {
		return fmt.Errorf("clock.samples must be > 0")
	}
	return nil
}

// LoadEndpoints reads and validates the pluggable API endpoints YAML file.
func LoadEndpoints(path string) (EndpointsConfig, error) {
	var ep EndpointsConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return ep, fmt.Errorf("read endpoints %q: %w", path, err)
	}
	if err := yaml.Unmarshal(data, &ep); err != nil {
		return ep, fmt.Errorf("parse endpoints %q: %w", path, err)
	}
	ep.BaseURL = strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")
	if ep.BaseURL == "" {
		return ep, fmt.Errorf("endpoints.base_url must not be empty")
	}
	return ep, nil
}

// MaskSecret masks a sensitive token/cookie so only prefix and suffix remain visible.
func MaskSecret(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "****" + s[len(s)-4:]
}

// MaskDSN masks any password embedded in a PostgreSQL connection URL.
func MaskDSN(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil {
		return MaskSecret(dsn)
	}
	if _, hasPass := u.User.Password(); !hasPass {
		return dsn
	}
	u.User = url.UserPassword(u.User.Username(), "****")
	return u.String()
}

// SanitizeText replaces any known secret values in s with "****".
func SanitizeText(s string, secrets ...string) string {
	out := s
	for _, sec := range secrets {
		if sec != "" {
			out = strings.ReplaceAll(out, sec, "****")
		}
	}
	return out
}
