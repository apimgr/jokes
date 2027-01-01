# CLI client

The `jokes-cli` binary retrieves public jokes from a Jokes API server and writes results for terminal or shell-pipeline use. It does not require a token because the joke retrieval API is public.

```bash
jokes-cli --help
jokes-cli --server "$JOKES_SERVER_PRIMARY" --search programming --limit 5
jokes-cli --server "$JOKES_SERVER_PRIMARY" --category dadjokes
jokes-cli --server "$JOKES_SERVER_PRIMARY" --id "$JOKE_ID" --format json
jokes-cli --server "$JOKES_SERVER_PRIMARY" --count 3
jokes-cli --server "$JOKES_SERVER_PRIMARY" homepage --format json
jokes-cli --server "$JOKES_SERVER_PRIMARY" health
```

Set `JOKES_SERVER_PRIMARY` to the deployed API base URL before running these examples. The client also checks `DOMAIN` and `PORT`, `server.url` in `cli.yml`, then the embedded `OfficialSite`. Every candidate must pass `/api/autodiscover` and identify this project. Explicit flag or environment values that fail are errors; invalid configured and default values are skipped. A checked `--server` value is saved only when `server.url` is empty or invalid. Environment values are never saved. HTTPS is required except for localhost.

Set `JOKE_ID` to an opaque UUID copied from the `id` field in a joke API response. Numeric IDs in the embedded dataset are internal and are not accepted by public lookup routes.

## Flags

| Flag | Description |
|---|---|
| `--server URL` | API base URL; defaults to the embedded `OfficialSite` shown by `--help`, after candidate validation |
| `--config PROFILE` | Use a CLI configuration profile or a configuration file path |
| `--token TOKEN` | Bearer token for owner-scoped operations |
| `--token-file PATH` | Read the Bearer token from a file |
| `--category NAME` | Restrict retrieval to one category |
| `--limit-to CATEGORIES` | Include only comma-separated categories on random, list, and search requests |
| `--exclude CATEGORIES` | Exclude comma-separated categories on random, list, and search requests |
| `--first-name NAME`, `--last-name NAME` | Replace Chuck Norris's names in random, list, search, or get results |
| `--search TEXT` | Search joke text and categories |
| `--id UUID` | Retrieve a joke by public UUID |
| `--count N` | Number of random jokes, from 1 to 100 |
| `--limit N`, `--page N` | Page size and page for collection/search requests |
| `--format FORMAT` | Output as `table`, `json`, or `plain` |
| `--lang CODE` | Select a supported CLI language |
| `--color auto|on|off` | Color preference; any supported truthy/falsey value is accepted; a non-empty `NO_COLOR` always disables color and emojis |
| `--debug[=BOOL]` | Enable request diagnostics on stderr |
| `--update check|yes` | Check for a CLI update or install an available update |
| `--shell completions|init [SHELL]` | Print shell completions or shell initialization for bash, zsh, fish, sh, dash, ksh, or PowerShell |
| `--version` (`-v`), `--help` (`-h`) | Print version or usage information |

Completions are available for bash, zsh, fish, and PowerShell. `--shell completions sh|dash|ksh` returns a usage error because those shells do not provide programmable completion; `--shell init` for them prints a harmless comment line.

## Commands

| Command | Description |
|---|---|
| `health` | Check the server's public health endpoint and print its status |
| `homepage` | Retrieve the server's localized homepage data |
| `random` | Retrieve a random joke |
| `search` | Search joke text and categories |
| `get UUID` | Retrieve a joke by public UUID |
| `list` | List jokes |
| `categories` | List categories |
| `count` | Count jokes |

The `health` command is read-only and does not require a token. It exits nonzero when the health endpoint is unavailable or unhealthy; `--format json` prints the complete health response.

The server binary's `--status` probes its configured listener, prints Tor hidden-service and I2P eepsite state, and reports the last successful release-channel check from the database without contacting the release service. Update status is `available` or `current` only when the check is at most 48 hours old and was made by the running version; otherwise it is `unknown` with the last successful check time. A failed latest scheduled check is reported separately without replacing the last successful result. It reads the local I2P hostname file so operators can see the address even when public discovery is disabled.

