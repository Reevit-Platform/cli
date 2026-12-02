package cmd

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/Reevit-Platform/cli/internal/api"
	"github.com/Reevit-Platform/cli/internal/config"
	"github.com/Reevit-Platform/cli/internal/sandbox"
	"github.com/Reevit-Platform/cli/internal/scaffold"
	"github.com/Reevit-Platform/cli/internal/ui"
)

var (
	doctorWebhookURL string
	doctorAppURL     string
	doctorE2E        bool
	doctorStrict     bool
)

// errDoctorFailed is doctor's verdict expressed as an error: it carries the
// exit code and nothing else. The summary line on screen is the message, so
// RenderError recognises this sentinel and prints nothing after it — a run
// used to end with the verdict and then repeat it as `error: doctor found 2
// problem(s)`.
var errDoctorFailed = errors.New("")

// doctorCheck is one finding, in the shape a machine can branch on.
//
// `status` is pass|fail|warn|skip. `remedy` is a command line to run and is
// present only when one clears the finding — where the fix is an explanation
// rather than a command it stays in `message`. `detail` carries the cause
// under a finding ("connection refused"), which is emphatically not a remedy;
// it exists so the JSON does not lose the dim second line the human output
// has shown since 031.
type doctorCheck struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Remedy  string `json:"remedy,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// doctorSection groups checks under the heading they printed beneath, so a
// consumer can say "the Webhooks section failed" without matching prose.
type doctorSection struct {
	Name   string        `json:"name"`
	Checks []doctorCheck `json:"checks"`
}

// doctorDocument is `reevit doctor --json`. `ok` is the verdict the exit code
// carries: false exactly when the command exits 3. `strict` is reported
// because it decides whether warnings count, and it can be switched on by the
// environment (CI=true) rather than by the caller — a script that sees
// ok:false with failures:0 needs to be able to tell why.
type doctorDocument struct {
	Schema   string          `json:"schema"`
	OK       bool            `json:"ok"`
	Failures int             `json:"failures"`
	Warnings int             `json:"warnings"`
	Strict   bool            `json:"strict"`
	Sections []doctorSection `json:"sections"`
}

// doctorResult tallies outcomes so the command can exit non-zero on failures,
// and collects them so --json can render the same run as one document.
// The zero value renders in plain ASCII, which is what the unit tests want.
//
// Collecting and printing happen together, in the same call, rather than
// printing from the collected slice at the end: doctor makes network calls
// that take seconds, and a human watching wants each line as it is decided.
type doctorResult struct {
	failures int
	warnings int
	sty      ui.Styler
	sections []doctorSection

	// quiet drops the lines that only confirm ("Credentials", "API key
	// configured") and keeps the ones that report something wrong. It never
	// silences a fail or a warn: --quiet asks for less narration, not for
	// less truth.
	quiet bool

	// steps renders the run as a checklist: a section that passed folds to one
	// line, one that did not shows the rows to fix. Nil in the unit tests,
	// which exercise single checks and read each line as it is written.
	steps *ui.Steps
}

// section starts a new group. The heading prints for a human; the group is
// what the JSON is organised by.
func (r *doctorResult) section(out io.Writer, name string) {
	r.sections = append(r.sections, doctorSection{Name: name})

	if r.steps != nil {
		r.steps.Begin(name)

		return
	}

	if !r.quiet {
		fmt.Fprintln(out, r.sty.Heading(name))
	}
}

// record appends a check to the section in progress.
//
// A check recorded before any section still has to land somewhere: dropping
// it would make `failures` disagree with what the sections contain, and a
// consumer counting statuses would silently miss it.
func (r *doctorResult) record(status, remedy, message string) {
	if len(r.sections) == 0 {
		r.sections = append(r.sections, doctorSection{})
	}

	sec := &r.sections[len(r.sections)-1]
	sec.Checks = append(sec.Checks, doctorCheck{Status: status, Message: message, Remedy: remedy})
}

// skip records a check that did not run. It prints nothing, because the human
// output prints nothing at these points today and 031 owns that wording — but
// a machine needs to see the difference between "checked and fine" and "never
// looked", or a count of passes reads as coverage it does not have.
func (r *doctorResult) skip(reason string) {
	r.record("skip", "", reason)
}

func (r *doctorResult) pass(out io.Writer, format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	r.record("pass", "", message)

	if r.steps != nil {
		r.steps.Pass(message)

		return
	}

	if !r.quiet {
		fmt.Fprintln(out, "  "+r.sty.Success(message))
	}
}

func (r *doctorResult) fail(out io.Writer, format string, args ...any) {
	r.failr(out, "", format, args...)
}

func (r *doctorResult) warn(out io.Writer, format string, args ...any) {
	r.warnr(out, "", format, args...)
}

// failr records a failure together with the command that clears it.
//
// The remedy is data, not prose glued on with an em-dash. Two things follow
// from that: it renders on its own line, in the same style as every other
// command the CLI tells you to run, so a screen full of diagnoses reads as a
// list of things to type; and plan 032 can serialise it as its own JSON field
// without parsing English. `remedy` is always a runnable command line — where
// the fix is an explanation rather than a command, it stays in the message
// and the remedy is empty.
func (r *doctorResult) failr(out io.Writer, remedy, format string, args ...any) {
	r.failures++

	message := fmt.Sprintf(format, args...)
	r.record("fail", remedy, message)

	if r.steps != nil {
		r.steps.Fail(message, remedy)

		return
	}

	fmt.Fprintln(out, "  "+r.sty.Failure(message))
	r.printRemedy(out, remedy)
}

// warnr is failr for warnings: same remedy contract, different tally.
func (r *doctorResult) warnr(out io.Writer, remedy, format string, args ...any) {
	r.warnings++

	message := fmt.Sprintf(format, args...)
	r.record("warn", remedy, message)

	if r.steps != nil {
		r.steps.Warn(message, remedy)

		return
	}

	fmt.Fprintln(out, "  "+r.sty.Warning(message))
	r.printRemedy(out, remedy)
}

func (r *doctorResult) printRemedy(out io.Writer, remedy string) {
	if remedy == "" {
		return
	}

	// The arrow comes from the styler's own vocabulary so it degrades to ">"
	// on a terminal that cannot render it, exactly like every other glyph.
	fmt.Fprintln(out, "    "+marker(r.sty.Step(""))+" "+r.sty.Accent(remedy))
}

// note prints a dim line under the finding it belongs to: a cause, not a
// remedy. Kept separate from failr/warnr's remedy because 032 serialises
// remedies as commands to run, and "connection refused" is not one.
func (r *doctorResult) note(out io.Writer, text string) {
	r.attachDetail(text)

	if r.steps != nil {
		r.steps.Detail(text)

		return
	}

	fmt.Fprintln(out, "    "+r.sty.Dim(text))
}

// attachDetail hangs a note on the check it was printed under, which is
// always the last one recorded — the same relationship the indentation shows
// on screen.
func (r *doctorResult) attachDetail(text string) {
	if len(r.sections) == 0 {
		return
	}

	checks := r.sections[len(r.sections)-1].Checks
	if len(checks) == 0 {
		return
	}

	checks[len(checks)-1].Detail = text
}

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check that Reevit is set up correctly in this project",
	Long: `Verifies the whole local setup: your CLI credentials against the API, the
