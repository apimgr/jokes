# Development

## Prerequisites

Docker and Make are used for Go builds, tests, and analysis. The Makefile uses `casjaysdev/go:latest` and builds with CGO disabled.

## Build and checks

```bash
make build
make test
```

`make build` starts with `clean`, then creates server and CLI binaries for Linux, macOS, Windows, and FreeBSD on amd64 and arm64. Build output goes to `${TMPDIR:-$HOME/.local/tmp}/apimgr/jokes/go/bin/`; release output goes to the sibling `go/release/` directory. `make clean` removes only those project-scoped output directories. `make test` runs `go vet`, `staticcheck`, `govulncheck`, ShellCheck, `shfmt`, Go tests with coverage data conversion and the configured coverage floor, then the basic Docker binary and server-page smoke checks. Add `INCUS=1 INCUS_MODE=systemd` (or `openrc` / `all`) for service integration tests. Go checks run in the configured toolchain container. The Makefile has exactly six targets: `build`, `test`, `release`, `docker`, `clean`, and `help`.

`make release` creates stripped production binaries for the same platform matrix, plus an unprefixed `version.txt`, source archive, and SHA-256/SHA-512 manifests under `$PROJECT_TMP_DIR/go/release/`. It builds artifacts locally and never tags or publishes them. `make clean` is the explicit housekeeping command for removing the project-scoped `go/bin/` and `go/release/` output directories.

## Docker integration smoke checks

`make test` calls `./tests/run_tests.sh` after the Go checks. The runner builds local-platform debug server and CLI binaries directly in the `casjaysdev/go:latest` container into a private per-run directory under `$PROJECT_TMP_DIR/runs/`; it never invokes a Makefile build target. It then runs the basic tier in a disposable Alpine container with Tor and i2pd installed. The suite checks version/help, binary information and renaming, API routes and content negotiation, server-rendered HTML/text pages, themed errors, the five operator-token outcomes, and the CLI health/category reads using a newly linked read token. It checks Tor and I2P health, hostname/key persistence, health status mapping, path redaction, and the `REQUIRE_OVERLAY=1` failure policy. Temporary runtime files and binaries are removed with the run directory on exit. Run `./tests/docker.sh` to run only this basic tier. Both scripts require Docker.

Run `./tests/database_compatibility.sh` separately when changing a SQL driver, schema, or date/time mapping. It starts disposable libSQL, PostgreSQL, MySQL, MariaDB, and MSSQL containers and runs the store boundary test alongside SQLite, checking exact signed 64-bit epoch values and matching UTC timestamps through year 9999. This manual suite is not part of `make test`; the scheduled CI workflows run it weekly.

## On-demand integration and browser checks

Run `./tests/incus.sh [systemd|openrc|all]` or `make test INCUS=1 INCUS_MODE=systemd` to exercise service installation, restart/start/stop, boot persistence, API and page routes, operator and owner-token boundaries, linked-token CLI reads, MCP access, and Tor/I2P reporting in Debian systemd and Alpine OpenRC Incus containers. The default mode is `all`; Incus must be installed and available. It builds local-platform binaries directly with the toolchain container into `$PROJECT_TMP_DIR/go/bin/`; each init-system run uses a uniquely named Incus instance, and temporary runtime data is removed on exit. Set `REQUIRE_OVERLAY=1` when missing Tor/I2P bootstrap must fail instead of producing a network-unavailable skip.

Run `./tests/e2e.sh` for the optional SSR, no-JavaScript, and browser E2E tiers. It builds the local-platform debug server binary directly with the project Go image into that run's private project-scoped temporary directory, then runs tagged tests in Docker with a headless Chromium sidecar. The browser tier covers registered pages and error pages across the PART 16 viewport, theme, and direction matrix; checks layout bounds, form labels, hit targets, page text, accessibility, and cumulative layout shift; and verifies navigation and PWA behavior. Set `E2E_TEST_PATTERN='^TestBrowserPWA'` to run only tests whose names match the Go test regular expression. Set `E2E_TEST_PATTERN='^TestBrowserResponsiveAccessibilityMatrix$' E2E_ACCESSIBILITY_PATH=/` to focus the responsive matrix on one registered page while diagnosing it. These checks are opt-in and do not run from `make test`. Set `E2E_KEEP_ARTIFACTS=1` to retain the run’s private server logs and fixtures under the project-scoped temporary directory when diagnosing a failure.

The browser layout matrix uses 320×640, 375×812, 390×844, both sides of the 640/768/1024/1280px breakpoints, 768×1024, 820×1180, 1024×768, 1280×800, 1440×900, and 1920×1080. It checks dark/light/auto themes and English/Arabic direction, including a 200% text zoom and long-string plus 0/1/25-item stress fixtures. Accessibility uses the pinned axe-core 4.14.0 MPL-2.0 asset; its upstream URL, license, and SHA-256 are recorded in `tests/e2e/axe_core_provenance.md`.

`make docker` builds and loads a local image for the machine's platform; it does not push to a registry. For an explicit local platform, run `docker buildx build --platform linux/amd64 --load -t jokes:latest -f docker/Dockerfile .`.

The code is organized under `src/`; web templates and static assets are embedded in the server binary. Avoid committing generated binaries or runtime configuration.

Server-rendered pages are declared in `src/server/page_routes.go`. The app mounts that registry, and the server conformance test renders every registered page, the debug-only component gallery, and the shared error pages. Page-specific state-changing endpoints remain in the app route setup and are not treated as pages.

Runtime dataset health checks are registered in `src/health`; health responses evaluate their cached status callbacks in registration order and expose only stable keys and `ok`, `degraded`, or `error` values. Checks for disabled datasets are removed from the registry.

## Contributions

Keep changes scoped, update user documentation when behavior changes, and include tests for behavior changes. Review the repository’s AI.md and IDEA.md before changing implementation or product behavior.
