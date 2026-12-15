package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the top-level application configuration.
type Config struct {
	Database DatabaseConfig `yaml:"database"`
	Ebay     EbayConfig     `yaml:"ebay"`
	AI       AIConfig       `yaml:"ai"`
	Notify   NotifyConfig   `yaml:"notify"`
	Poll     PollConfig     `yaml:"poll"`
	Watches  []WatchProfile `yaml:"watches"`
}

type DatabaseConfig struct {
	Path string `yaml:"path"`
}

type EbayConfig struct {
	ClientID      string `yaml:"client_id"`
	ClientSecret  string `yaml:"client_secret"`
	MarketplaceID string `yaml:"marketplace_id"` // e.g., EBAY_GB, EBAY_US, EBAY_DE
	Sandbox       bool   `yaml:"sandbox"`
}

type AIConfig struct {
	Provider    string  `yaml:"provider"` // gemini, ollama, none
	GeminiKey   string  `yaml:"gemini_api_key"`
	GeminiModel string  `yaml:"gemini_model"`
	OllamaURL   string  `yaml:"ollama_url"`
	OllamaModel string  `yaml:"ollama_model"`
	MaxPhotos   int     `yaml:"max_photos"`
	TimeoutSec  int     `yaml:"timeout_seconds"`
	Temperature float64 `yaml:"temperature"`
}

type NotifyConfig struct {
	DiscordWebhookURL string `yaml:"discord_webhook_url"`
	TelegramBotToken  string `yaml:"telegram_bot_token"`
	TelegramChatID    string `yaml:"telegram_chat_id"`
	NtfyURL           string `yaml:"ntfy_url"`
	NtfyTopic         string `yaml:"ntfy_topic"`
	NtfyToken         string `yaml:"ntfy_token"`
	AlertOnCaution    bool   `yaml:"alert_on_caution"`
	MaxAlertsPerWatch int    `yaml:"max_alerts_per_watch"` // Cap alerts per watch per scan (cheapest first; default 2)
}

type PollConfig struct {
	IntervalSeconds int `yaml:"interval_seconds"`
	TrendWindowDays int `yaml:"trend_window_days"`
	MinCompsForAuto int `yaml:"min_comps_for_auto_trend"`
}

// WatchProfile defines a saved search and deal/gotcha rules.
type WatchProfile struct {
	ID                   string   `yaml:"id" json:"id"`
	Name                 string   `yaml:"name" json:"name"`
	Query                string   `yaml:"query" json:"query"`
	CategoryIDs          []string `yaml:"category_ids" json:"category_ids"`
	BuyingOptions        []string `yaml:"buying_options" json:"buying_options"` // FIXED_PRICE, BEST_OFFER, AUCTION
	Conditions           []string `yaml:"conditions" json:"conditions"`         // NEW, USED, OPEN_BOX, etc.
	ExcludeKeywords      []string `yaml:"exclude_keywords" json:"exclude_keywords"`
	MaxTotalPrice        float64  `yaml:"max_total_price" json:"max_total_price"`
	TargetDealPrice      float64  `yaml:"target_deal_price" json:"target_deal_price"`             // Manual baseline until enough sold comps exist
	DealDiscountPct      float64  `yaml:"deal_discount_pct" json:"deal_discount_pct"`             // e.g. 15 means alert if >= 15% below median sold price
	EndingSoonMinutes    int      `yaml:"ending_soon_minutes" json:"ending_soon_minutes"`         // Alert on auctions ending within N minutes below max/target
	MinSellerFeedbackPct float64  `yaml:"min_seller_feedback_pct" json:"min_seller_feedback_pct"` // e.g. 98.0
	MaxPhotos            int      `yaml:"max_photos" json:"max_photos"`                           // Override AI.MaxPhotos if > 0
	GotchaPrompt         string   `yaml:"gotcha_prompt" json:"gotcha_prompt"`
	Limit                int      `yaml:"limit" json:"limit"` // Results per search query (max 200)
	Paused               bool     `yaml:"paused,omitempty" json:"paused"`
	PollIntervalMinutes  int      `yaml:"poll_interval_minutes,omitempty" json:"poll_interval_minutes"` // 0 = use global poll interval
	LastScannedAt        string   `yaml:"-" json:"last_scanned_at,omitempty"`
	AlertsEnabled        *bool    `yaml:"alerts_enabled,omitempty" json:"alerts_enabled,omitempty"`
	AlertOnBIN           *bool    `yaml:"alert_on_bin,omitempty" json:"alert_on_bin,omitempty"`
	AlertOnEndingSoon    *bool    `yaml:"alert_on_ending_soon,omitempty" json:"alert_on_ending_soon,omitempty"`
}