project's env wiring, the installed SDK, and — when your dev server is
running — that your webhook handler accepts a correctly signed event AND
rejects a tampered one.

Webhook check:
  reevit doctor --webhook-url http://localhost:3000/api/webhooks/reevit

It signs a synthetic event with the REEVIT_WEBHOOK_SECRET from your env file,
so the check proves your handler's signature verification end to end.

Exits 3 when it finds problems, so CI can tell a failed check from a failed
command.`,
	Example: `  reevit doctor
  reevit doctor --webhook-url http://localhost:3000/api/webhooks/reevit
  reevit doctor --strict           # treat warnings as problems too`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		// The diagnosis is conversation, not data: on stderr it stays on the
		// terminal when the user redirects stdout, and plan 032's --json has
		// stdout to itself.
		sty := styleOf(cmd).err
		out := cmd.ErrOrStderr()

		// Under --json the findings ARE the document on stdout, so the
		// streaming human rendering has no reader left; io.Discard rather
		// than a flag on every print site, because there are ninety of them
		// and one forgotten guard is a broken contract.
		jsonOut, quiet := outputMode(cmd)
		if jsonOut {
			out = io.Discard
		}

		res := &doctorResult{sty: sty, quiet: quiet, steps: stepsOf(cmd, out, sty)}

		// Whatever ends the run, the step in progress is written out first:
		// an error returned from here must not land on top of the active line,
		// and the rows already decided are still the diagnosis.
		defer res.steps.Close()

		// --- 1. CLI credentials ---
		res.section(out, "Credentials")

		cfg, err := config.Load()
		if err != nil {
			return err
		}

		if cfg.APIKey == "" {
			res.failr(out, "reevit login", "no API key configured")
		} else {
			label := cfg.Mode
			if label == "live" {
				label = "LIVE"
			}

			res.pass(out, "API key configured (%s mode)", label)

			// A key whose prefix config.ModeFromKey recognises fixes the mode,
			// and Load refuses a REEVIT_MODE that contradicts it — so the only
			// mode still worth questioning is one that came from the
			// environment or the file because the key shape said nothing. The
			// backend resolves the mode from the key regardless, so a label
			// derived from anything else can be wrong.
			if _, keyed := config.ModeFromKey(cfg.APIKey); !keyed {
				res.warn(out,
					"key prefix is not pfk_test_/pfk_live_, so %q mode comes from REEVIT_MODE or your config, not from the key",
					cfg.Mode)
			}

			var probe any
			if err := api.New(cfg).Do(cmd.Context(), api.Request{Path: "/payments"}, &probe); err != nil {
				if apiErr, ok := err.(*api.APIError); ok && apiErr.Status == 401 {
					res.failr(out, "reevit login", "the API rejected your key")
				} else if apiErr, ok := err.(*api.APIError); ok && apiErr.Status == 403 {
					res.pass(out, "key authenticates (narrow scopes — some commands may be limited)")
				} else {
					// The raw wrapped error is four clauses long and three of
					// them restate a request the user never made and a URL the
					// line above already showed. The finding and the cause get
					// a line each.
					res.warn(out, "could not reach the API to verify the key")
					res.note(out, shortDialCause(err))
				}
			} else {
				res.pass(out, "key authenticates against %s", cfg.BaseURL)
			}
		}

		// --- 2. Project files ---
		res.section(out, "Project")

		root, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("resolve working directory: %w", err)
		}

		project := scaffold.Detect(root)
		if project.Stack == scaffold.StackUnknown {
			res.fail(out, "no project detected here — run doctor from your project root")

			return finishDoctor(cmd, out, res)
		}

		res.pass(out, "%s project", project.Stack)

		manifest, manifestErr := scaffold.ReadManifest(project)
		switch {
		case manifestErr != nil:
			res.fail(out, "cannot read .reevit/manifest.json (%v)", manifestErr)
		case manifest.ProjectID == "":
			res.failr(out, "reevit init", "project manifest is missing")
		case manifest.Status != "complete":
			res.failr(out, "reevit init", "project setup is %q", manifest.Status)
		default:
			res.pass(out, "project manifest complete (%s)", manifest.ProjectID)
		}

		if pkg, installed := scaffold.SDKPackageFor(project); pkg != "" {
			if !installed && project.Stack == scaffold.StackPython {
				probe := pythonSDKProbeCommand(project.Installer)
				check := exec.CommandContext(cmd.Context(), probe[0], probe[1:]...)
				check.Dir = project.Root
				installed = check.Run() == nil
			}
			if installed {
				res.pass(out, "SDK installed (%s)", pkg)
			} else {
				res.failr(out, "reevit init", "SDK not installed (%s)", pkg)
			}
		}

		res.section(out, "Environment ("+scaffold.EnvFileName(project)+")")

		envKey := scaffold.ReadEnvValue(project, "REEVIT_API_KEY")
		handlerFile, handlerPath := scaffold.WebhookHandler(project)
		hasServer := manifestHasCapability(manifest, "server") || manifest.ServerKeyID != ""
		hasWebhook := manifestHasCapability(manifest, "webhook") || handlerFile != ""

		switch {
		case !hasServer:
			// Checkout-only projects intentionally have no server credential.
			res.skip("REEVIT_API_KEY not checked (this project has no server credential)")
		case envKey == "":
			res.failr(out, "reevit init", "REEVIT_API_KEY is not set")
		case strings.HasPrefix(envKey, "pfk_"):
			res.pass(out, "REEVIT_API_KEY set")
		default:
			res.warn(out, "REEVIT_API_KEY doesn't look like a Reevit key (expected pfk_…)")
		}

		if scaffold.ReadEnvValue(project, "REEVIT_ORG_ID") == "" {
			res.warnr(out, "reevit init", "REEVIT_ORG_ID is not set (SDK clients need it alongside the key)")
		} else {
			res.pass(out, "REEVIT_ORG_ID set")
		}

		clientVar := scaffold.ClientKeyVar(project.Stack)
		checkoutKey := scaffold.ReadEnvValue(project, clientVar)
		if cfg.APIKey != "" && (cfg.APIKey == envKey || (checkoutKey != "" && cfg.APIKey == checkoutKey)) {
			res.failr(out, "reevit login && reevit init --rotate-test-keys",
				"CLI login credential is also used as a project key")
		}

		webhookSecret := scaffold.ReadEnvValue(project, "REEVIT_WEBHOOK_SECRET")
		if hasWebhook && webhookSecret == "" {
			res.failr(out, "reevit init", "REEVIT_WEBHOOK_SECRET is empty (the webhook handler cannot verify anything)")
		} else if hasWebhook {
			res.pass(out, "REEVIT_WEBHOOK_SECRET set")
		}

		// The checkout templates read a browser-exposed variable whose name is
		// a framework convention (NEXT_PUBLIC_* / VITE_*) — a plain REEVIT_*
		// var never reaches the client bundle. Checked whenever checkout usage
		// is implied: a scaffolded component (any path may have moved) or a
		// frontend Reevit SDK in the dependencies.
		if clientVar != "" {
			sdkPkg, sdkInstalled := scaffold.SDKPackageFor(project)
			frontendSDK := sdkInstalled && (sdkPkg == "@reevit/react" || sdkPkg == "@reevit/vue" || sdkPkg == "@reevit/svelte")

			if scaffold.CheckoutComponent(project) != "" || frontendSDK {
				if scaffold.ReadEnvValue(project, clientVar) == "" {
					res.failr(out, "reevit init", "%s is not set (checkout components read it browser-side)", clientVar)
				} else {
					res.pass(out, "%s set (browser-exposed checkout key)", clientVar)
				}
			}
		}

		// --- 4. Platform bootstrap ---
		res.section(out, "Sandbox")
		if manifest.ProjectID != "" && cfg.APIKey != "" {
			status, statusErr := api.New(cfg).BootstrapStatus(cmd.Context(), manifest.ProjectID, manifest.Origin)
			if statusErr != nil {
				res.fail(out, "could not verify project bootstrap (%v)", statusErr)
			} else {
				checkBootstrapStatus(out, res, manifest, status)
				if manifest.CheckoutKeyID != "" && checkoutKey != "" {
					if _, verifyErr := sandbox.VerifyCheckout(cmd.Context(), cfg.BaseURL, checkoutKey); verifyErr != nil {
						res.fail(out, "checkout credential could not initialize a sandbox session (%v)", verifyErr)
					} else {
						res.pass(out, "checkout credential initialized a sandbox session")
					}
				}
				if manifest.ServerKeyID != "" && envKey != "" {
					payment, verifyErr := sandbox.VerifyServerPayment(cmd.Context(), cfg.BaseURL, envKey)
					if verifyErr != nil {
						res.fail(out, "server credential could not create a sandbox payment (%v)", verifyErr)
					} else if payment.PaymentState != "" && payment.PaymentState != "succeeded" {
						res.fail(out, "sandbox verification payment returned %s", payment.PaymentState)
					} else {
						res.pass(out, "server credential completed a simulator payment")
					}
				}
			}
		} else {
			res.warn(out, "platform bootstrap check skipped until login and init are complete")
		}

		// --- 5. Generated files ---
		if len(manifest.GeneratedFiles) > 0 {
			for _, rel := range manifest.GeneratedFiles {
				if _, statErr := os.Stat(filepath.Join(project.Root, rel)); statErr != nil {
					res.failr(out, "reevit init", "generated file is missing: %s", rel)
				}
			}
		}

		// --- 6. Runnable checkout ---
		res.section(out, "App")
		if doctorAppURL != "" {
			checkAppURL(cmd.Context(), out, res, doctorAppURL)
		} else if demoPath := scaffold.DemoPath(project); demoPath != "" {
			origin := manifest.Origin
			if origin == "" {
				origin = fmt.Sprintf("http://localhost:%d", scaffold.DefaultPort(project))
			}
			checkOptionalAppURL(
				cmd.Context(), out, res,
				strings.TrimRight(origin, "/")+demoPath,
				scaffold.DevCommand(project),
			)
		} else {
			res.pass(out, "no browser demo selected")
		}

		// --- 7. Webhook handler ---
		res.section(out, "Webhooks")

		if handlerFile != "" {
			res.pass(out, "handler found at %s", handlerFile)
		} else if hasWebhook {
			res.failr(out, "reevit init", "configured webhook handler is missing")
		} else {
			res.pass(out, "webhook integration not selected")
		}

		switch {
		case doctorWebhookURL == "" && hasWebhook:
			res.warnr(out,
				fmt.Sprintf("reevit doctor --webhook-url http://localhost:<port>%s", handlerPath),
				"live check skipped (start your dev server first)")
		case doctorWebhookURL == "":
			// nothing to check against
			res.skip("live webhook check not requested (pass --webhook-url)")
		case webhookSecret == "":
			res.fail(out, "cannot run the live check: REEVIT_WEBHOOK_SECRET is empty (the handler would reject every event)")
		default:
			checkWebhookEndToEnd(cmd.Context(), out, res, doctorWebhookURL, webhookSecret)

			if doctorE2E {
				res.section(out, "End-to-end")
				checkWebhookE2E(cmd, out, res, doctorWebhookURL, webhookSecret)
			}
		}

		if doctorE2E && doctorWebhookURL == "" {
			res.fail(out, "--e2e needs --webhook-url so the platform event has somewhere to land")
		}

		return finishDoctor(cmd, out, res)
	},
}

