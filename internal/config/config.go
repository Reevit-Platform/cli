// Package config stores the CLI's credentials and defaults in
// ~/.config/reevit/config.json (0600). Environment variables override the
// file so CI and one-off invocations never need to write to disk.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type Config struct {
	APIKey  string `json:"api_key"`
	BaseURL string `json:"base_url,omitempty"`
	Mode    string `json:"mode,omitempty"`
	// OrgID is recorded by the browser login flow; SDK constructors need it
	// alongside the key, so `reevit init` writes it into project env files.
	OrgID   string `json:"org_id,omitempty"`
	OrgName string `json:"org_name,omitempty"`
	// TelemetryID is a random per-install UUID for anonymous usage events —
	// minted on first use alongside the one-time notice, never derived from
	// hardware or user identifiers. See internal/telemetry.
	TelemetryID string `json:"telemetry_id,omitempty"`

	// UnknownKeys lists keys found in the config file that the CLI does not
	// recognise. It is diagnostic output, not a setting: `json:"-"` keeps it
	// out of both directions of serialisation, and it rides on the struct so
	// the twelve call sites of Load/LoadFile do not each need a new return
	// value. cmd.PersistentPreRunE reports it once per run.
	UnknownKeys []string `json:"-"`
}

// knownKeys is every key LoadFile accepts: the json tags on Config, plus the
// aliases below. Kept as a literal rather than derived by reflection so that
// adding a field to Config is a deliberate decision here too — and
// TestKnownKeysCoversEveryConfigField fails loudly if the two drift apart.
var knownKeys = map[string]bool{
	"api_key":      true,
	"base_url":     true,
	"mode":         true,
	"org_id":       true,
	"org_name":     true,
	"telemetry_id": true,
	"api_url":      true, // alias, see aliasBaseURL
}

// aliasBaseURL is the key we accept as a second spelling of base_url.
//
// The CLI names this one setting three ways: the file field is base_url, the
// environment override is REEVIT_API_URL, and the client's own connection
// error tells the user to "check your connection or REEVIT_API_URL". Someone
// following that message writes api_url into the file. encoding/json ignores
// unknown keys, so BaseURL stayed empty and Load substituted the PRODUCTION
// default — silently sending traffic meant for a local stub to
// api.reevit.io. That happened twice during the Round 3 CLI work.
//
// Failing open toward the live API is the worst available reading of a typo,
// so accept the spelling the tool itself teaches.
const aliasBaseURL = "api_url"

const (
	DefaultBaseURL = "https://api.reevit.io"
	DefaultMode    = "test"
)

func path() (string, error) {
	if custom := os.Getenv("REEVIT_CONFIG"); custom != "" {
		return custom, nil
	}

	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve config dir: %w", err)
	}

	return filepath.Join(dir, "reevit", "config.json"), nil
}

// LoadFile returns only what is on disk — no env overlay, no defaults. A
// missing file yields the zero Config. Anything that writes the file back
// must start here rather than from Load, or it persists env-supplied values.
func LoadFile() (Config, error) {
	var cfg Config

	p, err := path()
	if err != nil {
		return cfg, err
	}

	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}

	if err != nil {
		return cfg, fmt.Errorf("read %s: %w", p, err)
	}

	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", p, err)
	}

	// Re-read the same bytes as a flat object to see what was actually
	// written, which the struct decode cannot tell us: encoding/json drops
	// keys it does not know without a word.
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		// A non-object document. The struct decode above would already have
		// failed, so this is unreachable in practice; return what we have
		// rather than inventing a second error for the same file.
		return cfg, nil
	}

	if cfg.BaseURL == "" {
		if v, ok := probe[aliasBaseURL]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil {
				cfg.BaseURL = strings.TrimSpace(s)
			}
		}
	}

	for key := range probe {
		if !knownKeys[key] {
			cfg.UnknownKeys = append(cfg.UnknownKeys, key)
		}
	}

	// Map iteration is random and this string reaches the user's terminal.
	sort.Strings(cfg.UnknownKeys)

	return cfg, nil
}

