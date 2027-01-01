# Jokes

[![CI](https://github.com/apimgr/jokes/actions/workflows/ci.yml/badge.svg)](https://github.com/apimgr/jokes/actions/workflows/ci.yml) [![Release](https://img.shields.io/github/v/release/apimgr/jokes)](https://github.com/apimgr/jokes/releases) [![License](https://img.shields.io/github/license/apimgr/jokes)](LICENSE.md) [![Docs](https://img.shields.io/badge/docs-repository-blue)](https://github.com/apimgr/jokes/tree/main/docs)

---

## About

Jokes is a Go service for browsing and retrieving a curated joke collection. It includes a public read-only joke API, a server-rendered web catalog, GraphQL, an authenticated MCP endpoint, and the companion `jokes-cli`. The server embeds its dataset and web assets in the binary and does not require an external runtime service or user account.

## Features

- Versioned REST API with random, category, ID, search, and paginated collection endpoints
- GraphQL query endpoint and browser query editor
- Authenticated, read-only Streamable HTTP MCP tools
- Server-rendered catalog, category, search, random, and joke detail pages
- Guest theme and language preferences, owner-token management, and preference sync
- Localized interface in six languages, including right-to-left Arabic
- Reporting, public privacy and security pages, health reporting, and API references
- Configurable IP allowlists and permanent blocks, with persisted temporary blocks for detected request floods
- Installable web interface with offline support for public pages
- Companion `jokes-cli` for shell use and structured output
- Embedded joke corpus with no runtime database dependency for joke data

## Production

### Binary installation

Download a release from [GitHub Releases](https://github.com/apimgr/jokes/releases/latest). Releases include server and CLI binaries for Linux, macOS, Windows, and FreeBSD on amd64 and arm64.

| Platform | Server binary | CLI binary |
|---|---|---|
| Linux amd64 / arm64 | `jokes-linux-{amd64,arm64}` | `jokes-cli-linux-{amd64,arm64}` |
| macOS Intel / Apple Silicon | `jokes-darwin-{amd64,arm64}` | `jokes-cli-darwin-{amd64,arm64}` |
| Windows amd64 / arm64 | `jokes-windows-{amd64,arm64}.exe` | `jokes-cli-windows-{amd64,arm64}.exe` |
| FreeBSD amd64 / arm64 | `jokes-freebsd-{amd64,arm64}` | `jokes-cli-freebsd-{amd64,arm64}` |

For Linux amd64:

```bash
curl -q -LSsf -o jokes https://github.com/apimgr/jokes/releases/latest/download/jokes-linux-amd64
chmod +x jokes
sudo install -m 0755 jokes /usr/local/bin/jokes
jokes --help
```

For macOS, download the matching Darwin binary (`jokes-darwin-amd64` for Intel or `jokes-darwin-arm64` for Apple Silicon), then make it executable and clear the quarantine attribute:

```bash
chmod +x jokes
xattr -d com.apple.quarantine ./jokes 2>/dev/null || true
```

For FreeBSD, download the matching artifact, make it executable with `chmod +x jokes`, and install it in a directory on your `PATH`. For Windows, download the matching `.exe` and add its directory to `%PATH%`. The release matrix above covers both server and CLI artifacts for every supported OS/architecture pair.

### Docker

Review the port and persistent volume settings in [docker/docker-compose.yml](docker/docker-compose.yml), then start the service:

```bash
docker compose -f docker/docker-compose.yml up -d
```

The supplied Compose configuration publishes the service at `172.17.0.1:64580`. Adjust the address and mounts for your machine before deployment.

### Run the server

Run `jokes` to start the server in the foreground. Its startup banner adapts to the terminal width and reports available listener and overlay addresses. When no configured host name is available, the server detects its public addresses for display URL resolution. On first start, the server creates its configuration and secret files in the configured directories, then initializes persistent application state. The operator token is printed once at first start; save it securely. See the [installation guide](docs/installation.md) for service installation and platform-specific startup instructions.

The server binary supports service installation and lifecycle commands for the detected operating-system service manager, including Windows services. Non-root Linux systemd and macOS installs use per-user services. Review the generated service definition and its user, paths, and environment before starting it. The repository installer scripts support systemd on Linux and LaunchDaemon on macOS.

## Client

Download the matching `jokes-cli` release binary for your platform. On Linux amd64:

```bash
curl -q -LSsf -o jokes-cli https://github.com/apimgr/jokes/releases/latest/download/jokes-cli-linux-amd64
chmod +x jokes-cli
sudo install -m 0755 jokes-cli /usr/local/bin/jokes-cli
```

On macOS and FreeBSD, make the downloaded CLI binary executable with `chmod +x jokes-cli`; on macOS, clear its quarantine attribute with `xattr -d com.apple.quarantine ./jokes-cli 2>/dev/null || true`.

Joke retrieval is public and does not require a token. Set the server URL before using the examples:

```bash
: "${JOKES_SERVER_PRIMARY:?Set JOKES_SERVER_PRIMARY to the deployed API base URL}"
jokes-cli --server "$JOKES_SERVER_PRIMARY" --search programming --limit 5
jokes-cli --server "$JOKES_SERVER_PRIMARY" search programming --limit-to programming,science --exclude dark --first-name Ada --last-name Lovelace
jokes-cli --server "$JOKES_SERVER_PRIMARY" --category dadjokes
jokes-cli --server "$JOKES_SERVER_PRIMARY" --id "$JOKE_ID" --format json
jokes-cli --server "$JOKES_SERVER_PRIMARY" homepage --format json
jokes-cli --server "$JOKES_SERVER_PRIMARY" health
jokes-cli --help
```

See the [CLI reference](docs/cli.md) for options, configuration, shell integration, and operator commands.

## Configuration

The server creates `server.yml` and `secrets.yml` in its configuration directory. Optional operator-managed overrides use `server.d/`; the server does not create drop-in files. `I2P_ENABLED` seeds `i2p.enabled` only when the server creates its first configuration; `server.yml` controls it afterward. Terminal output supports `output.color` and `output.emoji`; `JOKES_OUTPUT_COLOR` and `--color` accept `auto` or supported truthy/falsey values; `JOKES_OUTPUT_EMOJI` accepts a truthy/falsey value, while a non-empty `NO_COLOR` always disables color and emojis. This build enables a one-time startup reset for installs older than its reset cutoff. The server deletes application configuration, database contents, data, cache, logs except the audit log, and backups; it keeps database connection settings, SSL/Tor/I2P state, and the audit log. The `jokes-cli` reset deletes its profiles, tokens, data, cache, and logs, while keeping its `ssl/`, `tor/`, `i2p/`, and audit log. Neither reset makes a backup; deleted data cannot be restored, and operators must reconfigure. See the [configuration guide](docs/configuration.md) for paths, keys, defaults, and secret handling.

## API

Joke retrieval routes are public and read-only. Public joke IDs are opaque UUIDs; numeric IDs from the embedded corpus are never exposed. Owner token management uses the UUID returned in each linked token record for reveal, rotate, update, and revoke routes. The service provides REST under `/api/v1/`, GraphQL at `/api/v1/server/graphql`, the OpenAPI document at `/api/v1/server/swagger`, and browser references at `/server/docs/swagger` and `/server/docs/graphql`.

```bash
: "${JOKES_SERVER_URL:?Set JOKES_SERVER_URL to the deployed API base URL}"
curl -q -LSsf "$JOKES_SERVER_URL/api/v1/jokes/random"
curl -q -LSsf "$JOKES_SERVER_URL/api/v1/jokes/search?q=programming&limit=10"
curl -q -LSsf "$JOKES_SERVER_URL/api/v1/jokes/categories"
```

The [API reference](docs/api.md) lists pages, discovery paths, endpoint methods, response formats, and authentication requirements. See [integrations](docs/integrations.md) for GraphQL, OpenAPI, MCP, and CORS.

## Other

Documentation source is in `docs/` and uses the MkDocs configuration in `mkdocs.yml`. The Read the Docs project has not been registered yet. The [security guide](docs/security.md) explains token handling and protected endpoints. See the [translation guide](docs/translating.md) to contribute a locale. The project owner states that the joke corpus is their own work and is in the public domain; the application's MIT license applies to the code.

## Development

Contributors need Docker and Make. Go builds and tests run in the configured Docker toolchain:

```bash
make build
make lint
make test
```

`make lint` runs Go vet, staticcheck, ShellCheck, and `shfmt` in Docker without running tests. `make test` runs those static checks plus vulnerability scanning, unit tests, the configured coverage gate, and the basic Docker binary and server-page smoke tests.
`make test` runs Go vet, staticcheck, vulnerability scanning, shell lint and format checks, unit tests, the configured coverage gate, and the basic Docker binary and server-page smoke tests. Add `INCUS=1 INCUS_MODE=systemd` (or `openrc` / `all`) for service integration. Run `./tests/incus.sh` or `./tests/e2e.sh` directly for optional service or browser checks. See the [development guide](docs/development.md) for commands and test tiers.

Run `./tests/database_compatibility.sh` for the manual SQLite, libSQL, PostgreSQL, MySQL, MariaDB, and MSSQL suite. It checks year-2038/9999 round trips and seeds an initialized empty remote schema from a SQLite restore while preserving live secrets. The runner starts disposable database containers and is also invoked by scheduled CI workflows; it is not part of `make test`.

### Docker build

For a local-only image, use `docker buildx build --platform linux/amd64 --load -t jokes:latest -f docker/Dockerfile .`. `make docker` builds and loads a local image for the machine's platform; it does not push to a registry.

## Disclaimer

This software is provided “as is,” without warranty of any kind. Evaluate it before production use and protect your deployment credentials and data.

- The project provides no professional, legal, financial, or other advisory service.
- Third-party services connected to a deployment are governed by their own terms and policies.
- No software can be guaranteed free of vulnerabilities; review the security guide before exposing a deployment.
- The project owner states that the joke corpus is their own work and in the public domain; that statement is separate from the MIT license for the application code.

## License

The application code is licensed under MIT. See [LICENSE.md](LICENSE.md) for dependency attribution. The project owner states that the joke corpus is their own work and is in the public domain.