// finishDoctor renders the verdict — the human summary or one JSON document —
// and turns the tally into the exit code.
//
// One function, because doctor has two exits: the normal end and the early
// "no project detected here" return. Before --json that duplication only cost
// a repeated summary call; now a machine waiting on stdout would have got
// nothing at all from the one run where the diagnosis is most obvious.
func finishDoctor(cmd *cobra.Command, out io.Writer, res *doctorResult) error {
	if res.steps != nil {
		res.steps.End()
	}

	strict := doctorStrict || runningInCI()
	failed := res.failures > 0 || (strict && res.warnings > 0)

	if jsonOut, quiet := outputMode(cmd); jsonOut {
		if err := emitJSON(cmd, doctorDocument{
			Schema:   schemaDoctor,
			OK:       !failed,
			Failures: res.failures,
			Warnings: res.warnings,
			Strict:   strict,
			Sections: res.sections,
		}); err != nil {
			return err
		}
	} else if !quiet || res.failures > 0 || res.warnings > 0 {
		// --quiet keeps the verdict when there is something to say and drops
		// it when there is not: "Everything checks out" is a confirmation,
		// and confirmations are what --quiet is for.
		printDoctorSummary(out, res)
	}

	if !failed {
		return nil
	}

	if res.failures == 0 {
		// Nothing on screen says a clean-but-warned run is a failure, so this
		// one keeps its message.
		return ExitError{
			Code: exitDoctor,
			Err:  fmt.Errorf("doctor found %s in strict mode", plural(res.warnings, "warning")),
		}
	}

	return ExitError{Code: exitDoctor, Err: errDoctorFailed}
}

