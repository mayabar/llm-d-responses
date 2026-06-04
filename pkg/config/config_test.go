package config

import (
	"strings"
	"testing"
)

// withEnv sets the given env vars (empty value = unset) for the test and
// restores prior values on cleanup.
func withEnv(t *testing.T, vars map[string]string) {
	t.Helper()
	for k, v := range vars {
		t.Setenv(k, v)
	}
}

func TestLoad_FlagsTakePrecedence(t *testing.T) {
	withEnv(t, map[string]string{
		"LLM_D_LISTEN_ADDR":   ":9000",
		"LLM_D_VLLM_BASE_URL": "http://env-vllm:8000",
		"LLM_D_LOG_LEVEL":     "debug",
		"LLM_D_MODE":          "chain",
	})

	cfg, err := Load([]string{
		"-listen", ":7777",
		"-vllm-base-url", "http://flag-vllm:8000",
		"-log-level", "warn",
		"-mode", "snapshot",
	})
	if err != nil {
		t.Errorf("load: %v", err)
	}
	if cfg.ListenAddr != ":7777" {
		t.Errorf("listen = %q, want :7777", cfg.ListenAddr)
	}
	if cfg.VLLMBaseURL != "http://flag-vllm:8000" {
		t.Errorf("vllm-base-url = %q", cfg.VLLMBaseURL)
	}
	if cfg.LogLevel != "warn" {
		t.Errorf("log-level = %q", cfg.LogLevel)
	}
	if cfg.Mode != ModeSnapshot {
		t.Errorf("mode = %q, want snapshot", cfg.Mode)
	}
}

func TestLoad_EnvAppliedWhenFlagsAbsent(t *testing.T) {
	withEnv(t, map[string]string{
		"LLM_D_LISTEN_ADDR":   ":9090",
		"LLM_D_VLLM_BASE_URL": "http://env-vllm:8000",
		"LLM_D_LOG_LEVEL":     "trace",
		"LLM_D_MODE":          "snapshot",
	})

	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ListenAddr != ":9090" {
		t.Errorf("listen = %q, want :9090", cfg.ListenAddr)
	}
	if cfg.VLLMBaseURL != "http://env-vllm:8000" {
		t.Errorf("vllm-base-url = %q", cfg.VLLMBaseURL)
	}
	if cfg.LogLevel != "trace" {
		t.Errorf("log-level = %q", cfg.LogLevel)
	}
	if cfg.Mode != ModeSnapshot {
		t.Errorf("mode = %q", cfg.Mode)
	}
}

func TestLoad_DefaultsWhenNoFlagsOrEnv(t *testing.T) {
	withEnv(t, map[string]string{
		"LLM_D_LISTEN_ADDR":   "",
		"LLM_D_VLLM_BASE_URL": "http://x:1",
		"LLM_D_LOG_LEVEL":     "",
		"LLM_D_MODE":          "",
	})

	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ListenAddr != ":8080" {
		t.Errorf("listen default = %q", cfg.ListenAddr)
	}
	if cfg.LogLevel != "info" {
		t.Errorf("log-level default = %q", cfg.LogLevel)
	}
	if cfg.Mode != ModeChain {
		t.Errorf("mode default = %q", cfg.Mode)
	}
}

func TestLoad_MissingVLLMBaseURL_Errors(t *testing.T) {
	withEnv(t, map[string]string{
		"LLM_D_VLLM_BASE_URL": "",
	})
	_, err := Load(nil)
	if err == nil {
		t.Fatalf("expected error for missing vllm-base-url")
	}
	if !strings.Contains(err.Error(), "vllm-base-url") {
		t.Fatalf("error message should mention vllm-base-url: %v", err)
	}
}

func TestLoad_InvalidMode_Errors(t *testing.T) {
	withEnv(t, map[string]string{
		"LLM_D_VLLM_BASE_URL": "http://x:1",
	})
	_, err := Load([]string{"-mode", "garbage"})
	if err == nil {
		t.Fatalf("expected error for invalid mode")
	}
	if !strings.Contains(err.Error(), "mode") {
		t.Fatalf("error should mention mode: %v", err)
	}
}

func TestLoad_FlagParseError_BubblesUp(t *testing.T) {
	withEnv(t, map[string]string{
		"LLM_D_VLLM_BASE_URL": "http://x:1",
	})
	_, err := Load([]string{"-not-a-flag"})
	if err == nil {
		t.Fatalf("expected flag parse error")
	}
}
