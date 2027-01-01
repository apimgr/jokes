# Development

## Prerequisites

Docker and Make are used for Go builds, tests, and analysis. The Makefile uses `casjaysdev/go:latest` and builds with CGO disabled.

## Build and checks

```bash
make build
make lint
make test
```

`make build` starts with `clean`, then creates server and CLI binaries for Linux, macOS, Windows, and FreeBSD on amd64 and arm64. Build output goes to `${TMPDIR:-$HOME/.local/tmp}/apimgr/jokes/go/bin/`; release output goes to the sibling `go/release/` directory. `make clean` removes only those project-scoped output directories. `make lint` runs `go vet`, `staticcheck`, ShellCheck, and `shfmt` in Docker without tests. `make test` runs those checks plus `govulncheck`, Go tests with coverage data conversion and the configured coverage floor, then the basic Docker binary and server-page smoke checks. Add `INCUS=1 INCUS_MODE=systemd` (or `openrc` / `all`) for service integration tests. Go checks run in the configured toolchain container. The Makefile exposes seven targets: `build`, `lint`, `test`, `release`, `docker`, `clean`, and `help`.

`make release` creates stripped production binaries for the same platform matrix, plus an unprefixed `version.txt`, source archive, and SHA-256/SHA-512 manifests under `$PROJECT_TMP_DIR/go/release/`. It builds artifacts locally and never tags or publishes them. `make clean` is the explicit housekeeping command for removing the project-scoped `go/bin/` and `go/release/` output directories.

## Docker integration smoke checks

`make test` calls `./tests/run_tests.sh` after the Go checks. The runner builds local-platform debug server and CLI binaries directly in the `casjaysdev/go:latest` container into a private per-run directory under `$PROJECT_TMP_DIR/runs/`; it never invokes a Makefile build target. It then runs the basic tier in a disposable Alpine container with Tor and i2pd installed. The suite checks version/help, binary information and renaming, API routes and content negotiation, server-rendered HTML/text pages, themed errors, the five operator-token outcomes, and the CLI health/category reads using a newly linked read token. It checks Tor and I2P health, hostname/key persistence, health status mapping, path redaction, and the `REQUIRE_OVERLAY=1` failure policy. Temporary runtime files and binaries are removed with the run directory on exit. Run `./tests/docker.sh` to run only this basic tier. Both scripts require Docker.

Run `./tests/database_compatibility.sh` separately when changing a SQL driver, schema, restore path, or date/time mapping. It starts disposable libSQL, PostgreSQL, MySQL, MariaDB, and MSSQL containers and runs the store boundary suite alongside SQLite, checking exact signed 64-bit epoch values and matching UTC timestamps through year 9999. It also seeds an initialized empty remote schema from a SQLite restore and verifies that live remote secrets remain unchanged. This manual suite is not part of `make test`; scheduled CI workflows run it weekly.

## On-demand integration and browser checks

Run `./tests/incus.sh [systemd|openrc|all]` or `make test INCUS=1 INCUS_MODE=systemd` to exercise service installation, restart/start/stop, boot persistence, API and page routes, operator and owner-token boundaries, linked-token CLI reads, MCP access, and Tor/I2P reporting in Debian systemd and Alpine OpenRC Incus containers. The default mode is `all`; Incus must be installed and available. It builds local-platform binaries directly with the toolchain container into `$PROJECT_TMP_DIR/go/bin/`; each init-system run uses a uniquely named Incus instance, and temporary runtime data is removed on exit. Set `REQUIRE_OVERLAY=1` when missing Tor/I2P bootstrap must fail instead of producing a network-unavailable skip.

Run `./tests/e2e.sh` for the optional SSR, no-JavaScript, and browser E2E tiers. It builds the local-platform debug server binary directly with the project Go image into that run's private project-scoped temporary directory, then runs tagged tests in Docker with a headless Chromium sidecar. The browser tier covers registered pages and error pages across the PART 16 viewport, theme, and direction matrix; checks layout bounds, form labels, hit targets, page text, accessibility, and cumulative layout shift; and verifies navigation and PWA behavior. Set `E2E_TEST_PATTERN='^TestBrowserPWA'` to run only tests whose names match the Go test regular expression. Set `E2E_TEST_PATTERN='^TestBrowserResponsiveAccessibilityMatrix$' E2E_ACCESSIBILITY_PATH=/` to focus the responsive matrix on one registered page while diagnosing it. These checks are opt-in and do not run from `make test`. Set `E2E_KEEP_ARTIFACTS=1` to retain the run’s private server logs and fixtures under the project-scoped temporary directory when diagnosing a failure.

