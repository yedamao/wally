package feishu

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/yedamao/wally/internal/channels"
)

const (
	// Name is the channel's name: its config section, routing key and
	// session key prefix.
	Name = "feishu"
	// EnvAppID overrides channels.feishu.appId.
	EnvAppID = "WALLY_FEISHU_APP_ID"
	// EnvAppSecret overrides channels.feishu.appSecret.
	EnvAppSecret = "WALLY_FEISHU_APP_SECRET"
	// DefaultAPIBase is the Feishu Open Platform API host. International
	// Lark users can set apiBase to "https://open.larksuite.com".
	DefaultAPIBase = "https://open.feishu.cn"
	// Group policies.
	GroupPolicyMention = "mention"
	GroupPolicyOpen    = "open"
)

// Config is the channels.feishu section.
type Config struct {
	Enabled bool `json:"enabled"`
	// AppID is the Feishu app ID (e.g. "cli_..."); WALLY_FEISHU_APP_ID
	// overrides it.
	AppID string `json:"appId"`
	// AppSecret is the Feishu app secret; WALLY_FEISHU_APP_SECRET
	// overrides it.
	AppSecret string `json:"appSecret"`
	// AllowFrom lists allowed sender open_id / user_id values, or "*"
	// for everyone. Empty allows only senders approved through pairing.
	AllowFrom []string `json:"allowFrom"`
	// APIBase is the Feishu/Lark Open Platform base URL (default
	// https://open.feishu.cn).
	APIBase string `json:"apiBase"`
	// GroupPolicy is "mention" (default: in group chats, answer only
	// messages that @-mention the bot) or "open" (answer every message
	// from an allowed sender).
	GroupPolicy string `json:"groupPolicy"`
	// ReplyToMessage sends replies threaded to the triggering message_id.
	ReplyToMessage bool `json:"replyToMessage"`
}

// ParseConfig decodes a channels.feishu section, applies environment
// overrides and defaults, and validates it. Errors never contain AppSecret.
func ParseConfig(raw json.RawMessage, getenv func(string) string) (Config, error) {
	var cfg Config
	if err := channels.DecodeConfig(raw, &cfg); err != nil {
		return Config{}, err
	}
	if getenv != nil {
		if v := getenv(EnvAppID); v != "" {
			cfg.AppID = v
		}
		if v := getenv(EnvAppSecret); v != "" {
			cfg.AppSecret = v
		}
	}
	cfg.AppID = strings.TrimSpace(cfg.AppID)
	cfg.AppSecret = strings.TrimSpace(cfg.AppSecret)
	if cfg.APIBase == "" {
		cfg.APIBase = DefaultAPIBase
	}
	cfg.APIBase = strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if cfg.GroupPolicy == "" {
		cfg.GroupPolicy = GroupPolicyMention
	}
	return cfg, cfg.validate()
}

func (c Config) validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if c.AppID == "" {
		bad("appId is required (set channels.feishu.appId or %s)", EnvAppID)
	}
	if c.AppSecret == "" {
		bad("appSecret is required (set channels.feishu.appSecret or %s)", EnvAppSecret)
	}
	if u, err := url.Parse(c.APIBase); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		bad("apiBase must be an http(s) URL, got %q", c.APIBase)
	}
	if c.GroupPolicy != GroupPolicyMention && c.GroupPolicy != GroupPolicyOpen {
		bad("groupPolicy must be %q or %q, got %q", GroupPolicyMention, GroupPolicyOpen, c.GroupPolicy)
	}
	return errors.Join(errs...)
}
