# Configuration

The server loads `server.yml` from its configuration directory. `--config` or `CONFIG_DIR` selects that directory. `server.yml` is the base for any setting, optional `server.d/*.yml` and `*.yaml` files override it in byte-wise filename order, and credentials live in `secrets.yml`. Settings stay in their source layer; credentials explicitly configured elsewhere are relocated to `secrets.yml`. There are no legacy key, column, table, or renamed-file migrations: only names defined by the current specification and IDEA.md are accepted. Unknown keys are removed from their source file with a byte-for-byte `.bak` copy, an atomic rewrite, and comments preserved; an unparseable file is not rewritten, and an unwritable directory leaves the unknown key ignored. Drop-ins merge recursively, and `secrets.yml` is merged last. An invalid value of a defined setting is ignored at its own layer so the next lower layer supplies the value, while valid siblings remain active. Non-credential keys in `secrets.yml` are ignored and left in the file; their values are never logged. An unparseable file uses its last valid contents while running or built-in defaults at startup. Configuration errors do not stop server startup. Command-line `--address`, `--port`, and `--baseurl` override those values. `--data`, `--cache`, `--log`, `--backup`, and `--pid` select their corresponding runtime paths; `DATA_DIR`, `CACHE_DIR`, `DATABASE_DIR`, `LOG_DIR`, `BACKUP_DIR`, and `PID_FILE` are also supported. For data, cache, log, and backup directories, precedence is CLI flag, environment variable, merged `data.dir`/`cache.dir`/`logging.dir`/`backup.dir`, then the platform default. File-configured directory changes take effect at restart. On Linux system installs, the default backup directory is `/mnt/Backups/apimgr/jokes` when writable and otherwise falls back to `{data_dir}/backup/`; an explicit `BACKUP_DIR` remains the selected path. Runtime startup creates the selected configuration, data, cache, log, backup, and PID-parent directories when needed. PID files use mode `0600` in user mode and `0644` in system mode; their parent directory uses `0700` and `0755`, respectively. PID files are disabled in application containers and on Windows.

On Windows, system-mode configuration lives at `%ProgramData%\apimgr\jokes\config\`; data, cache, logs, and SSL use sibling `data`, `cache`, `logs`, and `ssl` directories. User-mode configuration lives at `%AppData%\apimgr\jokes\`, with data, cache, and logs under `%LocalAppData%\apimgr\jokes\`. PID files are disabled on Windows and in application containers.

The current configuration model is deployment-specific and is not shipped as a single example file. Configuration files do not belong in source control. The application writes generated credentials to a private `secrets.yml`; do not publish or manually copy those values into `server.yml`.

Terminal output accepts `output.color: auto` or any supported truthy/falsey value and an optional `output.emoji: true|false` in `server.yml` or a `server.d/` drop-in. `JOKES_OUTPUT_COLOR` and `--color` override the configured color mode; `JOKES_OUTPUT_EMOJI` overrides the configured emoji setting with a supported truthy/falsey value. A non-empty `NO_COLOR` always disables color and emojis, including explicit CLI, environment, and config choices. `TERM=dumb` disables configured color and all emojis; `--color=on` may enable ANSI color on a terminal unless `NO_COLOR` is set. Color and emojis are never emitted to a pipe or file.

On Linux system installs, startup checks the configured backup directory by creating and removing a probe as the `jokes` service account. A failed check logs one error with the path, owner, mode, and service user, but does not stop the server. Backup attempts then fail with the same diagnostic; the server never redirects backups to a different directory.

## Server settings

The complete reference below mirrors the canonical setting names, defaults, and meanings in AI.md PART 5.

## Configuration files and secrets

`server.yml` is the base and may contain any setting. Optional drop-ins in `server.d/` override it in byte-wise filename order; each file can group settings however the operator prefers. The server does not create drop-ins. Settings are saved to their source layer; credentials are relocated to `secrets.yml`. Server-written non-secret values are saved to the layer currently supplying them, or to `server.yml` when only a built-in default applies. Credentials are always saved to `secrets.yml`. `APPLICATION_NAME` and `APPLICATION_TAGLINE` seed `server.yml` only on first run and never override saved values. Any setting may appear in any drop-in. The server fixes private file and directory modes at startup and rejects unsafe read-only mounts. During hot reload, malformed YAML uses that file's last valid contents while valid sibling changes still apply; unsafe file or directory modes reject the reload and retain the running configuration until repaired. `server.base_path` must be an origin-relative path prefix, such as `/myproject`; trailing slashes are removed, an empty value means `/`, and trusted proxy prefix headers override it for each request. `secrets.yml` stores generated and operator-supplied credentials with restrictive file permissions; do not place secret values in source control. The SQLite database stores the persistent installation secret and token state. Back up the configuration directory and application data together; never add either to a public repository.
The server runs reset step 0 automatically at startup only when `SPEC.md` contains `## App reset` with `app_reset: true` (this project enables it) and the recorded `server.spec_version` is missing or older than the effective cutoff. It does not prompt for confirmation and never makes a backup. It drops only the application's tables in the primary database, then removes application-owned configuration, data, database, cache, log, and backup contents. It preserves the database connection keys (`db.*` and `db.cache.*`), `{config_dir}/instance.lock`, `{config_dir}/ssl/`, config/data Tor and I2P state, and `audit.log`, its anchor, and the audit directory. It removes symlinks found inside owned trees without following them; configured paths outside the application-owned tree remain untouched, though the application's tables in a reachable remote database are dropped. If any configured remote database is unreachable, the reset deletes nothing and startup continues in maintenance mode. After a reset, the operator must configure the server again.