func pythonSDKProbeCommand(installer scaffold.Installer) []string {
	probe := []string{"python", "-c", "import reevit"}
	switch installer {
	case scaffold.InstallerUV:
		return append([]string{"uv", "run"}, probe...)
	case scaffold.InstallerPoetry:
		return append([]string{"poetry", "run"}, probe...)
	case scaffold.InstallerPipenv:
		return append([]string{"pipenv", "run"}, probe...)
	default:
		return probe
	}
}

func manifestHasCapability(manifest scaffold.Manifest, capability string) bool {
	return slices.Contains(manifest.Capabilities, capability)
}

func checkBootstrapStatus(out io.Writer, res *doctorResult, manifest scaffold.Manifest, status api.BootstrapResult) {
	if status.Mode != "test" {
		res.fail(out, "project is not in test mode")
	} else {
		res.pass(out, "test mode active")
	}

	if status.Project.ID != manifest.ProjectID {
		res.fail(out, "platform project identity does not match the local manifest")
	}
	if manifest.ServerKeyID != "" {
		if status.Credentials.Server == nil || status.Credentials.Server.ID != manifest.ServerKeyID ||
			!sameScopes(status.Credentials.Server.Scopes, []string{"payments:read", "payments:write"}) {
			res.fail(out, "server credential is missing, revoked, or does not match the manifest")
		} else {
			res.pass(out, "server credential active with payments:read/write")
		}
	}
	if manifest.CheckoutKeyID != "" {
		if status.Credentials.Checkout == nil || status.Credentials.Checkout.ID != manifest.CheckoutKeyID ||
			!sameScopes(status.Credentials.Checkout.Scopes, []string{"checkout:write"}) {
			res.fail(out, "checkout credential is missing, revoked, or does not match the manifest")
		} else {
			res.pass(out, "browser credential active with checkout:write only")
		}
	}
	if status.Simulator.Ready {
		res.pass(out, "sandbox simulator ready")
	} else {
		res.fail(out, "sandbox simulator is not ready")
	}
	if manifest.Origin != "" {
		if status.Checkout.OriginAllowed {
			res.pass(out, "checkout origin allowed (%s)", manifest.Origin)
		} else {
			res.fail(out, "checkout origin is not allowed (%s)", manifest.Origin)
		}
	}
}

