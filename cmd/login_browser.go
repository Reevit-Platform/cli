package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Reevit-Platform/cli/internal/api"
	"github.com/Reevit-Platform/cli/internal/config"
)

// pollSecretHeader carries the pairing poll secret — a header, never a query
// param, matching the backend contract.
const pollSecretHeader = "X-Reevit-Poll-Secret"

type pairingStartResponse struct {
	ID          string    `json:"id"`
	PairingCode string    `json:"pairing_code"`
	PollSecret  string    `json:"poll_secret"`
	BrowserURL  string    `json:"browser_url"`
	ExpiresAt   time.Time `json:"expires_at"`
	Interval    int       `json:"interval"`
}

type pairingPollResponse struct {
	Status string `json:"status"`
	APIKey *struct {
		ID     string   `json:"id"`
		Raw    string   `json:"raw"`
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
		Mode   string   `json:"mode"`
	} `json:"api_key"`
	Org *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"org"`
}

// browserLogin drives the pairing flow: start a session, hand the user to the
// dashboard, poll until approved, save the delivered test-mode key.
func browserLogin(cmd *cobra.Command, openBrowser bool) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	httpc := &http.Client{Timeout: 30 * time.Second, CheckRedirect: api.NoRedirect}
	ctx := cmd.Context()

	hostname, _ := os.Hostname()

	start, err := startPairing(ctx, httpc, cfg.BaseURL, hostname)
	if err != nil {
		return err
	}

	// Pairing is a conversation with the user, not this command's output: on
	// stderr it survives `reevit login > log`.
	sty := styleOf(cmd).err
	// The pairing code and the confirm link are NOT suppressible. --quiet
	// trims narration, and without these two lines browser pairing cannot be
	// completed at all — a quiet flag that makes a command impossible to
	// finish is a broken flag. Everything else here goes through progress.
	out := cmd.ErrOrStderr()
	progress := noticeStream(cmd)

	fmt.Fprintln(out, sty.Heading("Reevit login"))
	fmt.Fprintln(out)
	// The pairing code is the one thing the user has to read off the screen
	// and match in the browser, so it carries both the weight and the accent.
	fmt.Fprintf(out, "  Pairing code   %s\n", sty.Bold(sty.Accent(start.PairingCode)))
	fmt.Fprintf(out, "  Confirm it at  %s\n", sty.URL(start.BrowserURL))
	fmt.Fprintln(out)

	if openBrowser {
		if err := openInBrowser(start.BrowserURL); err != nil {
			fmt.Fprintln(out, sty.Warning(fmt.Sprintf(
				"could not open a browser (%v) — open the link above yourself", err)))
		} else {
			fmt.Fprintln(progress, sty.Step("Opening your browser… (use --no-browser to skip)"))
		}
	}

	steps := stepsOf(cmd, out, sty)
	defer steps.Close()

	// One line that says the CLI is waiting. On a terminal it is the
	// checklist's active line; in a log it is a line of dots, one per poll, so
	// a transcript still shows that time passed.
	dots := progress
	if steps.Live() {
		dots = io.Discard

		steps.Working("Approve", "Waiting for approval in your browser…")
	} else {
		fmt.Fprint(progress, sty.Pending("Waiting for approval"))
	}

	result, err := pollPairing(ctx, httpc, cfg.BaseURL, start, dots)

	// Close the line of progress dots however polling ended. The dots and the
	// error now share stderr, so without this the failure reads
	// "Waiting for approval.error: …".
	if !steps.Live() {
		fmt.Fprintln(progress)
	}

	if err != nil {
		return err
	}

	// Persist from the file, not from the Load above: its REEVIT_API_URL /
	// REEVIT_MODE overlay is for this invocation only and must not be written
	// to disk. Fields the pairing does not establish are preserved as-is.
	saved, err := config.LoadFile()
	if err != nil {
		return err
	}

	saved.APIKey = result.APIKey.Raw

	saved.Mode = "test"
	if mode, ok := config.ModeFromKey(result.APIKey.Raw); ok {
		saved.Mode = mode
	}

	if result.Org != nil {
		saved.OrgID = result.Org.ID
		saved.OrgName = result.Org.Name
	}

	p, err := config.Save(saved)
	if err != nil {
		return err
	}

	orgName := ""
	if result.Org != nil {
		orgName = result.Org.Name
	}

	if orgName == "" {
		orgName = "your organization"
	}

	if !steps.Live() {
		fmt.Fprintln(progress)
	}

	steps.Finish("Approve", "approved in the dashboard")
	steps.Line("Account", fmt.Sprintf("%s as %s", orgName, result.APIKey.Name))
	steps.Line("Key", keyDescription(saved.Mode, result.APIKey.Scopes))
	steps.Line("Saved", shortenHome(p))

	// `reevit init` calls this same flow when it finds no credential; telling
	// the user to go and run init in the middle of an init run would be
	// nonsense, so only the login command itself closes with a next step.
	if cmd.Name() == "login" {
		fmt.Fprintln(progress, sty.Heading("Next"))
		fmt.Fprintln(progress, sty.Command("cd your-project && reevit init"))
	}

	// Guarded by the command name for the same reason the block above is:
	// `init` calls this flow when it finds no credential, and a login
	// document appearing in the middle of `init --json` would be a second,
	// unannounced schema on a stream that promises one document per run.
	// `init --json` is a follow-up, not this plan.
	if jsonOut, _ := outputMode(cmd); jsonOut && cmd.Name() == "login" {
		doc := loginDocument{
			Schema:     schemaLogin,
			Method:     "browser",
			Mode:       saved.Mode,
			KeyName:    result.APIKey.Name,
			Scopes:     result.APIKey.Scopes,
			ConfigPath: p,
		}

		// orgName above falls back to "your organization" for the sentence on
		// screen. That is copy, not data: a script must not read it as the
		// name of an org, so the document carries what the server sent or
		// nothing at all.
		if result.Org != nil {
			doc.OrgID = result.Org.ID
			doc.OrgName = result.Org.Name
		}

		return emitJSON(cmd, doc)
	}

	return nil
}

// keyDescription names the key the pairing delivered and, when the server
// tells us, the scopes it carries — the poll response has always decoded them
// and never showed them, which is the one question "what can this key do?"
// that a paired key raises.
func keyDescription(mode string, scopes []string) string {
	if mode == "" {
		mode = "test"
	}

	description := mode + "-mode key"
	if len(scopes) > 0 {
		description += " · scopes: " + strings.Join(scopes, ", ")
	}

	return description
}

func startPairing(ctx context.Context, httpc *http.Client, baseURL, deviceName string) (pairingStartResponse, error) {
	body, err := json.Marshal(map[string]string{"device_name": deviceName})
	if err != nil {
		return pairingStartResponse{}, fmt.Errorf("encode request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/cli/auth", bytes.NewReader(body))
	if err != nil {
		return pairingStartResponse{}, fmt.Errorf("build request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Reevit-Client", "reevit-cli")

	resp, err := httpc.Do(req)
	if err != nil {
		return pairingStartResponse{}, fmt.Errorf("start pairing: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return pairingStartResponse{}, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusCreated {
		apiErr := &api.APIError{Status: resp.StatusCode}
		_ = json.Unmarshal(raw, apiErr)

		if apiErr.Code == "" {
			apiErr.Code = fmt.Sprintf("http_%d", resp.StatusCode)
		}

		return pairingStartResponse{}, apiErr
	}

	var start pairingStartResponse
	if err := json.Unmarshal(raw, &start); err != nil {
		return pairingStartResponse{}, fmt.Errorf("decode response: %w", err)
	}

	if start.Interval <= 0 {
		start.Interval = 5
	}

	return start, nil
}

// pairingDefaultTTL bounds the poll when the server omits expires_at. Without
// it an old or misbehaving backend leaves `reevit login` polling forever.
// A package var so tests can shorten it.
var pairingDefaultTTL = 10 * time.Minute

// pollPairing polls until the session resolves. It honors the server's
// interval, backs off on 429 Retry-After, and gives up at the session expiry
// (or pairingDefaultTTL when the server did not send one).
//
// The first poll happens immediately: a code approved before the CLI even
// asked should not cost the user a full interval of waiting.
func pollPairing(ctx context.Context, httpc *http.Client, baseURL string, start pairingStartResponse, out io.Writer) (pairingPollResponse, error) {
	interval := time.Duration(start.Interval) * time.Second

	deadline := start.ExpiresAt
	if deadline.IsZero() {
		deadline = time.Now().Add(pairingDefaultTTL)
	}

	for {
		if time.Now().After(deadline) {
			return pairingPollResponse{}, fmt.Errorf("the pairing request expired before it was approved — run `reevit login` again")
		}

		fmt.Fprint(out, ".")

		result, retryAfter, err := pollOnce(ctx, httpc, baseURL, start)
		if err != nil {
			return pairingPollResponse{}, err
		}

		if retryAfter > 0 {
			interval = retryAfter
		} else {
			interval = time.Duration(start.Interval) * time.Second

			switch result.Status {
			case "pending":
			case "approved":
				if result.APIKey == nil || result.APIKey.Raw == "" {
					return pairingPollResponse{}, fmt.Errorf("the server approved the pairing but sent no key — run `reevit login` again")
				}

				return result, nil
			case "denied":
				return pairingPollResponse{}, fmt.Errorf("the pairing request was denied in the dashboard")
			case "expired":
				return pairingPollResponse{}, fmt.Errorf("the pairing request expired before it was approved — run `reevit login` again")
			case "consumed":
				return pairingPollResponse{}, fmt.Errorf("this pairing request was already used — run `reevit login` again")
			default:
				return pairingPollResponse{}, fmt.Errorf("unexpected pairing status %q", result.Status)
			}
		}

		select {
		case <-ctx.Done():
			return pairingPollResponse{}, ExitError{Code: 130, Err: context.Canceled}
		case <-time.After(interval):
		}
	}
}

// pollOnce returns the poll result, or a positive retryAfter when the server
// asked us to slow down (HTTP 429).
func pollOnce(ctx context.Context, httpc *http.Client, baseURL string, start pairingStartResponse) (pairingPollResponse, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/cli/auth/"+start.ID, nil)
	if err != nil {
		return pairingPollResponse{}, 0, fmt.Errorf("build request: %w", err)
	}

	req.Header.Set(pollSecretHeader, start.PollSecret)
	req.Header.Set("X-Reevit-Client", "reevit-cli")

	resp, err := httpc.Do(req)
	if err != nil {
		return pairingPollResponse{}, 0, fmt.Errorf("poll pairing: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return pairingPollResponse{}, 0, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := 10 * time.Second
		if v := resp.Header.Get("Retry-After"); v != "" {
			if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs > 0 {
				retryAfter = time.Duration(secs) * time.Second
			}
		}

		return pairingPollResponse{}, retryAfter, nil
	}

	if resp.StatusCode != http.StatusOK {
		apiErr := &api.APIError{Status: resp.StatusCode}
		_ = json.Unmarshal(raw, apiErr)

		if apiErr.Code == "" {
			apiErr.Code = fmt.Sprintf("http_%d", resp.StatusCode)
		}

		return pairingPollResponse{}, 0, apiErr
	}

	var result pairingPollResponse
	if err := json.Unmarshal(raw, &result); err != nil {
		return pairingPollResponse{}, 0, fmt.Errorf("decode response: %w", err)
	}

	return result, 0, nil
}

func openInBrowser(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}
