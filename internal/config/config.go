// Package config loads and merges wen configuration and credentials.
// Priority: flag > env > project .wen.toml (non-security only) > ~/.wen/config.toml > defaults.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

type Model struct {
	BaseURL     string  `toml:"base_url"`
	Name        string  `toml:"name"`
	VisionName  string  `toml:"vision_name"`
	Temperature float64 `toml:"temperature"`
	MaxTokens   int     `toml:"max_tokens"`
}

type Budget struct {
	MaxSteps   int     `toml:"max_steps"`
	SoftSteps  int     `toml:"soft_steps"`
	MaxSeconds int     `toml:"max_seconds"`
	MaxTokens  int     `toml:"max_tokens"`
	MaxCost    float64 `toml:"max_cost"`
}

type Tools struct {
	ShellTimeoutMS int  `toml:"shell_timeout_ms"`
	OutputLimitKB  int  `toml:"output_limit_kb"`
	LoginShell     bool `toml:"login_shell"`
}

// Verify: v0.2 has no default verification rounds. "llm" opts into one
// independent review request; anything else (incl. legacy auto/always)
// normalizes to "off".
type Verify struct {
	Mode string `toml:"mode"` // off|llm
}

type Audit struct {
	RetainDays  int `toml:"retain_days"`
	MaxSessions int `toml:"max_sessions"`
	MaxMB       int `toml:"max_mb"`
	TrashDays   int `toml:"trash_days"`
}

type Config struct {
	Model  Model  `toml:"model"`
	Budget Budget `toml:"budget"`
	Tools  Tools  `toml:"tools"`
	Verify Verify `toml:"verify"`
	Audit  Audit  `toml:"audit"`

	// resolved at load time, not from TOML
	APIKey  string `toml:"-"`
	Home    string `toml:"-"` // ~/.wen
	Cwd     string `toml:"-"`
	GitRoot string `toml:"-"`
}

func Defaults() Config {
	return Config{
		Model: Model{
			BaseURL:     "https://api.fireworks.ai/inference/v1",
			Name:        "accounts/fireworks/models/deepseek-v4p1-flash",
			VisionName:  "accounts/fireworks/models/deepseek-v4p1-flash",
			Temperature: 0.2,
			MaxTokens:   1024,
		},
		Budget: Budget{MaxSteps: 12, SoftSteps: 8, MaxSeconds: 60, MaxTokens: 40000, MaxCost: 0.10},
		Tools:  Tools{ShellTimeoutMS: 20000, OutputLimitKB: 8, LoginShell: false},
		Verify: Verify{Mode: "off"},
		Audit:  Audit{RetainDays: 30, MaxSessions: 500, MaxMB: 200, TrashDays: 7},
	}
}

// securityKeys may never come from a project-level .wen.toml.
func isSecurityKey(k string) bool {
	switch {
	case strings.HasPrefix(k, "permission."),
		strings.HasPrefix(k, "model.base_url"),
		strings.HasPrefix(k, "model.api_key"):
		return true
	}
	return false
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		h = os.Getenv("HOME")
	}
	return filepath.Join(h, ".wen")
}

// Load merges all sources. cwd is the task working directory.
func Load(cwd string) (Config, error) {
	cfg := Defaults()
	cfg.Cwd = cwd
	cfg.Home = homeDir()

	// user config
	userPath := filepath.Join(cfg.Home, "config.toml")
	if err := mergeFile(&cfg, userPath, false); err != nil {
		return cfg, err
	}
	// project config (non-security only)
	projPath := filepath.Join(cwd, ".wen.toml")
	if err := mergeFile(&cfg, projPath, true); err != nil {
		return cfg, err
	}
	// env overrides
	if v := os.Getenv("WEN_BASE_URL"); v != "" {
		cfg.Model.BaseURL = v
	}
	if v := os.Getenv("WEN_MODEL"); v != "" {
		cfg.Model.Name = v
	}
	if v := os.Getenv("WEN_VISION_MODEL"); v != "" {
		cfg.Model.VisionName = v
	}

	// verify mode: only "llm" is meaningful in v0.2; legacy auto/always → off
	if cfg.Verify.Mode != "llm" {
		cfg.Verify.Mode = "off"
	}

	// credentials: env > ~/.wen/credentials
	cfg.APIKey = os.Getenv("WEN_API_KEY")
	if cfg.APIKey == "" {
		cfg.APIKey = readCredentials(filepath.Join(cfg.Home, "credentials"))
	}

	// git root (best effort, 20ms budget handled by caller snapshot; cheap check here)
	cfg.GitRoot = findGitRoot(cwd)
	return cfg, nil
}

func mergeFile(cfg *Config, path string, project bool) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if project {
		// decode into raw map first to strip security keys
		var raw map[string]any
		if _, err := toml.Decode(string(data), &raw); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		stripSecurity(raw, "")
		data = reencode(raw)
	}
	if _, err := toml.Decode(string(data), cfg); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func stripSecurity(m map[string]any, prefix string) {
	for k, v := range m {
		full := k
		if prefix != "" {
			full = prefix + "." + k
		}
		if isSecurityKey(full) {
			delete(m, k)
			continue
		}
		if sub, ok := v.(map[string]any); ok {
			stripSecurity(sub, full)
		}
	}
}

func reencode(m map[string]any) []byte {
	var sb strings.Builder
	_ = toml.NewEncoder(&sb).Encode(m)
	return []byte(sb.String())
}

// readCredentials accepts a raw key line, KEY=VALUE, or api_key = "..." TOML-ish.
func readCredentials(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.Index(line, "="); i >= 0 {
			line = strings.TrimSpace(line[i+1:])
		}
		line = strings.Trim(line, `"'`)
		if line != "" {
			return line
		}
	}
	return ""
}

func findGitRoot(cwd string) string {
	dir := cwd
	for {
		if st, err := os.Stat(filepath.Join(dir, ".git")); err == nil && st.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// Project returns the session scope key: git root or cwd.
func (c Config) Project() string {
	if c.GitRoot != "" {
		return c.GitRoot
	}
	return c.Cwd
}

// SaveUser writes the user config (used by wen init / wen config).
func SaveUser(cfg Config) error {
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(cfg.Home, "config.toml"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return toml.NewEncoder(f).Encode(cfg)
}

// SaveCredential writes the API key to ~/.wen/credentials with 0600.
func SaveCredential(home, key string) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(home, "credentials"), []byte(key+"\n"), 0o600)
}