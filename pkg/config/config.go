// Package config holds runtime configuration for the llm-d-responses server.
package config

import (
	"errors"
	"flag"
	"fmt"
	"os"
)

// Mode selects how the proxy stores conversation state.
type Mode string

const (
	// ModeChain stores each turn as a node linked to its parent (default).
	ModeChain Mode = "chain"
	// ModeSnapshot stores the full conversation as a snapshot per response.
	ModeSnapshot Mode = "snapshot"
)

const (
	// StorageMemory keeps all state in-process (default).
	StorageMemory = "memory"
	// StorageSQLite persists state to a SQLite file.
	StorageSQLite = "sqlite"
)

// Config is the runtime configuration loaded from flags and env vars.
type Config struct {
	ListenAddr     string
	VLLMBaseURL    string
	LogLevel       string
	Mode           Mode
	StorageBackend string
	DBPath         string
}

// Load parses command-line flags (using args, default os.Args[1:]) layered on
// top of environment variable defaults. Env vars: LLM_D_LISTEN_ADDR,
// LLM_D_VLLM_BASE_URL, LLM_D_LOG_LEVEL, LLM_D_MODE, LLM_D_STORAGE, LLM_D_DB_PATH.
func Load(args []string) (*Config, error) {
	cfg := &Config{
		ListenAddr:     envOr("LLM_D_LISTEN_ADDR", ":8080"),
		VLLMBaseURL:    envOr("LLM_D_VLLM_BASE_URL", ""),
		LogLevel:       envOr("LLM_D_LOG_LEVEL", "info"),
		Mode:           Mode(envOr("LLM_D_MODE", string(ModeChain))),
		StorageBackend: envOr("LLM_D_STORAGE", StorageMemory),
		DBPath:         envOr("LLM_D_DB_PATH", "llm-d-responses.db"),
	}

	var mode, storage string
	fs := flag.NewFlagSet("llm-d-responses", flag.ContinueOnError)
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "address to listen on (e.g. :8080)")
	fs.StringVar(&cfg.VLLMBaseURL, "vllm-base-url", cfg.VLLMBaseURL, "vLLM base URL (e.g. http://vllm:8000)")
	fs.StringVar(&cfg.LogLevel, "log-level", cfg.LogLevel, "log level: trace|debug|info|warn|error")
	fs.StringVar(&mode, "mode", string(cfg.Mode), "conversation storage mode: chain|snapshot")
	fs.StringVar(&storage, "storage", cfg.StorageBackend, "storage backend: memory|sqlite")
	fs.StringVar(&cfg.DBPath, "db-path", cfg.DBPath, "SQLite database file path (used when --storage=sqlite)")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	cfg.Mode = Mode(mode)
	cfg.StorageBackend = storage

	if cfg.VLLMBaseURL == "" {
		return nil, errors.New("Failed to load config: vllm-base-url (or LLM_D_VLLM_BASE_URL) is required")
	}
	switch cfg.Mode {
	case ModeChain, ModeSnapshot:
	default:
		return nil, fmt.Errorf("Failed to load config: mode must be %q or %q, got %q", ModeChain, ModeSnapshot, cfg.Mode)
	}
	switch cfg.StorageBackend {
	case StorageMemory, StorageSQLite:
	default:
		return nil, fmt.Errorf("Failed to load config: storage must be %q or %q, got %q", StorageMemory, StorageSQLite, cfg.StorageBackend)
	}
	return cfg, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