The `jokes-cli` component also checks `app.spec_version` in its default `cli.yml` before loading client state. A stale client reset removes its configuration profiles, tokens, data, cache, and logs. It keeps `ssl/`, `tor/`, `i2p/`, and the audit log. The reset does not preserve the server URL or token and does not create a backup; the client must be configured again. This build has no client OS credential-store integration.

HTTPS is active when `ssl.enabled` is true, the single listener port is `443`, or `server.port` uses the `{http},{https}` dual-port form. The `ssl_renewal` task runs daily at `03:00` by default and renews only app-managed certificates under `{config_dir}/ssl/letsencrypt/{fqdn}/` when 30 days or fewer remain; `scheduler.ssl_renewal.schedule` changes the run time. Valid explicit certificates outside that app-managed directory, system certificates under `/etc/letsencrypt/live/`, and certificates under `ssl/local/` are not renewed by the application.

### Configuration file roles

| File | Role |
|---|---|
| `server.yml` | Base configuration and first-run generated non-secret values. |
| `server.d/*.yml`, `server.d/*.yaml` | Optional operator-organized overrides; the server does not create these files. |
| `secrets.yml` | Credential values only. |


The server reads only current configuration names. Values are saved to the source layer that defines them; credentials are stored in `secrets.yml`. Unknown keys are removed with the backup and atomic-write behavior described above. Built-in scheduler tasks that still match their defaults are omitted from generated configuration; custom task settings are preserved.

Custom email templates use `{config_dir}/template/email/{name}.txt`. Each file starts with `Subject: ...`, a `---` separator, and a plain-text body using `{variable}` placeholders. Overrides are read for each send; invalid overrides are ignored with a warning and the embedded default is used. Templates cover startup/shutdown, backup completion/failure, low-disk alerts, contact submissions, encrypted security-report notices, researcher acknowledgments and status changes, SSL expiration/renewal outcomes, update availability/staging/installation/failure, and maintenance entry, exhausted self-healing, and recovery. Maintenance emails go only to `contact.admin.email`; `maintenance.notify.on_enter` and `.on_exit` control entry and recovery mail. Email timestamps use the selected locale and configured server timezone. Shutdown webhook and email notices make one best-effort attempt under a shared five-second deadline.

Operator notification language follows `i18n.default_language`. A security-report acknowledgment uses the submitter's `lang` cookie, then `Accept-Language`, then the configured default language; an unsupported default falls back to English. Every built-in email subject and body is translated in all six supported languages. Operator-authored custom templates are sent with their literal text.

Every built-in email subject and body is resolved through `email.templates.{name}.subject` and `email.templates.{name}.body` translation keys in the selected language. All six catalogs preserve the same placeholders; operator-authored templates remain literal in every language.

GeoIP databases are downloaded at first run and updated weekly by the built-in scheduler. Downloads are validated as MMDB files and stored under the data directory's `security/geoip` directory. Missing or stale databases do not block requests; country filtering fails open and health reports the database status as degraded. Country filtering runs after rate limiting and requires only the Country database; ASN and City databases provide optional enrichment. Private/internal and allowlisted addresses bypass country lookup.

Blocklists are stored under `security/blocklists/`. The built-in `firehol_level1` source cannot be disabled; operator sources use unique lowercase IDs, a declared `ip` or `domain` type, and HTTPS URLs. Each source is updated atomically by the built-in daily scheduler, and a failed update leaves its last good copy active. The middleware checks client IPs and submitted Origin/Referer, email-domain, and URL targets. Freshness is fixed at 72 hours and appears as per-source checks on the health endpoint. Low disk notifications run on the configured built-in scheduler interval and recover after usage drops five percentage points below the threshold.

`--maintenance backup [filename]` creates and verifies a root-layout `.tar.gz` archive. Manifests record `type`, UTC `snapshot_at`, normalized `source_driver`, per-file metadata for full snapshots, and a canonical `sha256` over sorted file digest/path lines; incrementals bind `base_sha256` to the base manifest's `sha256`. It includes configuration files and an existing local SQLite database; `--include-data` and `--include-ssl` add their respective directories. A configured `backup.encryption.password` encrypts the archive and adds the `.enc` suffix. Without it, the command warns that the archive is unencrypted. Encrypted archives use AES-256-GCM and the bounded Argon2id header documented in [Security and privacy](security.md). The built-in `backup_daily` task creates a verified dated full archive and daily incremental, and `backup_hourly` creates hourly incrementals when enabled. Scheduled full and incremental archives are staged and restored for verification before publication; a failed run leaves existing valid rolling incrementals in place. Retention preserves any full backup needed by retained incrementals. `--maintenance backup test [file]` verifies a selected archive without changing live data. Remote libSQL, PostgreSQL, MySQL/MariaDB, and MSSQL data stays with the provider; backups include application secrets, and an empty remote database can be seeded from a restored local SQLite snapshot. `--maintenance restore <file>` verifies and stages an archive before installing it. The first-run restore authorization exception applies when the database has no account, token, organization, project, or other non-system resource rows; server-created bookkeeping, rate-limit counters, and the audit mirror do not make it nonempty. Root restore always requires interactive confirmation, and the `jokes` service account must enter the operator token. Stop the service before restoring to a new server; the CLI does not manage service state.

Operator restore extraction limits are configured under `restore`: `max_archive_size` defaults to `20GB`, `max_expanded_size` to `50GB`, `max_files` to `1000000`, and `max_path_length` to `4096` bytes. The same limits apply when verifying backups and scheduled backup snapshots. A limit breach aborts before live files are changed and reports `ERR_RESTORE_LIMIT`; import limits remain separate. Restoring an encrypted backup asks for its archive password and a separate new scheduled-backup password; `JOKES_BACKUP_PASSWORD_NEW` supplies the latter for noninteractive restores. The new value is encrypted in the staged `secrets.yml` before the restore is installed.

