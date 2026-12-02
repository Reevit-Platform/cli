package cmd

import (
	"errors"
	"testing"
)

func TestValidateForwardTo(t *testing.T) {
	local := []string{
		"http://localhost:3000/api/webhooks/reevit",
		"http://127.0.0.1:8000/webhooks",
		"https://localhost/webhooks",
		"http://[::1]:3000/hook",
	}
	for _, raw := range local {
		if err := validateForwardTo(raw, false); err != nil {
			t.Errorf("validateForwardTo(%q) = %v, want nil", raw, err)
		}
	}

	for _, raw := range []string{"https://example.com/hook", "http://localhost.example.com/hook", "http://10.0.0.5:3000/hook"} {
		err := validateForwardTo(raw, false)

		var remote remoteForwardError
		if !errors.As(err, &remote) {
			t.Errorf("validateForwardTo(%q) = %v, want a remote refusal", raw, err)
		}

		if err := validateForwardTo(raw, true); err != nil {
			t.Errorf("validateForwardTo(%q, allowRemote) = %v, want nil", raw, err)
		}
	}

	for _, raw := range []string{"localhost:3000", "ftp://localhost/hook", "http://user:pw@localhost/hook", "not a url"} {
		if err := validateForwardTo(raw, true); err == nil {
			t.Errorf("validateForwardTo(%q) = nil, want an error", raw)
		}
	}
}