func (w WatchProfile) IsAlertsEnabled() bool     { return w.AlertsEnabled == nil || *w.AlertsEnabled }
func (w WatchProfile) IsAlertOnBIN() bool        { return w.AlertOnBIN == nil || *w.AlertOnBIN }
func (w WatchProfile) IsAlertOnEndingSoon() bool { return w.AlertOnEndingSoon == nil || *w.AlertOnEndingSoon }

func (p PollConfig) Interval() time.Duration {
	if p.IntervalSeconds <= 0 {
		return 10 * time.Minute
	}
	return time.Duration(p.IntervalSeconds) * time.Second
}

// Load reads YAML config from path and applies environment variable overrides.
func Load(path string) (*Config, error) {
	cfg := &Config{
		Database: DatabaseConfig{
			Path: "ebay-hunter.db",
		},
		Ebay: EbayConfig{
			MarketplaceID: "EBAY_GB",
		},
		AI: AIConfig{
			Provider:    "gemini",
			GeminiModel: "gemini-2.5-flash",
			OllamaURL:   "http://localhost:11434",
			OllamaModel: "qwen2.5vl:7b",
			MaxPhotos:   3,
			TimeoutSec:  60,
			Temperature: 0.1,
		},
		Notify: NotifyConfig{
			AlertOnCaution:    false,
			MaxAlertsPerWatch: 2,
		},
		Poll: PollConfig{
			IntervalSeconds: 600,
			TrendWindowDays: 90,
			MinCompsForAuto: 5,
		},
	}

	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %q: %w", path, err)
		}
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config %q: %w", path, err)
		}
	}

	applyEnvOverrides(cfg)

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyEnvOverrides(cfg *Config) {
	if v := os.Getenv("DB_PATH"); v != "" {
		cfg.Database.Path = v
	}
	if v := os.Getenv("EBAY_CLIENT_ID"); v != "" {
		cfg.Ebay.ClientID = v
	}
	if v := os.Getenv("EBAY_CLIENT_SECRET"); v != "" {
		cfg.Ebay.ClientSecret = v
	}
	if v := os.Getenv("EBAY_MARKETPLACE_ID"); v != "" {
		cfg.Ebay.MarketplaceID = v
	}
	if v := os.Getenv("EBAY_SANDBOX"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.Ebay.Sandbox = b
		}
	}
	if v := os.Getenv("AI_PROVIDER"); v != "" {
		cfg.AI.Provider = strings.ToLower(strings.TrimSpace(v))
	}
	if v := os.Getenv("GEMINI_API_KEY"); v != "" {
		cfg.AI.GeminiKey = v
	}
	if v := os.Getenv("GEMINI_MODEL"); v != "" {
		cfg.AI.GeminiModel = v
	}
	if v := os.Getenv("OLLAMA_URL"); v != "" {
		cfg.AI.OllamaURL = v
	}
	if v := os.Getenv("OLLAMA_MODEL"); v != "" {
		cfg.AI.OllamaModel = v
	}
	if v := os.Getenv("DISCORD_WEBHOOK_URL"); v != "" {
		cfg.Notify.DiscordWebhookURL = v
	}
	if v := os.Getenv("TELEGRAM_BOT_TOKEN"); v != "" {
		cfg.Notify.TelegramBotToken = v
	}
	if v := os.Getenv("TELEGRAM_CHAT_ID"); v != "" {
		cfg.Notify.TelegramChatID = v
	}
	if v := os.Getenv("NTFY_URL"); v != "" {
		cfg.Notify.NtfyURL = v
	}
	if v := os.Getenv("NTFY_TOPIC"); v != "" {
		cfg.Notify.NtfyTopic = v
	}
	if v := os.Getenv("NTFY_TOKEN"); v != "" {
		cfg.Notify.NtfyToken = v
	}
}

func (c *Config) Validate() error {
	if c.Database.Path == "" {
		return fmt.Errorf("database.path is required")
	}
	seen := make(map[string]bool)
	for i := range c.Watches {
		w := &c.Watches[i]
		if w.ID == "" {
			return fmt.Errorf("watches[%d].id is required", i)
		}
		if seen[w.ID] {
			return fmt.Errorf("duplicate watch id %q", w.ID)
		}
		seen[w.ID] = true
		if strings.TrimSpace(w.Query) == "" {
			return fmt.Errorf("watch %q: query is required", w.ID)
		}
		if w.Name == "" {
			w.Name = w.ID
		}
		if w.Limit <= 0 || w.Limit > 200 {
			w.Limit = 50
		}
		if w.DealDiscountPct <= 0 {
			w.DealDiscountPct = 15
		}
		if w.EndingSoonMinutes <= 0 {
			w.EndingSoonMinutes = 60
		}
		if w.MaxPhotos <= 0 {
			w.MaxPhotos = c.AI.MaxPhotos
		}
	}
	return nil
}