func sameScopes(got, want []string) bool {
	got = slices.Clone(got)
	want = slices.Clone(want)
	slices.Sort(got)
	slices.Sort(want)
	return slices.Equal(got, want)
}

func checkAppURL(ctx context.Context, out io.Writer, res *doctorResult, target string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		res.fail(out, "invalid --app-url (%v)", err)
		return
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		res.fail(out, "could not reach checkout demo at %s (%v)", target, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		res.pass(out, "checkout demo reachable (%d)", resp.StatusCode)
	} else {
		res.fail(out, "checkout demo returned %d", resp.StatusCode)
	}
}

func checkOptionalAppURL(
	ctx context.Context,
	out io.Writer,
	res *doctorResult,
	target string,
	devCommand []string,
) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		res.warn(out, "could not construct checkout demo URL %s (%v)", target, err)
		return
	}
	resp, err := (&http.Client{Timeout: 1500 * time.Millisecond}).Do(req)
	if err != nil {
		if len(devCommand) > 0 {
			res.warnr(
				out,
				strings.Join(devCommand, " "),
				"checkout app is not running (%s)", target,
			)
		} else {
			res.warn(out, "checkout app is not running (%s)", target)
		}
		return
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		res.pass(out, "checkout demo reachable (%d)", resp.StatusCode)
	} else {
		res.warn(out, "checkout demo returned %d at %s", resp.StatusCode, target)
	}
}