The service has no web-based configuration editor. A configuration watcher detects file and asset changes and reapplies supported settings, including `server.base_path`, request limits, and HTTP timeouts. Restart the server after changing the listener address/port, database driver, TLS lifecycle, or service settings; consult the release notes for the settings supported by the running version's reload path.

## Complete configuration key reference

**This is the one place that defines a configuration key.** Every key of `server.yml` is listed once below with its default and meaning; every other part of this spec points here and never redefines a default. A key not in these tables is unknown and is removed from its file ("Unknown Keys"). A default here and a default in a YAML example elsewhere must be equal; when they differ, this table wins.

- Every key has a name and one sentence that says what changing it changes. A value that cannot be described that way is not a key.
- A key of a PROJECT-SPECIFIC feature (a raw-service port, a limit on the project's own content) is not in these tables: the project lists it in IDEA.md `## Business logic` under a section named for the feature, with its default and meaning, and it follows the rules of this list.
- A key is `{section}.{subject}.{property}`, at most four levels. The only exceptions are `logging.protocol.{service_id}.{log_id}.*`, `notify.email.smtp.tls.mode`, and the names inside a map value (the provider credential names under `ssl.letsencrypt.dns.credentials`), which are map entries, not keys. One word per idea: `enabled`, `expiry` (how long something issued stays valid), `retention` (how long or how many are kept), `timeout`, `schedule`, `file`, `dir`, `url`, `host`, `port`, `user`, `password`, `token`, `default_x`, `max_x`, `min_x`, `allow_x`, `require_x`. Lists are plural. No unit in a name.
- Secrets (`*.password`, `*.token`, `*_token`, `*.api_key`, `*secret_key`, `security.encryption_key`, `ssl.letsencrypt.dns.credentials`) belong in `secrets.yml`, which uses the same key paths. The one entry of `ssl.letsencrypt.dns.credentials` that is not a secret is the key file path `DNSUPDATE_TSIG_FILE`: a path is no credential, so it stays in `server.yml` or a drop-in ("Secrets File").
- Client keys are defined in "Client Configuration Key Reference" (`cli.yml`, PART 32), never in these tables.
- Reload: every key is live-reloadable except the restart-required settings of "Smart Config Reload" (`server.port`, `server.address`, `server.mode`, `server.daemonize`, `server.pid_file`, the TLS listener keys `ssl.enabled`, `ssl.cert`, `ssl.key` and `ssl.min_version`, a directory key, the database connection, `logging.audit_log.group` and `logging.audit_log.file`), which apply at the next start. `ssl.letsencrypt.*` reloads live.

#### `server.*`: Server identity

| Key | Default | Description |
|-----|---------|-------------|
| `server.port` | `{random}` | Port the server listens on: one port, or `{http},{https}`; empty picks a free 64xxx port once and saves it; `0:{https}` or `none:{https}` serves HTTPS only |
| `server.address` | `"[::]"` | IP address the server listens on; quote it, a bare `[::]` is a YAML list |
| `server.mode` | `production` | `production`, `development` or `debug`; sets log detail and debugging behavior (PART 6) |
| `server.api_version` | `v1` | Version segment of `/api/{api_version}/` routes; clients use the same |
| `server.base_path` | `/` | Path the application is served under behind a proxy; empty or `/` is the root. `/robots.txt` and `/.well-known/**` are also answered at the origin root |
| `server.operator_token` | (generated) | Secret that grants full operator access; generated at first run when empty, kept in `secrets.yml` |
| `server.pid_file` | `true` | Write a PID file at start; ignored in containers and on Windows |
| `server.daemonize` | `false` | Detach from the terminal when started by hand |

#### `data.*`, `cache.*`, `backup.dir`, `logging.dir`: Directories and data sources

| Key | Default | Description |
|-----|---------|-------------|
| `data.dir` | `{data_dir}` | Where application data is stored (`--data`, then `DATA_DIR`, then this key) |
| `cache.dir` | `{cache_dir}` | Where disposable files are cached on disk (`--cache`, then `CACHE_DIR`, then this key) |
| `data.nvd.url` | `"https://nvd.nist.gov/feeds/json/cve/2.0"` | Where the CVE database is downloaded from (a mirror for offline sites) |
| `data.trivy.enabled` | `false` | Also download the Trivy vulnerability database |
| `data.trivy.url` | `"ghcr.io/aquasecurity/trivy-db:2"` | Where the Trivy database is pulled from (OCI layer, schema version 2) |

The configuration directory has no key: `--config`, then `CONFIG_DIR`, then the platform default locate the file itself.

#### `db.*`: Database

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `db.driver` | `sqlite` | | Database type: `sqlite`, `libsql`, `postgres`, `mysql` (`mariadb`) or `mssql`; empty keeps SQLite |
| `db.url` | `""` | | Full connection string; when set it wins over the separate fields; empty uses SQLite at `{db_dir}/server.db`; `${DATABASE_URL}` ties it to the environment |
| `db.host` | `localhost` | | Database server host |
| `db.port` | `""` | | Database server port; empty uses the driver default (PostgreSQL `5432`, MySQL and MariaDB `3306`, SQL Server `1433`) |
| `db.name` | `{project_name}` | | Database name |
| `db.user` | `{project_name}` | | Database user |
| `db.password` | `""` | | Database password (secret); `${DB_PASSWORD}` ties it to the environment |
| `db.token` | `""` | | libSQL auth token (secret) |
| `db.tls.mode` | `""` | | `disable`, `prefer`, `require`, `verify-ca` or `verify-full`; empty follows the connection string ("TLS") |
| `db.tls.ca` | `""` | | CA file to trust for the database server (not used by `libsql`) |
| `db.tls.cert` | `""` | | Client certificate file for mutual TLS (not used by `libsql`) |
| `db.tls.key` | `""` | | Key file of that client certificate (not used by `libsql`) |
| `db.pool.max_open` | `25` | | Most connections open at once |
| `db.pool.max_idle` | `5` | | Most connections kept open while idle |
| `db.pool.max_lifetime` | `5m` | minutes | A connection older than this is replaced |
| `db.pool.max_idle_time` | `1m` | minutes | A connection idle longer than this is closed |

#### `db.cache.*`: Cache server (Valkey/Redis)

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `db.cache.type` | `memory` | | `memory`, `valkey`, `redis` or `none`; cluster and mixed mode need `valkey` or `redis` |
| `db.cache.url` | `""` | | Full connection string; when set it wins over the separate fields |
| `db.cache.host` | `localhost` | | Cache server host |
| `db.cache.port` | `6379` | | Cache server port |
| `db.cache.user` | `""` | | Cache ACL user |
| `db.cache.password` | `""` | | Cache password (secret) |
| `db.cache.db` | `0` | | Numbered database on the cache server |
| `db.cache.tls.mode` | `""` | | `off`, `require`, `verify-ca` or `verify-full`; empty follows the URL scheme (`rediss://`, `valkeys://` mean TLS) |
| `db.cache.tls.ca` | `""` | | CA file to trust for the cache server |
| `db.cache.tls.cert` | `""` | | Client certificate file for the cache |
| `db.cache.tls.key` | `""` | | Key file of that client certificate |
| `db.cache.pool_size` | `10` | | Most connections to the cache server |
| `db.cache.timeout` | `5s` | seconds | A cache operation is given up after this long |
| `db.cache.key_prefix` | `"{project_name}:"` | | Text put before every key, so applications can share one cache server |

#### `logging.*`: Log files and syslog

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `logging.dir` | `{log_dir}` | | Folder of the live log files (`--log`, then `LOG_DIR`, then this key) |
| `logging.level` | `""` | | `debug`, `info`, `warn` or `error`; empty follows `server.mode`; `debug` log output needs the debug flag or mode |
| `logging.rotate` | `weekly,50MB` | megabytes | When live logs roll over: `never`, `daily`, `weekly`, `monthly`, `yearly`, a size, or a time and a size joined by a comma ("Rotation Options") |
| `logging.retention` | `0` | files | Rotated files kept: a bare number is a count (`1` keeps one, `0` keeps none), a value with a unit (`30d`, `4w`, `6mo`) keeps by age, `forever` never deletes ("Retention Options") |
| `logging.compress` | `true` | | Gzip rotated files; live files are never compressed |
| `logging.access_log.file` | `access.log` | | Access log file name or path; a relative value is inside `logging.dir` |
| `logging.access_log.format` | `apache` | | `apache` (Combined), `apache_common`, `nginx`, `json` or `custom` |
| `logging.access_log.pattern` | `""` | | Line pattern used when the format is `custom`; empty falls back to `apache` with ONE warning |
| `logging.access_log.rotate` | `monthly` | megabytes | Rotation rule of the access log only |
| `logging.server_log.file` | `server.log` | | Server log file name or path |
| `logging.error_log.file` | `error.log` | | Error log file name or path |
| `logging.debug_log.file` | `debug.log` | | Debug log file name or path; written only in debug mode |
| `logging.security_log.file` | `security.log` | | Security log file name or path |
| `logging.security_log.format` | `fail2ban` | | `fail2ban`, `syslog`, `cef`, `json` or `text`; the generated Fail2ban rules need `fail2ban` |
| `logging.audit_log.file` | `audit.log` | | Audit log file name inside `logging.dir`: 1–64 characters of `[A-Za-z0-9._-]`, not ending in `.anchor` and not the name of another log |
| `logging.audit_log.format` | `ocsf` | | `ocsf` (OCSF events, one JSON object per line) or `cef` (for older tools) ("Audit Log Format") |
| `logging.audit_log.rotate` | `daily` | megabytes | Rotation rule of the audit log only |
| `logging.audit_log.retention` | `0` | files | As `logging.retention`, for rotated audit files; a compliance limit sets a minimum age ("Compliance Limits") |
| `logging.audit_log.group` | `""` | | System installs: an existing OS group that may read the audit log |
| `logging.audit_log.include_user_agent` | `true` | | Record the client's user agent with each audit entry that comes from a request |
| `logging.syslog.address` | `""` | | Syslog server `host`, `host:port` (`[::1]:514`) or an absolute Unix socket path; setting it turns syslog on |
| `logging.syslog.transport` | `udp` | | `udp`, `tcp` or `tls`; a missing port takes UDP and TCP 514, TLS 6514 |
| `logging.syslog.facility` | `user` | | Syslog facility |
| `logging.syslog.debug` | `false` | | Also send debug lines to syslog, only while debug mode produces them |
| `logging.syslog.tls.verify` | `true` | | Check the syslog server certificate |
| `logging.syslog.tls.ca` | `""` | | CA file to trust for the syslog server |
| `logging.syslog.tls.cert` | `""` | | Client certificate file for syslog |
| `logging.syslog.tls.key` | `""` | | Key file of that certificate |

Audit logging is required and has no switch. **Where rotated files go:** every rotated log moves to `{log_dir}/old/`, and every rotated audit log to `{log_dir}/audit/`; the live files stay in `{log_dir}`, a log with its own path included. The server creates both folders when missing.

#### `terminal.*`: Terminal output

| Key | Default | Description |
|-----|---------|-------------|
| `terminal.color` | `auto` | Color in the server's console output: `auto`, or a truthy or falsey value (`--color`, `{PROJECT_NAME}_OUTPUT_COLOR`); a non-empty `NO_COLOR` wins |
| `terminal.emoji` | unset | Emoji in console output; unset is automatic (`{PROJECT_NAME}_OUTPUT_EMOJI`); a non-empty `NO_COLOR` wins |

#### `metric.*`: Metrics and network log sinks

| Key | Default | Description |
|-----|---------|-------------|
| `metric.enabled` | `true` | Serve the `/server/metrics` endpoint |
| `metric.root_alias` | `true` | Also serve it at `/metrics` |
| `metric.allow_unauthenticated` | `false` | Serve metrics without a token; firewalled networks only |
| `metric.prometheus.token` | `""` | Token Prometheus must send to scrape; generated into `secrets.yml` when unset |
| `metric.grafana.token` | `""` | Token Grafana must send to scrape; generated into `secrets.yml` when unset |
| `metric.loki.url` | `""` | Loki push URL, which MUST end in `/loki/api/v1/push` ("Loki sink"); setting it turns Loki forwarding on |
| `metric.loki.user` | `""` | User name for Loki Basic authentication |
| `metric.loki.password` | `""` | Password for Loki Basic authentication (secret) |
| `metric.loki.push_token` | `""` | Bearer token sent to Loki (secret); when set it is used instead of user and password |
| `metric.loki.status_token` | `""` | Token a caller needs to read the Loki delivery status; generated into `secrets.yml` when unset |
| `metric.loki.tenant` | `""` | Loki tenant ID (`X-Scope-OrgID`) |
| `metric.loki.environment` | `""` | Value of the `environment` label on every line |
| `metric.loki.debug` | `false` | Also send debug lines to Loki, only while debug mode produces them |

#### `ssl.*`: TLS

| Key | Default | Description |
|-----|---------|-------------|
| `ssl.enabled` | `auto` | Serve HTTPS: `auto` turns it on when a valid certificate matching `{fqdn}` is found ("Certificate Lookup Order") or Let's Encrypt is on; `true` forces it, `false` keeps plain HTTP (set `false` behind a reverse proxy that speaks HTTP to this server) |
| `ssl.cert` | `""` | Your certificate file (PEM, full chain), used instead of the automatic search; user managed, never renewed by the server |
| `ssl.key` | `""` | Key file of that certificate; empty means the key is in the `ssl.cert` file |
| `ssl.min_version` | `"TLS1.2"` | Oldest TLS version accepted: `TLS1.2` or `TLS1.3` |
| `ssl.letsencrypt.enabled` | `false` | Get and renew a certificate from Let's Encrypt |
| `ssl.letsencrypt.email` | `""` | Contact address given to Let's Encrypt; empty uses `contact.admin.email` |
| `ssl.letsencrypt.challenge` | `http-01` | How ownership is proven: `http-01`, `tls-alpn-01` or `dns-01` |
| `ssl.letsencrypt.domains` | `[]` | Extra names for the certificate, added to the `DOMAIN` hosts without duplicates |
| `ssl.letsencrypt.staging` | `false` | Use the Let's Encrypt test server; its certificates are not trusted |
| `ssl.letsencrypt.dns.provider` | `""` | DNS service used for `dns-01` |
| `ssl.letsencrypt.dns.credentials` | `{}` | That service's lego environment variables and values (secrets), for example `DNSUPDATE_TSIG_KEY: "acme"` |

#### `limit.*`: Limits

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `limit.rate.read.requests` | `120` | | Page and API reads one client may make per minute |
| `limit.rate.write.requests` | `10` | | Changes one client may make per minute |
| `limit.rate.health.requests` | `120` | | Health checks one client may make per minute |
| `limit.rate.token_ops.requests` | `10` | | Token create, reveal, rotate and revoke attempts per 15 minutes |
| `limit.rate.auth_failures.per_ip` | `5` | | Failed logins from one IP before it is locked for 15 minutes |
| `limit.rate.per_client_max` | `240` | | Most requests of all kinds one client may make per minute |
| `limit.max_body_size` | `10MB` | megabytes | Largest body of an ordinary request; uploads have their own limit |
| `limit.max_active_requests` | unset | | Requests handled at once before answering `503`; unset is `max(32, min(4096, logical CPUs × 64))` |
| `limit.timeout.read` | `30s` | seconds | Longest time to receive an ordinary request |
| `limit.timeout.write` | `30s` | seconds | Longest time to send an ordinary response |

A request "client" is the token when the request carries a valid one, otherwise the IP address.

#### `compression.*`, `web.*`: Web

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `compression.level` | `5` | | Compression effort 1-9 (gzip, brotli); `0` turns compression off |
| `web.cors` | `"*"` | | Which other sites may call this server: `*` (every origin, no credentials), `fqdn`, `remote`, a list of origins or a mix; empty means none ("CORS") |
| `web.hsts.max_age` | `2y` | seconds | How long browsers must use HTTPS only; `0` turns HSTS off; under one year the site cannot be preloaded |
| `web.hsts.include_subdomains` | `true` | | Apply that rule to subdomains too |
| `web.hsts.preload` | `true` | | Ask browsers to ship the domain as HTTPS-only; hard to undo, and needs `include_subdomains` and at least one year |
| `web.csp.mode` | `enforce` | | Content Security Policy: `enforce`, `report-only` or `off` |
| `web.headers.honor_gpc` | `true` | | Treat a `Sec-GPC: 1` request as an opt-out of sale and sharing |
| `web.headers.honor_dnt` | `false` | | Treat `DNT: 1` like that signal, except for the sale opt-out |
| `web.robots.allow` | `["/", "/api"]` | | Paths search engines may crawl |
| `web.robots.deny` | `[]` | | Paths they may not; these also leave the sitemap |
| `web.security_txt.report_url` | `"https://github.com/{project_org}/{project_name}/security/advisories/new"` | | First place to report a vulnerability |
| `web.security_txt.policy` | `""` | | Your disclosure policy page (Markdown, at most 65,536 bytes); empty uses the built-in safe-harbor text |
| `web.security_txt.keyservers` | `["keys.openpgp.org"]` | | Where the security PGP key is published; `[]` publishes nowhere |

The `Expires` line of `security.txt` is calculated at generation, one year ahead; it has no key.

#### `branding.*`, `announcements.*`: Branding

| Key | Default | Description |
|-----|---------|-------------|
| `branding.title` | `{app_name}` | Name shown everywhere (brand, page titles, About, e-mail); default is the IDEA.md project variable `app_name`, or `project_name` without one |
| `branding.tagline` | `""` | Short slogan: one string, or a map of language tag to string |
| `branding.description` | `""` | Longer text used in page metadata (meta, OpenGraph, manifest, `llms.txt`, health); it never replaces the About content, which comes from IDEA.md |
| `branding.favicon` | `""` | Browser tab icon: an `https://` URL, a `data:` URI or a file name in `{data_dir}/assets/` |
| `branding.logo` | `""` | Logo, in the same three forms |
| `branding.theme` | `dark` | Theme for visitors without a theme cookie: `dark`, `light` or `auto` |
| `branding.accent` | `""` | Brand color `#RRGGBB`; empty uses the built-in one |
| `branding.content.{name}.format` | `md` | `md`, `html` or `txt` for your text; `header` and `footer` are `html` only; `{name}` is `header`, `about`, `privacy`, `terms` or `footer` ("Page Content") |
| `branding.content.{name}.body` | (empty) | Your text: one string, or a map from language code to string with an optional `default`; empty leaves the built-in content |
| `announcements.messages` | `[]` | Banners shown to visitors; none listed means no banner |

#### `security.*`: Security

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `security.blocklists.enabled` | `true` | | Block addresses on threat lists |
| `security.blocklists.sources` | `[]` | | Lists added to the built-in `firehol_level1`, which is always active |
| `security.ip_block.addresses` | `[]` | | IPs and CIDR ranges that are always blocked |
| `security.allowlist` | `[]` | | IPs and CIDR ranges that skip blocklists, country rules and rate limits; entries are `cidr` with an optional `description`, or a bare string ("Allowlist", PART 12) |
| `security.encryption_key` | `""` | | Key that encrypts stored secrets (base64, 32 bytes); generated at first run, never edited by hand (secret) |
| `security.reports.retention` | `365d` | days | How long closed security reports are kept |

#### `restore.*`, `proxy.*`: Restore and proxy

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `restore.max_archive_size` | `20GB` | megabytes | Largest backup file that can be restored |
| `restore.max_expanded_size` | `50GB` | megabytes | Largest size a backup may unpack to |
| `proxy.trusted` | `[]` | | Extra proxy addresses whose forwarded headers are believed (the always-trusted ranges are never listed) |
| `proxy.ip_header` | `auto` | | Header carrying the visitor's IP; `auto` tries the common ones ("Client IP Detection") |

#### `token.*`: Tokens

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `token.cookie_expiry` | `1y` | days | How long the owner cookie lasts; each use restarts it |
| `token.idle_retention` | `0` | days | Delete an owner with no resources after this long without use; `0` never |
| `token.max_linked` | `25` | | Most active linked tokens per owner |

#### `notify.*`, `contact.*`: Notifications and contacts

| Key | Default | Description |
|-----|---------|-------------|
| `notify.email.smtp.host` | `""` | Mail server; empty looks for a local one |
| `notify.email.smtp.port` | `587` | Mail server port |
| `notify.email.smtp.user` | `""` | Mail account |
| `notify.email.smtp.password` | `""` | Mail password (secret) |
| `notify.email.smtp.tls.mode` | `auto` | `auto`, `starttls`, `tls` or `none` |
| `notify.email.from.name` | `""` | Sender name; empty uses the title |
| `notify.email.from.address` | `""` | Sender address; empty is `no-reply@{fqdn}` |
| `notify.email.reply_to` | `""` | Reply-To address of outgoing e-mail; empty sends none |
| `notify.email.events` | `[backup_failed, ssl_expiring, ssl_renewal_failed, security_alert, scheduler_error, update_installed, update_failed, update_staged, maintenance_entered, maintenance_recovered]` | Events e-mailed to the operator; also listable: `startup`, `shutdown`, `backup_complete`, `ssl_renewed`, `update_available`, `ip_blocked` (an IP block other than the abuse-detection block, which always e-mails). Required Security events are always sent and are not listed; `security_alert` (the other security notices) is not one of them |
| `notify.disk_low.threshold` | `85` | Warn when the disk is this percent full; `0` turns the warning off |
| `contact.admin.email` | `"webmaster@{fqdn}"` | Where server alerts go; never shown publicly; empty is the same as unset |
| `contact.security.email` | `"security@{fqdn}"` | Public address for vulnerability reports |
| `contact.abuse.email` | `"abuse@{fqdn}"` | Public address for abuse reports; `""` falls back to general, then admin |
| `contact.general.email` | `""` | Public general address; empty shows none, and mail for this role goes to the admin address |
| `contact.postmaster.email` | `"postmaster@{fqdn}"` | Where mail-system problems go, never public; `""` falls back to the admin address |
| `contact.dpo.name` | `""` | Data protection officer's name |
| `contact.dpo.email` | `""` | Data protection officer's address |
| `contact.{role}.webhooks.{transport}` | `""` | Chat or web address that also receives that role's messages; `{transport}` is `telegram`, `discord`, `slack`, `generic` or one IDEA.md declares, with its signing secret in the sibling `{transport}_secret`; `{role}` is `admin`, `security`, `abuse` or `general` |

#### `scheduler.*`: Scheduler

Only tasks an operator may turn off have `enabled`; every other task always runs on its fixed schedule ("Built-in Tasks").

| Key | Default | Description |
|-----|---------|-------------|
| `scheduler.timezone` | `America/New_York` | Time zone task times are written in |
| `scheduler.geoip_update.enabled` | `true` | Keep the country database up to date |
| `scheduler.geoip_update.schedule` | random minute on Sunday from 03:00 to 05:59 | When (cron or `@every {duration}`); saved at first run |
| `scheduler.blocklist_update.enabled` | `true` | Keep threat lists up to date |
| `scheduler.blocklist_update.schedule` | random minute from 03:00 to 05:59 | When |
| `scheduler.cve_update.enabled` | `true` | Keep the vulnerability database up to date |
| `scheduler.cve_update.schedule` | random minute from 03:00 to 05:59 | When |
| `scheduler.update_check.enabled` | `true` | Check for new releases |
| `scheduler.update_check.schedule` | random minute from 03:00 to 05:59 | When |
| `scheduler.public_ip_refresh.enabled` | `true` | Look up the server's public IP address for links |
| `scheduler.backup_daily.enabled` | `true` | Make a daily backup |
| `scheduler.backup_daily.schedule` | `"0 2 * * *"` | When |
| `scheduler.backup_hourly.enabled` | `false` | Also make hourly incremental backups |
| `scheduler.backup_hourly.schedule` | `"@hourly"` | When |

#### `builds.*`: Builds (only a feature that builds user-supplied source)

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `builds.egress_proxy` | `""` | | Upstream proxy URL, the build's only route out; empty gives the build no network |
| `builds.egress_proxy_token` | `""` | | Bearer token that proxy requires (secret) |

#### `backup.*`, `update.*`, `cli.*`: Backups, updates, CLI

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `backup.dir` | `{backup_dir}` | | Where backups are written (`--backup`, then `BACKUP_DIR`, then this key) |
| `backup.retention.daily` | `1` | copies | Daily full backups kept (1-365) |
| `backup.retention.weekly` | `0` | copies | Weekly backups kept (0-52) |
| `backup.retention.monthly` | `0` | copies | Monthly backups kept (0-12) |
| `backup.retention.yearly` | `0` | copies | Yearly backups kept (0-10) |
| `backup.retention.max_size` | `"10%"` | megabytes | Most space all backups may use: a percent with `%`, or a size; `0` is unlimited |
| `backup.encryption.password` | `""` | | Setting it encrypts backups (secret) |
| `update.branch` | `stable` | | Release channel: `stable`, `beta` or `devel` |
| `update.auto_install` | `false` | | Install updates instead of only announcing them; needs the update check |
| `update.defer` | `0` | duration; a bare number is days | Wait this long after a release before installing it |
| `update.min_version.cli` | `""` | | Oldest CLI accepted; empty accepts any |
| `cli.binary_download.require_auth` | `false` | | A token is needed to download the CLI |

#### `tor.*`, `i2p.*`, `geoip.*`: Overlay networks and countries

| Key | Default | Description |
|-----|---------|-------------|
| `tor.enabled` | `true` | Run a `.onion` service when the `tor` binary is found |
| `tor.binary` | `""` | Path to the `tor` binary; empty finds it |
| `tor.contact_email` | `""` | The only address shown to Tor visitors |
| `tor.publish_address` | `false` | Show the `.onion` address on public pages and discovery |
| `tor.outbound` | `false` | Send this server's outgoing requests through Tor |
| `i2p.enabled` | `false` | Run an I2P site; the default is `true` in an application container |
| `i2p.binary` | `""` | Path to `i2pd`; empty finds it |
| `i2p.sam_address` | `""` | External I2P router (`host:port`) used when `i2pd` is not installed |
| `i2p.publish_address` | `false` | Show the `.b32.i2p` address publicly |
| `geoip.deny_countries` | `[]` | Country codes to block |
| `geoip.allow_countries` | `[]` | Only these countries get in; overrides the deny list |
| `geoip.unknown` | `allow` | `allow` or `block` visitors with no known country |
| `geoip.tor` | `allow` | `allow` or `block` visitors on the `.onion` address |
| `geoip.content_restrictions` | `{}` | Content hidden per country code |
| `geoip.presets` | `{}` | Named country lists reused in allow and deny |

#### `privacy.*`, `compliance.*`: Privacy and compliance

| Key | Default | Description |
|-----|---------|-------------|
| `privacy.data.sold` | `false` | User data is sold; changes the notices and adds an opt-out |
| `privacy.data.stored_on_server` | `true` | The privacy page says data stays on this server |
| `privacy.data.sharing` | the three conditions of "Privacy & Consent" | Sharing conditions listed on the privacy page |
| `privacy.retention.period` | the retention text of "Privacy & Consent" | Privacy page text on how long data is kept; it deletes nothing |
| `privacy.consent.message` | the banner text of "Privacy & Consent" | Cookie banner text |
| `privacy.consent.message_sold` | the sale banner text of "Privacy & Consent" | Banner text used when data is sold |
| `privacy.consent.policy_url` | `"/server/privacy"` | Where the banner's privacy link goes |
| `privacy.consent.policy_version` | `"1"` | Recorded with each consent; raise it when the policy changes |
| `privacy.cookies.preferences_enabled` | `true` | Offer the preference cookie choice |
| `privacy.cookies.analytics_enabled` | `true` | Offer the analytics cookie choice |
| `privacy.third_party.services` | `[]` | Outside services listed on the privacy page; enabled ones are added automatically |
| `compliance.standards` | `[]` | Standards to enforce: `gdpr`, `ccpa`, `hipaa`, `soc2`, `pci_dss`, `iso27001`, `fedramp`, `lgpd`, `pipeda`, `appi`, `pdpa_th`, `pdpa_sg`; each one's effects are in "Compliance Limits" and "Compliance-Specific Behaviors"; an empty list written here is a real value (every standard off) and overrides lower layers |

An option of one standard, such as a GDPR region allow-list, is not a template key: a project that needs one declares it in IDEA.md `## Business logic`.

#### `analytics.*`, `maps.*`: Outside services

| Key | Default | Description |
|-----|---------|-------------|
| `analytics.provider` | `""` | `google`, `matomo`, `piwik`, `owa`, `fathom`, `plausible`, `umami`, `simple`, `cloudflare`; empty or `none` is off |
| `analytics.id` | `""` | Your site ID at that service |
| `analytics.url` | `""` | Address of a self-hosted analytics server (required for matomo, piwik, owa, umami) |
| `maps.provider` | `openstreetmap` | `openstreetmap`, `custom` or `off`; maps exist only when IDEA.md declares one |
| `maps.tile_url` | `"https://tile.openstreetmap.org/{z}/{x}/{y}.png"` | Where map images come from |
| `maps.attribution` | `"© OpenStreetMap contributors"` | Credit line shown on the map |
| `maps.proxy` | `false` | The server fetches map images, so no visitor contacts the provider (required for Tor and I2P visitors) |
| `maps.geocoder_url` | `"https://nominatim.openstreetmap.org"` | Service that turns addresses into coordinates |

#### `seo.*`: Search and link previews

| Key | Default | Description |
|-----|---------|-------------|
| `seo.keywords` | `[]` | Page keywords |
| `seo.author` | `""` | Author name in page metadata |
| `seo.title_separator` | `" - "` | Text between title and tagline in `<title>` |
| `seo.meta_tags` | `{}` | Your own extra meta tags |
| `seo.canonical_url` | `""` | Preferred address search engines should index; empty uses the request origin |
| `seo.noindex` | `false` | Ask search engines not to index; the sitemap and feeds are still served |
| `seo.opengraph.enabled` | `true` | Send OpenGraph link-preview tags |
| `seo.opengraph.image` | `""` | Preview image |
| `seo.opengraph.site_name` | `""` | Preview site name; empty uses the title |
| `seo.twitter.enabled` | `true` | Send Twitter card tags |
| `seo.twitter.card` | `summary_large_image` | `summary` or `summary_large_image` |
| `seo.twitter.site` | `""` | Your site's @handle |
| `seo.twitter.creator` | `""` | The content author's @handle |
| `seo.verification.google`, `.bing`, `.yandex`, `.baidu`, `.pinterest`, `.facebook` | `""` | Ownership code that service gave you |
| `seo.verification.custom` | `[]` | Other verification tags |
| `seo.feed.title` | `""` | Feed name; empty uses the title |

#### `page.*`, `i18n.*`, `domains.*`, `healthz.*`: Pages, languages, domains, health

| Key | Default | Bare number | Description |
|-----|---------|-------------|-------------|
| `page.contact.enabled` | `true` | | Show the public report form (security, abuse, DMCA, privacy) |
| `page.contact.captcha.provider` | `simple` | | `simple`, `recaptcha` or `hcaptcha` |
| `page.contact.captcha.site_key` | `""` | | Public key from the captcha service |
| `page.contact.captcha.secret_key` | `""` | | Secret key from the captcha service (secret) |
| `page.contact.success_message` | `"Thank you for your message. We'll respond soon."` | | Message after the form is sent |
| `page.help.content` | `""` | | Help page text (Markdown) |
| `i18n.default_language` | `en` | | Language when the visitor has no preference |
| `i18n.available_languages` | `[en, es, fr, de, it, ar]` plus every embedded extra locale | | Languages offered; the six required ones cannot be removed, and every extra locale the project embeds is added |
| `domains.enabled` | `true` | | Accept any name whose DNS points at the server ("Custom Domains (DNS Only)") |
| `domains.max` | `50` | | Most accepted names at once; `0` is unlimited |
| `healthz.root_alias` | `false` | | Also answer health checks at `/healthz` |

#### Recorded state (written by the server, not settings)

The server writes these beside the settings. They are never edited by hand, never in the admin panel as settings, and never removed as unknown keys.

| Key | File | What it records |
|-----|------|-----------------|
| `server.spec_version` | `server.yml` and `server_state` in the primary database | The `%Y%m%d%H%M` of this specification the install was set up with ("No Migrations") |
| `security.encryption_key_version` | `secrets.yml` | Version of the at-rest key, raised by each rotation |