When both a search and category are provided, the client sends the search request with category and result limit. If `--limit-to`, `--exclude`, `--first-name`, or `--last-name` is also set, it uses the collection endpoint so those filters are applied by the server. Otherwise, count greater than one selects random collection retrieval. Use `--help` on the installed binary for the authoritative flags for that release.

The selected language also applies to help headings, shell integration help, and Zsh completion descriptions. `--lang` takes effect before usage text is printed; the configured default language applies to regular command output after the CLI configuration is loaded.

The client creates `cli.yml` under its per-user configuration directory on first run. On Unix-like systems the default is `~/.config/apimgr/jokes/cli.yml`; on Windows it is `%APPDATA%\apimgr\jokes\cli.yml`. The `--config` flag accepts an absolute path, a path relative to the configuration directory, or a profile name. Relative `auth.token_file` paths resolve under the client's configuration directory; an explicit `--token-file` path applies only to that run. Configuration files may set the server URL/API version/timeout/retries, auth token or token-file, `output.format`, `output.quiet`, `output.verbose`, `terminal.color`, `terminal.emoji`, `terminal.pager`, theme and TUI options, logging, cache, display mode, update policy, default language, and project command flag defaults under `defaults.*`. For this client, project flag defaults include `category`, `limit_to`, `exclude`, `first_name`, `last_name`, `search`, `id`, `count`, `limit`, and `page`; `output.format` remains the format default. Keep token-bearing profiles private; the CLI writes them with owner-only permissions on Unix-like systems.

Before work begins, the client checks `app.spec_version` in its default `cli.yml`. A stale installation loses its CLI profiles, tokens, data, cache, and logs; `ssl/`, `tor/`, `i2p/`, and the audit log are kept. The reset does not back up deleted state, and the client must be configured again. `--help`, `--version`, and shell completion requests do not run the reset.

The interactive menu provides health, homepage data, random retrieval, search, ID lookup, collection and category listing, and counts.

`terminal.emoji` defaults to automatic terminal detection and may be set to `true` or `false` in `cli.yml`. Pipes, files, `TERM=dumb`, and a non-empty `NO_COLOR` always suppress emojis. The TUI uses the shared ANSI theme palette. Set `tui.theme` to `dark`, `light`, or `system`. System mode reads the final decimal field of `COLORFGBG`: background indices 0–6 select dark, 7–15 select light, and missing or invalid values select dark. TUI mode requires at least 20 terminal columns and displays an error below that width.

On the first interactive TUI launch without a configured server, setup asks for the server URL, an optional API token, whether to save the configuration, and whether to also set the selected profile as the default. It tests the connection before saving. Declining save keeps the entered values for the current run only; set-as-default copies the saved profile values to the default `cli.yml` when a named profile is active.

When no interactive terminal is available and no command is supplied, the CLI exits with usage status 2. Configure `server.url` in `cli.yml` or invoke a command with explicit arguments.

CLI logging accepts `logging.level`, `logging.file`, `logging.rotate`, and `logging.retention`. Defaults are `warn`, the per-user log path, `weekly,50MB`, and `none`. Rotation triggers accept `daily`, `weekly`, `monthly`, `yearly`/`annual`, `never`, and positive `MB` or `GB` sizes; combine time and size triggers with commas. Retention accepts `none`, `forever`, a count, `weekly:N`, `monthly:N`, or a duration such as `30d`, `12w`, or `6m`. HTTP response caching uses `cache.response_expiry` and `cache.max_size`; a zero expiry disables it.

The CLI checks `/api/autodiscover` on each invocation. `update.auto` defaults to `false`, so an interactive run asks before installing an available update and a non-interactive run leaves it alone. Set `update.auto: true` to allow a non-interactive invocation to install an available update without a prompt. Before staging an update, the client requires the release's `sha256.txt` and verifies the downloaded binary against its matching SHA-256 entry; a missing entry or mismatch stops the update. Installation retains the previous executable so it can restore it if replacement fails. `jokes-cli --update check` checks without installing, and `jokes-cli --update yes` explicitly installs an available version. A server-enforced `cli_min_version` blocks ordinary API requests when the installed client is too old.