func runningInCI() bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv("CI")))
	return value != "" && value != "0" && value != "false"
}

// doctorProbePayload builds a probe in the production delivery envelope: the
// event named in `event` (with the legacy `type` kept so handlers written
// against the old scaffolds still recognise it), plus the replay fields the
// outbound dispatcher signs INTO the body — delivery_id, attempt and
// signature_timestamp. Probing with a thinner payload than production sends is
// how a handler can pass doctor and still no-op on a real delivery.
//
// That is not a hypothetical. This probe used to send `payment.succeeded`,
// which the platform does not have: a terminal outcome is delivered as
// `payment.updated` carrying the result in `data.status`. Every scaffold
// matched the probe, so doctor went green against a handler whose switch would
// fall through on every real delivery — the local loop agreed with itself and
// disagreed with production. The envelope below is the one
// internal/usecase/payments builds, field for field.
func doctorProbePayload(sentAt time.Time) (payload []byte, deliveryID, timestamp string) {
	deliveryID = "evtd_doctor_" + uuid.NewString()
	timestamp = sentAt.UTC().Format(time.RFC3339)

	payload = []byte(fmt.Sprintf(
		`{"event":"payment.updated","type":"payment.updated",`+
			`"org_id":"org_doctor","api_version":"2026-03-05","mode":"sandbox",`+
			`"data":{"id":"doctor_check","status":"succeeded","amount":100,`+
			`"currency":"GHS"},"timestamp":%q,`+
			`"delivery_id":%q,"attempt":1,"signature_timestamp":%q}`,
		timestamp, deliveryID, timestamp,
	))

	return payload, deliveryID, timestamp
}

// checkWebhookEndToEnd proves the handler's signature verification both ways —
// a correctly signed synthetic event must be accepted, and the same payload
// with a tampered signature must be rejected — and then probes replay
// protection with a correctly signed but 20-minute-old delivery.
func checkWebhookEndToEnd(ctx context.Context, out io.Writer, res *doctorResult, url, secret string) {
	now := time.Now()

	payload, deliveryID, timestamp := doctorProbePayload(now)

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	goodSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	status, err := postWebhook(ctx, url, payload, goodSig, deliveryID, timestamp)

	switch {
	case err != nil:
		res.fail(out, "could not reach %s (%v) — is your dev server running?", url, err)

		return
	case status >= 200 && status < 300:
		res.pass(out, "signed test event accepted (%d)", status)
	default:
		res.fail(out, "signed test event REJECTED (%d) — check that the handler reads REEVIT_WEBHOOK_SECRET and verifies the raw body", status)
	}

	// Tampered signature must NOT be accepted.
	status, err = postWebhook(ctx, url, payload, "sha256="+strings.Repeat("0", 64), deliveryID, timestamp)

	switch {
	case err != nil:
		res.warn(out, "tampered-signature check could not run (%v)", err)
	case status >= 200 && status < 300:
		res.fail(out, "TAMPERED event was accepted (%d) — the handler is not verifying signatures", status)
	default:
		res.pass(out, "tampered event rejected (%d)", status)
	}

	// A correctly signed delivery from 20 minutes ago is a captured replay,
	// not a delivery. This warns rather than fails: older scaffolds and
	// hand-written handlers legitimately have no timestamp check, and under
	// --strict the warning still fails the run.
	stalePayload, staleID, staleTimestamp := doctorProbePayload(now.Add(-20 * time.Minute))

	staleMAC := hmac.New(sha256.New, []byte(secret))
	staleMAC.Write(stalePayload)

	status, err = postWebhook(ctx, url, stalePayload, "sha256="+hex.EncodeToString(staleMAC.Sum(nil)), staleID, staleTimestamp)

	switch {
	case err != nil:
		res.warn(out, "stale-timestamp check could not run (%v)", err)
	case status >= 200 && status < 300:
		res.warnr(out, "reevit init --overwrite",
			"handler accepted a 20-minute-old signature; it has no replay window")
	default:
		res.pass(out, "stale event rejected (%d)", status)
	}
}

