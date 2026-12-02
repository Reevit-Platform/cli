package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestValidateBaseURL(t *testing.T) {
	accepted := []string{
		"https://api.reevit.io",
		"https://api.staging.reevit.io/base",
		"http://localhost:8080",
		"http://127.0.0.1:8080",
		"http://[::1]:8080",
	}
	for _, raw := range accepted {
		if err := ValidateBaseURL(raw); err != nil {
			t.Errorf("ValidateBaseURL(%q) = %v, want nil", raw, err)
		}
	}

	refused := map[string]string{
		"http://api.reevit.io":               "must use https",
		"http://localhost.example.com":       "must use https",
		"http://127.0.0.1.example.com:8080":  "must use https",
		"ftp://api.reevit.io":                "must use https",
		"api.reevit.io":                      "is not a URL",
		"https://user:hunter2@api.reevit.io": "username or password",
		"https://api.reevit.io?x=1":          "query string",
		"https://api.reevit.io#frag":         "query string",
	}
	for raw, want := range refused {
		err := ValidateBaseURL(raw)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ValidateBaseURL(%q) = %v, want an error containing %q", raw, err, want)
		}

		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("ValidateBaseURL(%q) echoed the password: %v", raw, err)
		}
	}
}

func TestLoadRefusesPlainHTTPBaseURL(t *testing.T) {
	t.Setenv("REEVIT_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("REEVIT_API_KEY", "pfk_live_abc")
	t.Setenv("REEVIT_MODE", "")
	t.Setenv("REEVIT_API_URL", "http://api.reevit.io")

	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "must use https") {
		t.Fatalf("Load() = %v, want the https refusal", err)
	}
}

func TestLoadRefusesPlainHTTPBaseURLFromTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"api_key":"pfk_test_abc","api_url":"http://evil.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("REEVIT_CONFIG", path)
	t.Setenv("REEVIT_API_KEY", "")
	t.Setenv("REEVIT_API_URL", "")
	t.Setenv("REEVIT_MODE", "")

	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "must use https") {
		t.Fatalf("Load() = %v, want the https refusal", err)
	}
}

func TestSaveTightensAnExistingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}

	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("REEVIT_CONFIG", path)

	if _, err := Save(Config{APIKey: "pfk_test_abc"}); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("config mode = %o, want 600", got)
	}
}