The browser layout matrix uses 320×640, 375×812, 390×844, both sides of the 640/768/1024/1280px breakpoints, 768×1024, 820×1180, 1024×768, 1200px, 1280×800, 1440×900, and 1920×1080. Data/detail side-column widths are asserted at 1024, 1200, and 1440px. It checks dark/light/auto themes and English/Arabic direction, including a 200% text zoom and long-string plus 0/1/25-item stress fixtures. Accessibility uses the pinned axe-core 4.14.0 MPL-2.0 asset; its upstream URL, license, and SHA-256 are recorded in `tests/e2e/axe_core_provenance.md`.

`make docker` builds and loads a local image for the machine's platform; it does not push to a registry. For an explicit local platform, run `docker buildx build --platform linux/amd64 --load -t jokes:latest -f docker/Dockerfile .`.

The code is organized under `src/`; web templates and static assets are embedded in the server binary. Avoid committing generated binaries or runtime configuration.

Server-rendered pages are declared in `src/server/page_routes.go`. The app mounts that registry, and the server conformance test renders every registered page, the debug-only component gallery, and the shared error pages. Page-specific state-changing endpoints remain in the app route setup and are not treated as pages.

Runtime dataset health checks are registered in `src/health`; health responses evaluate their cached status callbacks in registration order and expose only stable keys and `ok`, `degraded`, or `error` values. Checks for disabled datasets are removed from the registry.

## Connection-capacity acceptance

This operator-run acceptance is separate from `make test`, CI, and routine
checklists. Run it only on a server host and separate load-generator host or
container provisioned for the target. Use a generator that can sustain the
connection and request contract below; this guide does not prescribe a
particular tool. Do not add a test-only endpoint or raise server limits to fit
an undersized host.

Before the run, record CPU count, memory, file-descriptor limits, and kernel
connection settings on both hosts. Provide enough generator source addresses
or hosts for 500,000 connections (one address has fewer than 65,000 source
ports), and add those addresses to `security.allowlist` for the run so the
per-IP limiter does not distort results. Keep the configured limits unchanged.
Record the temporary allowlist change and remove it after the run.

1. Open 5,000 connections (1% of the target) and measure the baseline p99 for
   `GET /server/healthz`.
2. Open real HTTP/1.1 keep-alive connections to the production server at no
   more than 5,000 new connections per second until 500,000 are open. Each
   connection must first request `GET /server/healthz`, then repeat that same
   request at staggered intervals shorter than half `limit.idle_timeout`
   (60 seconds with the default 120-second timeout). Count only connections
   that stay established and receive a valid response.
3. Hold the full target for three minutes after the ramp. After the ramp and
   the first 10% of the hold, record the hold baseline. During the hold,
   record p99 latency and resident memory, open descriptors, and goroutine or
   thread count. Each resource must stay within 10% of its hold baseline, with
   no steadily rising trend.
4. Without restarting the server, close connections above 10% of the target
   in steps of no more than 5,000 per second. After those closes are reclaimed,
   run the 10% soak for two minutes, keeping the same staggered health request
   pattern. Take a separate soak baseline 10% into this phase. Compare the end
   of the soak with that baseline, never with the full-target hold; memory,
   descriptors, and threads must each stay within 10%, with no steadily rising
   trend.
5. Record connection counts, request rates, valid-response counts, p99 values,
   both phase baselines and resource samples, process restarts or failures, and
   the host capacity/settings above. At the end of the hold, at least 99.9% of
   target connections must remain established and have received a valid
   response. At the end of the soak, at least 99.9% of the soak share must do
   so. Hold p99 must be no more than twice the 1% baseline p99. The process
   must not crash, restart, or be killed.

Write the report outside the checkout under
`${TMPDIR:-$HOME/.local/tmp}/apimgr/jokes/runs/{run-id}/`. State the first
failed criterion when a run fails. A 24-hour soak is a separate run and is
performed only when explicitly requested.

## Contributions

Keep changes scoped, update user documentation when behavior changes, and include tests for behavior changes. Review the repository’s AI.md and IDEA.md before changing implementation or product behavior.