// checkWebhookE2E proves the ENTIRE pipeline: a real sandbox payment through
// the simulator produces a platform-generated event, which is delivered to
// the handler with a production-shaped envelope and signature. This is what
// production deliveries will look like, end to end.
func checkWebhookE2E(cmd *cobra.Command, out io.Writer, res *doctorResult, targetURL, secret string) {
	c, err := client()
	if err != nil {
		res.fail(out, "e2e needs a logged-in CLI: %v", err)

		return
	}

	if c.Mode() != "test" {
		res.fail(out, "the e2e check only runs in test mode (REEVIT_MODE=%s)", c.Mode())

		return
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), 90*time.Second)
	defer cancel()

	events := make(chan api.SSEEvent, 16)
	streamErr := make(chan error, 1)

	sink := &e2eEventSink{out: events}

	go func() {
		streamErr <- c.Stream(ctx, "/events/stream?mode=test", sink.accept)
	}()

	// Let the stream establish before creating the payment, so the resulting
	// events can't race past us.
	select {
	case err := <-streamErr:
		res.fail(out, "could not open the event stream (%v)", err)

		return
	case <-time.After(1500 * time.Millisecond):
	}

	paymentID, _, err := triggerSimulatorEvent(ctx, c, "payment.succeeded", triggerAmounts["payment.succeeded"], "GHS")
	if err != nil {
		res.fail(out, "could not create a sandbox payment via the simulator (%v)", err)

		return
	}

	sink.arm(paymentID)

	res.pass(out, "sandbox payment created through the real pipeline (%s)", paymentID)

	for {
		select {
		case <-ctx.Done():
			res.fail(out,
				"timed out waiting for the platform event (90s) — check `reevit listen` works for this account (%d events seen, none for this payment)",
				sink.unrelated.Load())

			return
		case err := <-streamErr:
			res.fail(out, "event stream dropped before the event arrived (%v)", err)

			return
		case evt := <-events:
			status, err := forwardPlatformEvent(ctx, targetURL, secret, evt)

			switch {
			case err != nil:
				res.fail(out, "could not deliver the platform event to %s (%v)", targetURL, err)
			case status >= 200 && status < 300:
				res.pass(out, "platform event delivered and accepted by your handler (%d)", status)
			default:
				res.fail(out, "your handler rejected the real platform event (%d) — its envelope differs from the synthetic one; check your parsing", status)
			}

			return
		}
	}
}

// e2eEventSink filters the account's event stream down to the one payment the
// e2e check created.
//
// Filtering in the stream callback matters: the channel is small and a busy
// account can emit more unrelated events than it holds while we wait, and the
// old `select … default:` silently discarded the overflow — including, on a
// busy account, the very event the check exists to observe.
//
// The payment id is only known after the simulator call returns, so events
// that arrive before then are parked in pending and re-filtered by arm rather
// than thrown away, which would reintroduce the same race at a smaller scale.
type e2eEventSink struct {
	mu      sync.Mutex
	match   string
	pending []api.SSEEvent

	out       chan api.SSEEvent
	unrelated atomic.Int64
}

// e2ePendingCap bounds the pre-arm buffer so a firehose cannot grow it without
// limit during the 1.5s settle plus the intent POST.
const e2ePendingCap = 256

func (s *e2eEventSink) accept(evt api.SSEEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.match == "" {
		if len(s.pending) < e2ePendingCap {
			s.pending = append(s.pending, evt)
		} else {
			s.unrelated.Add(1)
		}

		return
	}

	s.deliverLocked(evt)
}

// arm fixes the payment id to match on and replays what arrived before it was
// known. Callers hold no lock.
func (s *e2eEventSink) arm(paymentID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.match = paymentID

	for _, evt := range s.pending {
		s.deliverLocked(evt)
	}

	s.pending = nil
}

func (s *e2eEventSink) deliverLocked(evt api.SSEEvent) {
	if !strings.Contains(evt.Data, s.match) {
		s.unrelated.Add(1)

		return
	}

	select {
	case s.out <- evt:
	default:
	}
}