Environment and terminal overrides:

| Variable | Effect |
|---|---|
| `JOKES_SERVER_PRIMARY` | Default API server URL |
| `JOKES_SERVER_TIMEOUT` | Override `server.timeout` for this run |
| `DOMAIN` | Server host or full URL, used when `JOKES_SERVER_PRIMARY` is unset |
| `PORT` | Port for `DOMAIN`; port 80 selects HTTP; ignored without `DOMAIN` or when it is a full URL |
| `JOKES_TOKEN` | Default Bearer token for owner-scoped operations |
| `TOKEN` | Fallback Bearer token when `JOKES_TOKEN` is unset; never saved to `cli.yml` |
| `JOKES_OUTPUT_FORMAT` | Default output format |
| `JOKES_DEBUG` | Enable request debugging; `output.verbose` adds request details when set in `cli.yml` |
| `JOKES_OUTPUT_COLOR` | Overrides configured color mode; accepts `auto` or supported truthy/falsey values |
| `JOKES_OUTPUT_EMOJI` | Overrides `terminal.emoji`; accepts supported truthy/falsey values and applies only to terminal output |
| `NO_COLOR` | Any non-empty value disables color and emojis; nothing overrides it |
| `LC_ALL`, `LANG` | Auto-detect the CLI language after `--lang` and `defaults.lang` in `cli.yml`; environment precedence is `LC_ALL`, then `LANG`, then English |
| `PAGER` | Select the pager used for long output |

The client sends its resolved language in `Accept-Language` on API requests. Unsupported language values silently fall back to English.

## Server operator commands

These commands run on the `jokes` server binary, not `jokes-cli`:

The server accepts `-h`/`--help` and `-v`/`--version`; help and version output go to stdout. Errors and usage diagnostics go to stderr, and usage errors exit with status 2. Help displays the executable's installed name, including when the binary is renamed.

```bash
jokes --baseurl /myproject
jokes --update check
jokes --update branch devel
jokes --update yes
jokes --maintenance update check
jokes --maintenance setup
jokes --maintenance mode production
jokes --maintenance backup [filename] [--include-data] [--include-ssl]
jokes --maintenance backup test [file]
jokes --maintenance email test --dry-run
jokes --maintenance email test [--to ADDRESS]
jokes --maintenance restore [backup-file]
jokes --maintenance pgp generate
jokes --maintenance pgp rotate
jokes --maintenance pgp publish
jokes --maintenance pgp export public [file]
jokes --maintenance pgp export private <file>
jokes --maintenance pgp import <file>
jokes --maintenance pgp delete
jokes --maintenance secret rotate installation_secret
jokes --maintenance secret rotate encryption_key
jokes --maintenance security list
jokes --maintenance security show <id>
jokes --maintenance security export <id>
jokes --maintenance security update <id> [--status STATUS] [--severity LEVEL] [--comment TEXT] [--disclosure-date YYYY-MM-DD]
jokes --maintenance token list
jokes --maintenance token revoke <prefix> [--yes]
jokes --maintenance data export --owner <prefix> [--output FILE]
jokes --maintenance data delete --owner <prefix> [--yes]
jokes --maintenance compliance report
jokes --maintenance scheduler list
jokes --maintenance scheduler show <task-id>
jokes --maintenance scheduler run <task-id>
jokes --maintenance scheduler enable <task-id>
jokes --maintenance scheduler disable <task-id>
jokes --maintenance scheduler history <task-id>
jokes --maintenance tor status
jokes --maintenance tor validate
jokes --maintenance tor restart
jokes --maintenance tor regenerate --yes
jokes --maintenance tor vanity start --prefix abcd [--workers N]
jokes --maintenance tor vanity stop
jokes --maintenance tor vanity apply [address] --yes
jokes --maintenance tor import-keys /absolute/path/to/keys --yes
```