// Load returns the effective config: file values overridden by env vars.
// A missing file is fine as long as REEVIT_API_KEY is set.
func Load() (Config, error) {
	cfg, err := LoadFile()
	if err != nil {
		return cfg, err
	}

	if v := strings.TrimSpace(os.Getenv("REEVIT_API_KEY")); v != "" {
		cfg.APIKey = v
	}

	if v := strings.TrimSpace(os.Getenv("REEVIT_API_URL")); v != "" {
		cfg.BaseURL = v
	}

	if v := strings.TrimSpace(os.Getenv("REEVIT_MODE")); v != "" {
		cfg.Mode = v
	}

	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}

	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")

	if err := ValidateBaseURL(cfg.BaseURL); err != nil {
		return cfg, err
	}

	// The key decides the mode. The backend resolves an API-key principal's
	// mode from the key itself and ignores X-Reevit-Mode (it is only read for
	// session principals), so a file or env value that disagrees is a lie the
	// CLI would otherwise print back at the user.
	if keyMode, ok := ModeFromKey(cfg.APIKey); ok {
		if cfg.Mode != "" && cfg.Mode != keyMode {
			return cfg, fmt.Errorf(
				"REEVIT_MODE is %q but the API key is a %s key — mode is determined by the key; unset REEVIT_MODE or use a matching key",
				cfg.Mode, keyMode)
		}

		cfg.Mode = keyMode
	}

	if cfg.Mode == "" {
		cfg.Mode = DefaultMode
	}

	if cfg.Mode != "test" && cfg.Mode != "live" {
		return cfg, fmt.Errorf(`mode must be "test" or "live", got %q`, cfg.Mode)
	}

	return cfg, nil
}

// ValidateBaseURL checks the API base URL before a key is sent to it.
//
// Every request carries the API key in a header, so this setting decides who
// receives the key. It exists for local development and staging; unchecked, a
// typo in REEVIT_API_URL or in the config file sends a live key over plain
// http, or to a URL with someone's credentials embedded in it.
//
// Plain http is accepted for loopback hosts only, where there is no network to
// read it from. Credentials, a query string and a fragment are refused: none
// of them mean anything in a base URL.
func ValidateBaseURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("the API URL %q is not a URL — check REEVIT_API_URL and base_url in your config", redactURL(raw))
	}

	if parsed.User != nil {
		return errors.New("the API URL must not contain a username or password — check REEVIT_API_URL and base_url in your config")
	}

	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("the API URL must not contain a query string or fragment — check REEVIT_API_URL and base_url in your config")
	}

	switch {
	case parsed.Scheme == "https":
		return nil
	case parsed.Scheme == "http" && IsLoopbackHost(parsed.Hostname()):
		return nil
	}

	return fmt.Errorf(
		"the API URL must use https (got %s://%s) — plain http is allowed for localhost only, because your API key is sent with every request",
		parsed.Scheme, parsed.Host)
}

// IsLoopbackHost reports whether host is this machine: localhost, or a
// loopback IP literal. A name that merely starts with "localhost" is not.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// redactURL drops anything after the scheme and host from a string that did
// not parse, so an error message cannot echo a credential back.
func redactURL(raw string) string {
	if at := strings.LastIndex(raw, "@"); at >= 0 {
		return "…" + raw[at:]
	}

	return raw
}

// ModeFromKey reports the mode a Reevit API key belongs to, mirroring the rule
// the backend and the MCP server already use: pfk_live_… is live, pfk_test_…
// is test. Keys with any other shape return ok=false so non-standard or
// legacy keys keep whatever the file or environment says.
func ModeFromKey(key string) (string, bool) {
	switch {
	case strings.HasPrefix(key, "pfk_live_"):
		return "live", true
	case strings.HasPrefix(key, "pfk_test_"):
		return "test", true
	default:
		return "", false
	}
}

// SaveTelemetryID persists just the anonymous install id, leaving every other
// field as it is on disk.
//
// It deliberately re-reads the file instead of taking a Config from the
// caller: Load overlays REEVIT_API_KEY / REEVIT_API_URL / REEVIT_MODE onto
// what it returns, so saving a Load result would write an env-supplied
// credential to disk. A CI-only or shell-local key must stay ephemeral, and
// minting an analytics id is no reason to make it permanent.
func SaveTelemetryID(id string) (string, error) {
	cfg, err := LoadFile()
	if err != nil {
		return "", err
	}

	cfg.TelemetryID = id

	return Save(cfg)
}

// Save writes the config file with owner-only permissions.
//
// The Config must come from LoadFile or from an explicit assignment (as the
// login flows do) — never straight from Load, whose env overlay would be
// persisted. See SaveTelemetryID.
func Save(cfg Config) (string, error) {
	p, err := path()
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", fmt.Errorf("create config dir: %w", err)
	}

	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode config: %w", err)
	}

	if err := os.WriteFile(p, raw, 0o600); err != nil {
		return "", fmt.Errorf("write %s: %w", p, err)
	}

	// WriteFile's mode only applies when it creates the file. A config that
	// already existed with wider permissions (an older version, a restored
	// backup, a hand-made file) would keep them with the key now inside.
	if err := os.Chmod(p, 0o600); err != nil {
		return "", fmt.Errorf("restrict %s: %w", p, err)
	}

	return p, nil
}