// forwardPlatformEvent wraps a streamed event in the production delivery
// envelope (delivery id, attempt, signature timestamp inside the SIGNED
// body) and POSTs it — the same shape `reevit listen` and real deliveries use.
func forwardPlatformEvent(ctx context.Context, targetURL, secret string, evt api.SSEEvent) (int, error) {
	envelope := envelopeFor(evt)

	// Unique per delivery: a handler that dedupes on delivery id — what
	// production expects — reported as broken when doctor reused one id.
	deliveryID := "evtd_doctor_" + uuid.NewString()

	ts := time.Now().UTC().Format(time.RFC3339)
	envelope["delivery_id"] = deliveryID
	envelope["attempt"] = 1
	envelope["signature_timestamp"] = ts

	body, err := json.Marshal(envelope)
	if err != nil {
		return 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Reevit-Signature", SignBody(secret, body))
	req.Header.Set("X-Reevit-Delivery-ID", deliveryID)
	req.Header.Set("X-Reevit-Delivery-Attempt", "1")
	req.Header.Set("X-Reevit-Mode", "sandbox")
	req.Header.Set("X-Reevit-Signature-Timestamp", ts)

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	_, _ = io.Copy(io.Discard, resp.Body)

	return resp.StatusCode, nil
}

// postWebhook sends a probe with the headers a real delivery carries, so a
// handler that reads the replay fields from headers rather than the body sees
// the same thing production sends it.
func postWebhook(ctx context.Context, url string, payload []byte, signature, deliveryID, timestamp string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Reevit-Signature", signature)
	req.Header.Set("X-Reevit-Delivery-ID", deliveryID)
	req.Header.Set("X-Reevit-Delivery-Attempt", "1")
	req.Header.Set("X-Reevit-Signature-Timestamp", timestamp)

	client := &http.Client{Timeout: 10 * time.Second}

	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	_, _ = io.Copy(io.Discard, resp.Body)

	return resp.StatusCode, nil
}

func printDoctorSummary(out io.Writer, res *doctorResult) {
	fmt.Fprintln(out)

	switch {
	case res.failures > 0:
		// Two lines, because they answer two questions: what did it find, and
		// what do I do now. The old single sentence answered the second and
		// left the counts to be inferred from scrollback.
		tally := plural(res.failures, "problem")
		if res.warnings > 0 {
			tally += ", " + plural(res.warnings, "warning")
		}

		fmt.Fprintln(out, res.sty.Bold(tally+"."))
		// The glyph in the sentence has to be the same one the failing lines
		// carry, whichever mode we are in — and it is painted on its own, so
		// its reset cannot end the bold halfway through the sentence.
		fmt.Fprintf(out, "%s %s %s\n",
			res.sty.Bold("Fix the"),
			marker(res.sty.Failure("")),
			res.sty.Bold("items above and run `reevit doctor` again."),
		)
	case res.warnings > 0:
		fmt.Fprintln(out, res.sty.Bold(fmt.Sprintf(
			"Setup looks good (%s).", plural(res.warnings, "warning"),
		)))
	default:
		fmt.Fprintln(out, res.sty.Bold("Everything checks out."))
	}
}

// shortDialCause reduces a transport failure to the part that tells the user
// what to change. api.Client wraps them as
//
//	request GET /payments: Get "http://host/v1/payments": dial tcp …: connection refused
//
// The first clause restates a request the user did not make by hand, and the
// second repeats a base URL doctor printed one line earlier; only the tail is
// news.
func shortDialCause(err error) string {
	cause := err.Error()

	if rest, ok := strings.CutPrefix(cause, "request "); ok {
		if _, after, found := strings.Cut(rest, ": "); found {
			cause = after
		}
	}

	// net/http prefixes its own errors with `Get "<url>": `. Cutting on the
	// closing quote keeps URLs that contain ": " (a port, say) intact.
	if quoted := strings.Index(cause, `": `); quoted >= 0 && strings.Contains(cause[:quoted], `"`) {
		cause = cause[quoted+len(`": `):]
	}

	return cause
}

// plural renders a count with its noun: "1 problem", "2 problems".
func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, word)
	}

	return fmt.Sprintf("%d %ss", n, word)
}

func init() {
	doctorCmd.Flags().StringVar(&doctorWebhookURL, "webhook-url", "", "your running app's webhook endpoint, e.g. http://localhost:3000/api/webhooks/reevit")
	doctorCmd.Flags().StringVar(&doctorAppURL, "app-url", "", "your running checkout demo URL, e.g. http://localhost:3000/reevit-demo")
	doctorCmd.Flags().BoolVar(&doctorE2E, "e2e", false, "also fire a REAL sandbox payment through the simulator and deliver the resulting platform event to --webhook-url")
	doctorCmd.Flags().BoolVar(&doctorStrict, "strict", false, "treat warnings as failures (useful in CI)")

	rootCmd.AddCommand(doctorCmd)
}