`--baseurl` sets the URL path prefix for a subpath deployment; trusted forwarded prefix headers take precedence. The update checker follows the configured `update.branch`; `--update branch` changes that setting. Installing an update requires an elevated process. Backups include configuration, application secrets, and the local SQLite database when configured; remote libSQL/Turso database contents are backed up by their provider. Backups may be encrypted with `backup.encryption.password`. With no restore file, the newest dated full backup is selected after confirmation. Encrypted restore and `backup test` use `JOKES_BACKUP_PASSWORD` when set, otherwise they prompt; an encrypted restore also obtains a replacement scheduled-backup password from `JOKES_BACKUP_PASSWORD_NEW` or an interactive prompt and stores it encrypted in the restored secrets file. Passwords are never accepted as command-line arguments. `backup test` checks archive integrity and restores into a temporary directory without changing live data. Security-report commands list, inspect, export, and update report records. Tor control commands contact the running server over its private loopback endpoint; destructive commands require `--yes`.

`--maintenance update` accepts the same `check`, `yes`, and `branch <name>` subcommands as `--update`. `--maintenance setup` is first-run only unless run as root. `--maintenance mode <production|development|debug>` changes only `server.mode` in `server.yml` and applies after restart; it does not toggle maintenance status. The mode change requires root or the service account with the operator token; root is warned when selecting development or debug mode. PGP key management, secret rotation, token administration, owner data export/deletion, and compliance reporting require the operator token or root. PGP private-key export/import/deletion and secret rotation require typed confirmation; commands authorized with `server.operator_token` also prompt for that token again, while root runs skip the token prompt. `token revoke` accepts a linked-token prefix or primary-token owner ID and requires confirmation unless `--yes` is supplied. Secret rotation supports only `installation_secret` and `encryption_key`; the previous installation secret is retained for seven days and the previous encryption key for 30 days while encrypted data is migrated. Data export writes a mode-0600 JSON file by default; `--output -` writes it to stdout.

`--maintenance config show` prints the merged effective configuration with the source of each value (`default`, `server.yml`, a named drop-in, `secrets.yml`, an environment variable, or a command-line flag). Secret values are masked as `********`; database and cache URLs retain their structure with credentials and sensitive query values redacted. The command does not require operator authorization.

The joke corpus is shared static application data, not owner data. An owner export contains owner and token metadata with an empty `resources` array; it never contains raw token values or hashes. Owner deletion removes the owner and its tokens and leaves the shared corpus intact. The compliance report shows enabled standards, their audit-retention minimums, configured retention settings, system counts, recent compliance-event counts, the last backup time, and audit-chain integrity without listing personal records.

Scheduler commands require the operator token or root. They list task state, show details, run a registered task immediately, enable or disable a task by updating the file that currently supplies the scheduler setting, and read recent task history. Scheduler state has no HTTP API.

`--maintenance email test --dry-run` renders every built-in or overridden email template with sample data, prints each subject and body, and reports all invalid overrides without requiring SMTP. Validation errors exit with status `65`. `--maintenance email test` sends a real test message after a successful SMTP connection check; it uses `notify.email.reply_to` as the recipient unless `--to ADDRESS` is supplied, prefixes the subject with `[TEST]`, and records the send in the audit logging.

Restore accepts an optional backup-file path. When omitted, it selects the newest full backup by the UTC date in its filename and asks for confirmation; incrementals are restored only when explicitly named. Before changing files, the command verifies the archive manifest and file checksums, validates and stages its contents, prompts securely for an encrypted archive's password, and warns when the backup was created by another application version. File replacement retains prior files for rollback if installation fails. A database is empty when it has no account, token, organization, project, or other non-system resource rows; server-created bookkeeping, rate-limit counters, and the audit mirror do not make it nonempty. Root restore always requires interactive confirmation, including first-run restore. The configured service account can restore an existing database after securely entering the operator token. Other unprivileged users are denied. An empty remote libSQL database can be seeded from the verified SQLite snapshot; a configured local cache can also receive the restored database file. Stop the service before restoring to a new server; the CLI does not manage service state. After a successful restore, it prints the detected service start command without running it, or reports that no supported service manager was detected. Scheduled backup tasks apply retention automatically.
