# 0.8.0 — 2026-12-02

The output of `init`, `doctor`, `login` and `trigger` is now a checklist. A
step that went well is one line. A step with a warning or a failure stays open
and lists only the rows to fix, each with the command that fixes it:

```
✓ Credentials     API key configured (test mode) · key authenticates
✗ Project         nextjs project
│  ✗ project manifest is missing
│    → reevit init
```

On a terminal the step in progress shows on one line that is replaced by its
result. Piped output, `NO_COLOR`, `--no-color` and accessible mode get the same
lines with no escape sequences. `--json` documents and `--quiet` output are
unchanged, byte for byte.

`reevit trigger` with no event asks which one to fire. Without a terminal it is
still a usage error.

Security:

- The API URL (`REEVIT_API_URL`, or `base_url` in the config file) must be
  `https`. Plain `http` is accepted for `localhost` only. A URL with a
  username, password, query string or fragment is refused.
- The CLI no longer follows a redirect from the API.
- `reevit listen --forward-to` must point at this machine. Pass
  `--allow-remote` to send signed events anywhere else.
- Saving the config file sets it to owner-only (0600) even when the file
  already existed with wider permissions.
- `reevit login --help` shows `--key -` for live keys.

Breaking for scripts that read stderr: the human-readable lines changed. Use
`--json`.

# 0.7.3 — 2026-11-24

`reevit listen` stops when the API keeps refusing the key. A revoked or
expired key used to be retried every 30 seconds for as long as the terminal
stayed open. After three refusals in a row (401 or 403) it now exits with
status 1, the API's own reason, and a hint to run `reevit login`. A refusal
that does not repeat is waited out like any other dropped stream; rate limits,
server errors and clean closes reconnect as before.

The stream's error carries the code and message from the API's response
instead of a fixed "event stream rejected".

# 0.7.2 — 2026-11-02

The generated webhook handlers dispatch production `event` envelopes and
the legacy `type` envelope. Successful and failed payments arrive as
`payment.updated`, with the outcome in `data.status`; handlers no longer
wait for `payment.succeeded` or `payment.failed` event names.

The generated Python webhook handler now imports on Python 3.9 (the default
`python3` on macOS); it previously failed at import time with a `TypeError`.

These fixes are already on `main`, together with executable generated-handler
tests. Release 0.7.1 predates them. Preparing this release changes the npm
wrapper version without duplicating the template implementation.

Before tagging `v0.7.2`:

```sh
go build ./...
go vet ./...
go test ./... -count=1
go test ./internal/scaffold -run 'Test.*WebhookTemplateDispatchesOnEvent|TestEveryWebhookTemplateDispatchesOnEvent|TestNoWebhookTemplateNamesAnEventWeDoNotSend' -count=1
REEVIT_EXTERNAL_ADAPTER_TEST=1 go test ./internal/scaffold -run '^TestExternalGenerated' -count=1
```

The external generated-project checks use the current published Reevit SDKs:
React, Vue, and Svelte 0.11.0; core 0.9.1; Node 0.10.2; Go v0.11.0;
Python 0.11.0; and PHP 0.3.0. These are registry releases, rather than the
unpublished SDK improvement candidates being prepared separately.

All generated adapter groups passed against those versions on October 4, 2026:
Next App and Pages Router, React Vite, Express, Go, FastAPI, Flask, Django,
generic Python, PHP, Laravel, Vue Vite, Svelte Vite, Nuxt, and SvelteKit.
These checks compile or import the generated sources and check PHP syntax;
provider payment execution still needs its own sandbox validation.

To retain generated sources and dependency locks for independent review, set
`REEVIT_EXTERNAL_ARTIFACT_DIR` to an empty artifact directory when running the
external checks. Without that variable, the fixtures use temporary directories
that Go removes after the test run.

The release now includes Windows ARM64, matching the platforms already declared
by the npm wrapper. Verify all six platform archives and the actual packed npm
installer before tagging:

```sh
goreleaser check
node scripts/prepare-release.cjs /absolute/path/to/a-new-artifact-directory
```

This uses a local GoReleaser snapshot with version 0.7.2, builds macOS, Linux,
and Windows archives for both architectures, and runs the packed install script
with local archive responses. The generated checksums and executable build
metadata are checked for every target; `--version` runs on the host's native
target. Other platform binaries are cross-compiled, so their terminal behavior
still needs native smoke testing. `release-evidence.json` records the source
commit, archive fingerprints, and whether the checkout was dirty. Use a clean
committed checkout for the final review artifact. Existing output directories
are rejected; this command never creates a tag or publishes anything.

Local checks on October 4, 2026 passed for all six packed installs, including
Windows ARM64, with native macOS ARM64 reporting `reevit version 0.7.2`.

Follow the repository's releasing instructions after reviewing the complete
changes since 0.7.1. Tagging publishes GitHub binaries, Homebrew, and npm;
none of those publishing actions are part of this preparation.
