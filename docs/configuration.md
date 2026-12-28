# Configuration

The server loads `server.yml` from its configuration directory. `--config` or `CONFIG_DIR` selects that directory. `server.yml` is the base for any setting, optional `server.d/*.yml` and `*.yaml` files override it in byte-wise filename order, and credentials live in `secrets.yml`. The server never splits or moves settings between these files. When only the legacy `yaml.d/` directory exists, startup renames it to `server.d/`; if both exist, `server.d/` wins with one warning. Drop-ins merge recursively, and `secrets.yml` is merged last. An invalid setting is ignored at its own layer with one warning naming the file, line, and key; the next lower layer supplies the value, while valid sibling settings remain active. Non-credential keys in `secrets.yml` are ignored with one warning naming only the dotted key and are left in the file; their values are never logged. An unparseable file uses its last valid contents while running or built-in defaults at startup. Configuration errors do not stop server startup. Command-line `--address`, `--port`, and `--baseurl` override those values. `--data`, `--cache`, `--log`, `--backup`, and `--pid` select their corresponding runtime paths; `DATA_DIR`, `CACHE_DIR`, `DATABASE_DIR`, `LOG_DIR`, `BACKUP_DIR`, and `PID_FILE` are also supported. For data, cache, log, and backup directories, precedence is CLI flag, environment variable, merged `data.dir`/`cache.dir`/`log.dir`/`backup.dir`, then the platform default. File-configured directory changes take effect at restart. On Linux system installs, the default backup directory is `/mnt/Backups/apimgr/jokes` when writable and otherwise falls back to `{data_dir}/backup/`; an explicit `BACKUP_DIR` remains the selected path. Runtime startup creates the selected configuration, data, cache, log, backup, and PID-parent directories when needed. PID files use mode `0600` in user mode and `0644` in system mode; their parent directory uses `0700` and `0755`, respectively. PID files are disabled in application containers and on Windows.

On Windows, system-mode configuration lives at `%ProgramData%\apimgr\jokes\config\`; data, cache, logs, and SSL use sibling `data`, `cache`, `logs`, and `ssl` directories. User-mode configuration lives at `%AppData%\apimgr\jokes\`, with data, cache, and logs under `%LocalAppData%\apimgr\jokes\`. PID files are disabled on Windows and in application containers.

The current configuration model is deployment-specific and is not shipped as a single example file. Configuration files do not belong in source control. The application writes generated credentials to a private `secrets.yml`; do not publish or manually copy those values into `server.yml`.

Terminal output accepts `output.color: auto` or any supported truthy/falsey value and an optional `output.emoji: true|false` in `server.yml` or a `server.d/` drop-in. `JOKES_OUTPUT_COLOR` and `--color` override the configured color mode; `JOKES_OUTPUT_EMOJI` overrides the configured emoji setting with a supported truthy/falsey value. A non-empty `NO_COLOR` always disables color and emojis, including explicit CLI, environment, and config choices. `TERM=dumb` disables configured color and all emojis; `--color=on` may enable ANSI color on a terminal unless `NO_COLOR` is set. Color and emojis are never emitted to a pipe or file.

On Linux system installs, startup checks the configured backup directory by creating and removing a probe as the `jokes` service account. A failed check logs one error with the path, owner, mode, and service user, but does not stop the server. Backup attempts then fail with the same diagnostic; the server never redirects backups to a different directory.

## Server settings

| YAML key | Description |
|---|---|
| `i18n.default_language` | Default server command output language. `auto` follows `LC_ALL`, `LC_MESSAGES`, then `LANG`; a supported language code selects that locale. The `--lang` flag takes precedence. |
| `i18n.default_language`, `.available_languages` | Default language for server-rendered requests without a supported language preference and for server notifications, plus the enabled locale list. The default language is English; available languages default to the six required locales (`en`, `es`, `fr`, `ar`, `de`, `it`). Those required locales cannot be disabled; additional bundled locales may be disabled. A default language outside the enabled list falls back to English. |
| `server.address`, `server.port` | Listen address and port. The container image uses port 80; the binary's generated port may be selected dynamically. |
| `server.api_version` | Version segment for routes under `/api/{api_version}/`; defaults to `v1`. |
| `server.token` | Global operator credential, generated and persisted to `secrets.yml` when absent or empty. A non-empty malformed value is preserved; the server starts with operator authentication failing closed and health degraded with `server_token_invalid`. It is never replaced automatically. |
| `config.dir` | Informational configuration-directory setting. `--config`, then `CONFIG_DIR`, then the platform default select the directory before loading files; a `config.dir` value inside a loaded file does not relocate that file. |
| `data.dir`, `cache.dir`, `log.dir`, `backup.dir` | Startup directories. Each uses its matching CLI flag first, then its documented environment variable, then this merged file setting, then the platform default. A file change requires restart. |
| `server.daemonize` | Startup-only daemon setting (default `false`) for manual starts. `--daemon` requests detaching; service-managed and container starts remain foreground, and changing the setting requires a restart. Windows warns and stays in the foreground. |
| `server.baseurl` | Optional normalized URL path prefix for reverse-proxy subpath deployments; defaults to `/`. Trusted forwarded prefix headers take precedence per request. |
| `limit.max_active_requests` | Concurrent executing request cap; defaults to `max(32, min(4096, logical CPUs × 64))`. A present invalid value warns once and uses the CPU-scaled default; excess work receives `503` with `Retry-After: 1`. Reloads apply without restarting the HTTP server. |
| `server.fqdn`, `server.mode`, `server.pid`; `branding.title`, `.description` | Node identity, run mode, PID-file behavior, and public site identity. `server.title` and `server.description` are legacy names migrated on startup. |
| `debug.pprof`, `.log_queries`, `.log_cache`, `.log_bodies`, `.max_body_log_size`, `.block_profile_rate`, `.mutex_profile_fraction`, `.runtime_endpoints` | Controls pprof/runtime endpoints, SQL and cache diagnostics, bounded request/response body logging, and profiling rates. These run only when debugging is enabled by `--debug`, `DEBUG=true`, or `--mode debug` without an explicit false override; pprof/query/cache/runtime defaults are enabled, body logging defaults off with a `10KB` cap, and block/mutex rates default to `1`. Secrets remain redacted. |
| `limit.read`, `.write`, `.health`, `.strict`, `.auth_failures`, `.global_burst` | Mandatory sliding-window request limits by endpoint class and client identity. Rate limiting is always on; each class has `requests` and `window` values, and `global_burst` is the per-client ceiling across classes. Defaults are 120/60s read, 10/60s write, 120/60s health, 10/900s strict, 5/900s failed authentication, and 240 global requests per minute. |
| `web.csrf.enabled`, `.secure`, `.exempt_paths[]` | Frontend-only CSRF protection defaults on. `secure` accepts `auto`, `true`, or `false` (`auto` follows HTTPS); exemptions are frontend URL path globs only. Cookie name, header name, and 32-byte token size are fixed. API and compatibility routes are outside CSRF validation. |
| `limit.max_body_size`, `.read_timeout`, `.write_timeout`, `.idle_timeout` | HTTP request limits; defaults are `10MB`, `30s`, `30s`, and `120s`. Invalid or non-positive values fall back individually to defaults with a warning that names the file, line, and key. A valid limits change updates the body cap immediately and transfers listeners to a replacement HTTP server generation, then drains existing requests without closing the bound sockets. |
| `server.compression.enabled`, `.level`, `.types[]` | Gzip-compress matching response MIME types; enabled by default at level `5` for HTML, CSS, JavaScript, JSON, and XML. The compression policy updates when configuration is reloaded. |
| `healthz.root.enabled` | Mount `/healthz` directly to the canonical `/server/healthz` handler; defaults to `false`. The versionless `/api/healthz` alias is independent. |
| `contact.admin.email` | Private operator notification mailbox. It is never published by a public page or endpoint. |
| `log.level`, `.defaults`, `.access`, `.server`, `.error`, `.audit`, `.security`, `.debug` | Per-kind log format, file path, level, rotation trigger, retained archives, and compression settings. Enabled logs are written as ASCII text; audit entries use JSON Lines and a verified SHA-256 chain with a persistent anchor. The scheduler closes/reopens configured files around rotation. |
| `log.audit.group` | Optional existing reader group for the audit log. Applied only at system startup: the log directory becomes `02750` and the audit file `0640`; without a valid group they remain `0755` and `0600`. User mode ignores a nonempty value with one warning and keeps both paths private (`0700`/`0600`). Changing this setting requires restart. |
| `log.audit.include_user_agent` | Include the request's sanitized User-Agent on request audit entries; defaults to `true`. Control characters are removed and the value is limited to 256 UTF-8 bytes. System events and events without a request never include it. |
| `ssl.enabled`, `.cert`, `.key`, `.letsencrypt.*` | TLS enablement, optional manually supplied certificate/key paths, and Let's Encrypt settings. HTTP-01, TLS-ALPN-01, and lego DNS-01 are supported; DNS credentials are encrypted in `secrets.yml` with the configured server encryption key. Certificates may also be auto-detected from the configured TLS directories. |
| `tor.*` | Tor starts automatically when a Tor binary is found. The server owns a private Tor process, hidden-service data, and a dedicated loopback backend; `expose` controls autodiscovery only. Monthly bandwidth thresholds at 80%, 90%, and 95% are persisted and warned once per threshold. With `use_network`, app-owned outbound HTTP uses Tor and fails closed if the Tor transport is unavailable; caller-supplied researcher key URLs are excluded. Contact/security-report webhooks are skipped for requests on published Tor/I2P hosts while report storage and normal email continue. Use `--maintenance tor` commands for private local status, validation, restart, regeneration, vanity search, and key import/apply operations. |
| `i2p.enabled`, `.binary`, `.sam_address`, `.expose`, `.virtual_port`, `.inbound_*`, `.outbound_*`, `.signature_type`, `.bootstrap_timeout` | I2P is disabled on bare metal and VMs and enabled by default in application containers. `I2P_ENABLED` seeds `i2p.enabled` only when the server creates its first configuration; afterward `server.yml` controls it. A managed `i2pd` binary is preferred, with a local SAM provider as fallback. No provider means no I2P directories or listener. `bootstrap_timeout` defaults to 300 seconds and accepts 30–600. A managed i2pd SAM startup gets three bounded retries (30, 60, and 120 seconds); after exhaustion the `i2p_health` task retries recovery on its configured schedule (10 minutes by default). Changed I2P settings stop the existing manager and start it with the reloaded configuration. |
| `web.security.report_url`, `.contact`, `.publish_pgp_key`, `.expires`, `.policy`, `.keyservers` | Public disclosure metadata and Markdown policy. A valid active PGP key is published at `/.well-known/pgp-key.asc` when `publish_pgp_key` is true; configured keyservers receive automatic publication after key generation and rotation. |
| `web.announcements.enabled`, `.messages[]` | Schedule public site banners with `id`, `type` (`info`, `warning`, `error`, or `success`), `title`, `message`, ISO 8601 `start` and `end` bounds, and `dismissible`. Dismissals are kept in a visitor-readable cookie and can be cleared from Preferences → Reset. |
| `scheduler.timezone`, `.catch_up_window`, `.tasks.<task>.schedule`, `.tasks.<task>.enabled`, `.retry_on_fail`, `.retry_delay` | Scheduler timezone, missed-run window, and per-task schedule settings. The scheduler always runs; `healthcheck_self` and `disk_check` default to every five minutes, while `database_check` defaults to every minute. Cached core health status refreshes independently every 30 seconds. |
| `metrics.enabled`, `.root.enabled` | Enable internal metrics routes and control the default `/metrics` aliases. |
| `metrics.allow_unauthenticated`, `.prometheus.token`, `.grafana.token`, `.loki.token.pull` | Per-service Bearer authentication. Tokens are generated and stored in `secrets.yml`; they are never written to `server.yml`. |
| `metrics.include_system`, `.include_runtime`, `.loki.enabled`, `.loki.url`, `.loki.debug`, `.loki.tenant`, `.loki.environment`, `.loki.token.push`, `.loki.token.pull`, `.loki.username`, `.loki.password`, `.duration_buckets`, `.size_buckets` | Select exported system/runtime metrics and histogram buckets. Optional Loki forwarding uses the full push URL ending in `/loki/api/v1/push`; it is off by default, sends through a bounded asynchronous queue, and keeps credentials in `secrets.yml`. The pull token protects the read-only delivery status endpoint. |
| `log.syslog.enabled`, `.forward_debug`, `.address`, `.transport`, `.app_name`, `.facility`, `.tls_verify_peer`, `.tls_ca_file`, `.tls_client_cert_file`, `.tls_client_key_file` | Optional asynchronous RFC 5424 remote syslog delivery over UDP, octet-counted TCP, or TLS. It is off by default; TLS verifies peers by default and referenced TLS files are read from `config_dir/ssl/`. The client key must have mode `0600`. |
| `geoip.deny_countries`, `.allow_countries`, `.unknown_behavior`, `.tor_behavior`, `.content_restrictions`, `.presets` | GeoIP is always active as a fail-open risk signal. Block configured ISO alpha-2 countries or allow only configured countries. An allowlist takes precedence; the lists, content restrictions, and presets default to empty. Unknown-location and requests to the active Tor onion host default to `allow` and can independently be set to `block`. Content restrictions deny configured `joke:<uuid-v4>` IDs for matching country, `UNKNOWN`, or `TOR` selectors. |
| `security.allowlist[]` | Trusted IP or CIDR entries with an optional description. A bare address is normalized to `/32` or `/128`. Allowlisted clients bypass IP blocks, API rate limits, GeoIP country blocking, and automatic flood blocking; authentication, CSRF, path security, and TLS checks still apply. |
| `security.blocked_ips[]` | Config-only permanent IP/CIDR blocks with an optional description. Invalid entries are skipped with a warning; an overlapping allowlist entry takes precedence. Automatic temporary blocks are stored separately in `server.db` and are not configured here. |
| `security.abuse_detection.request_flood.{multiplier,window,block_duration}`, `.auto_block_ip`, `.auto_alert` | Detect per-IP request floods in a sliding window. Defaults are multiplier `10`, window `60s`, temporary block duration `1h`, automatic IP blocking enabled, and operator email alert enabled. Every non-allowlisted request counts, including requests later answered `429`; a flood is a class count above multiplier × that class rate limit or a total count above multiplier × `global_burst`. Detection writes an `abuse.request_flood` audit event and, when enabled, sends an operator alert. |
| `security.blocklists.*` | Enable the built-in FireHOL IP source and optional HTTPS IP/domain sources, select reject or drop behavior, and control daily updates. Each source has an independent atomic cache and 72-hour health freshness window. |
| `maintenance.self_healing.retry_interval`, `.max_attempts` | Self-healing retry interval (default `30s`) and failed-attempt limit (default `0`, meaning unlimited retries). Self-healing has no enabled switch. |
| `maintenance.cleanup.disk_threshold`, `.log_retention_days` | Start disk-pressure cleanup above this usage percentage (default `90`, valid `1`–`100`) and remove logs older than this many days (default `7`, valid `1`–`3650`). Invalid settings fall back independently to their defaults. |
| `maintenance.notify.on_enter`, `.on_exit` | Send operator notifications when maintenance begins and when the service recovers; both default to `true`. |
| `notify.enabled`, `.email.smtp.*`, `.email.from.*`, `.email.reply_to`, `.email.events.*`, `.bell` | Notification switches and SMTP relay settings. Per-event email switches override AI.md defaults; startup/shutdown are off by default, while critical failures default on. On first run, `SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`, `SMTP_PASSWORD`, `SMTP_TLS`, `SMTP_FROM_NAME`, and `SMTP_FROM_EMAIL` seed settings; the password is stored in `secrets.yml`. Later environment changes are ignored. An empty SMTP server address triggers local SMTP discovery; the detected endpoint stays in memory for the process and is detected again after restart. Email is disabled when no working relay is available. |
| `notify.disk_low.enabled`, `.threshold_percent`, `.repeat` | Check the data, log, and backup filesystem volumes on the `disk_check` scheduler interval, deduplicate low-space alerts per volume, and notify again after the configured repeat interval. Usage must fall five percentage points below the threshold to log recovery and reset deduplication. |
| `notify.database_error.enabled`, `.failures`, `.repeat` | Probe the database write and read handles every `database_check` schedule run, each with a two-second deadline. After three consecutive failures, send a redacted error notice and repeat it no more than once per 24 hours; the first successful probe logs recovery and resets the count. |
| `backup.encryption.password`, `backup.retention.*` | Optional archive encryption password plus full-backup retention counts and total-size cap. The password is stored only in `secrets.yml`; retention supports `max_backups` (default `1`), `keep_weekly`, `keep_monthly`, `keep_yearly` (default `0`) and `max_total_size` (default `10%`). |
| `db.driver`, `.url`, `.host`, `.port`, `.name`, `.username`, `.password`, `.token`, `.sslmode`, `.pool.*` | Persistent-state database connection and pool settings. SQLite is local storage; libSQL, PostgreSQL, MySQL/MariaDB, and MSSQL use remote databases. A saved URL takes precedence over separate fields. `DATABASE_URL` or the separate `DB_TYPE`, `DB_HOST`, `DB_PORT`, `DB_NAME`, `DB_USER`, `DB_PASSWORD`, and `DB_TOKEN` values seed first-run configuration only; `DATABASE_DRIVER` is a deprecated alias of `DB_TYPE`. Passwords and libSQL tokens are stored in `secrets.yml`. Legacy libSQL URL token parameters are moved to `db.token`, and unsupported libSQL query parameters are removed with a key-only warning. `http://` libSQL URLs are accepted only for loopback or private-network hosts. |
| `db.cache.path`, `.sync_interval`, `.max_age` | Local SQLite mirror for a remote database. It is always maintained when a remote primary is configured; application secrets are encrypted in the mirror and rate-limit counters are excluded. |
| `cache.type`, `.url`, `.host`, `.port`, `.username`, `.password`, `.db`, `.tls*`, `.pool_size`, `.min_idle`, `.timeout`, `.prefix`, `.ttl` | Optional Valkey or Redis cache. `valkey://`, `valkeys://`, `redis://`, and `rediss://` URLs select the cache type and TLS mode. A `tls=` URL option accepts the shared case-insensitive boolean values (for example `tls=yes` or `tls=0`). A first-run `CACHE_URL` seeds and persists the connection; later environment changes are ignored. URLs or separate passwords containing credentials are moved to `secrets.yml`, and connection values are redacted from logs and diagnostics. When configured, the cache stores rate-limit counters; server.db remains the default persistent counter store. If the external counter is unreachable, the service uses a bounded in-process weighted-window fallback seeded from persisted counters and flushes that fallback to `server.db` every 30 seconds and during shutdown. Rate limits remain fail-closed; health reports the cache fallback feature without marking core checks degraded. |
| `token.max_linked`, `.cookie_max_age`, `.idle_purge_days` | Owner linked-token limit, browser owner-token cookie lifetime, and optional inactivity cleanup. Idle purge defaults to `0` (never) and deletes only idle owners with no application resources, together with their tokens. |
| `compliance.{gdpr,ccpa,hipaa,soc2,pci_dss,iso27001,fedramp,lgpd,pipeda,appi,pdpa}` | Individually enable the listed compliance standards. All default to `false`; summarized by `jokes --maintenance compliance report`. |
| `proxy.additional` | Explicit trusted proxy IPs, CIDRs, or hostnames. Forwarded headers from other peers are ignored for public URL resolution. |
| `web.cors` | `*` allows all origins without credentials; an empty string disables CORS headers; a comma-separated origin list enables credentials for matching origins. `fqdn` selects the resolved service origin. `DOMAIN` origins are additive. |
| `contact.admin.email`, `.security.email`, `.abuse.email`, `.general.email`, each role's `webhooks_telegram`, `webhooks_discord`, `webhooks_slack`, or `webhooks_generic`, plus `.dpo.name` and `.dpo.email` | Root-level `contact.*` role destinations. Admin defaults to `webmaster@{fqdn}` and remains private; security defaults to `security@{fqdn}`; abuse, general, and DPO default empty. Internal resolution falls back security → admin, abuse → general → admin, and general → admin. Public pages use only the explicitly configured security/abuse/general addresses; they never expose the admin fallback. Webhook endpoints and signing keys are stored as `contact.*` keys in `secrets.yml` and removed from non-secret YAML. |
| `privacy.data.sold`, `.stored_on_server`, `.sharing[]` | Sale/sharing statement and the storage/sharing details shown on `/server/privacy`. `sold` defaults to `false`; when true, the privacy page and consent banner use the sold-data wording and expose the CCPA/CPRA browser opt-out. |
| `privacy.retention.period`, `.export_available`, `.deletion_available` | Retention text shown on the privacy page. `period` accepts one string or a language map with an optional `default` entry; export/deletion availability default to `true`. |
| `privacy.consent.*` | Banner visibility, default or sold-data message, policy link and version, button labels, and preferences link. The banner is fixed to the bottom; non-essential categories remain opt-in. |
| `privacy.cookies.preferences_enabled`, `privacy.cookies.analytics_enabled` | Whether preferences and analytics categories are offered. Their descriptions are translated locale strings. Essential cookies are always enabled; optional categories remain off until the visitor consents. |
| `privacy.third_party.services[]` | Third-party service name, purpose, data sent, and policy URL listed on `/server/privacy`. |
| `tracking.type`, `.id`, `.url` | Optional Google Analytics, Matomo/Piwik, OWA, Fathom, Plausible, Umami, Simple Analytics, or Cloudflare Analytics provider. Tracking runs only after analytics consent, never for requests through Tor/I2P overlays, and its configured provider is reflected in privacy disclosures. Self-managed providers require a valid URL. |
| `page.contact.enabled`, `.captcha`, `.captcha_site_key`, `.captcha_secret_key` | Contact-form switch and CAPTCHA mode (`simple` by default). `recaptcha` and `hcaptcha` require both keys; the site key is public and the secret key is stored only in `secrets.yml`. Missing keys produce a warning and fall back to `simple`. Overlay requests always use the locally served challenge, and provider modes retain a no-JavaScript/API simple fallback. |
| `page.contact.antispam.*` | Hot-reloaded contact-form protections: honeypot, fill/review timing, form lifetime, per-IP/email/global limits, allowed link count, markup and blocked-word/domain rules, strike bans, and duplicate window. Defaults follow the AI.md contact form policy; zero/empty disables the applicable numeric or list rule. |
| `page.help.mcp` | Optional project-specific MCP help text; an application-provided summary is used when this is empty. |
| `page.help.content` | Optional Markdown content appended to the built-in Help page. |
| `branding.content.{header,about,privacy,terms,footer}.{format,body}` | Optional operator page content. About and privacy extend built-in pages, terms replaces its built-in text, and header/footer accept sanitized HTML. Body may be a string or a language map. |
| `branding.{title,tagline,description,logo,favicon}` | Site name, tagline, SEO description, and logo/favicon sources. |
| `seo.{keywords,author,og_image,twitter_handle,title_separator,meta_tags,canonical,noindex}` | Search and social metadata. Invalid verification codes, canonical URLs, and metadata entries warn and are ignored individually, preserving the lower-layer value or built-in default. |
| `seo.opengraph.*`, `.twitter.*`, `.verification.*`, `.sitemap.*`, `.feed.*` | OpenGraph/Twitter options and verification tags; sitemap maximum is 50,000 URLs per file and feed entry limit is 1–200 (default 50). |
| `web.ui.theme`, `.accent` | Default visitor theme (`dark`, `light`, or `auto`; default `dark`) and optional accent color in `#RRGGBB` form. A visitor's saved theme cookie takes precedence. The server generates `/static/css/runtime.css` with validated theme overrides; invalid accents are ignored with a warning. |
| `web.hsts.{enabled,max_age_seconds,include_subdomains,preload}` | Hot-reloadable HSTS policy; defaults enable a two-year max age, subdomains, and preload. HSTS is emitted only for effective HTTPS clearnet requests; max age `0` disables it. |
| `web.csp.enabled`, `.mode`, `.reports_enabled`, `.*_src_extra`, `.*_src_override` | Per-response CSP. Defaults enforce in production and use report-only in development unless mode is explicitly set. Extras append to each default directive; overrides replace that directive. HTTPS upgrade is omitted on HTTP and Tor/I2P. |
| `web.reports.rate_limit_per_minute`, `.rate_limit_per_ip_burst` | Shared public browser-report limits across CSP, NEL, and default report endpoints: default 60 per 60 seconds and 10 per 10 seconds, both counted for each attempt. |
| `web.headers.{coop,coep,corp,origin_agent_cluster,cross_domain_policies,dns_prefetch_control,nel,clear_site_data}` | Cross-origin, privacy, and NEL response policy. Defaults retain broad embedding compatibility, enable NEL at 1.0 sample for 30 days, honor GPC, and enable token-revocation/consent-withdrawal cache clearing. |
| `notify.webui.position`, `.duration`, `.warning_duration` | Toast position (`top-right`, `top-left`, `bottom-right`, or `bottom-left`), success/info duration (default 3 seconds), and warning duration (default 5 seconds). A duration of `0` means manual dismissal; errors always require manual dismissal. These values feed generated runtime CSS and update on configuration reload. |
| `web.logo`, `.favicon`, `.api_contact`, `.security.contact`, `.footer.*` | Branding, public service contacts, and footer settings. |
| `web.llms.include_endpoints`, `.include_schemas`, `.custom_sections` | Controls generated endpoint listings (`true` by default), optional request/response schemas (`false` by default), and up to ten safe Markdown sections appended to both generated llms.txt paths. Each section uses `{title, content}`; titles are 1–80 characters and content is limited to 4096 characters. Invalid sections are skipped with a warning; embedded HTML and unsafe link schemes are escaped or removed. |
| `web.robots.allow`, `.deny` | Generated `robots.txt` rules; allowed public HTML paths are also the only candidates for the sitemap. Defaults allow `/` and `/api`, with no denied paths. |
| `update.branch`, `.auto_install`, `.defer_days`, `.cli_min_version` | Update channel, scheduled automatic install policy, release defer period, and minimum CLI version advertised by discovery metadata. |

Scheduled server updates replace the executable only when startup began with installation privileges. If `auto_install` is enabled for a non-elevated process, it sends an operator notice with the manual command, records `update.install_skipped` with only the version and `not_elevated` reason, and does not stage or replace the binary. System installs show `sudo jokes --update yes`; Windows service notices direct the operator to run the command from an elevated prompt.
| `data.cve.source`, `data.trivy.enabled`, `.source` | Select the NVD JSON 2.0 feed base URL and optional Trivy OCI database image. Security database files always live under `{data_dir}/security/`. NVD updates verify each feed against its metadata SHA-256, cache verified yearly and modified feeds under `security/cve/feeds/`, and rebuild `nvd.json` atomically; a failed update keeps the last good database. |

Remote databases always maintain the local SQLite mirror at `db.cache.path`, defaulting to `{data_dir}/db/cache.db`, with directory mode `0700` and file mode `0600`. `sync_interval` defaults to `30s`; `max_age` defaults to `1h`. After a remote connection failure, a complete usable mirror serves reads and writes, including when the server starts while the remote is down. Mutations are journaled locally for replay. The mirror includes every standard-schema table except rate-limit counters; `app_secrets` is stored with AES-256-GCM `enc:v1:` encryption and decrypted only by secret accessors.

The mirror tracks UTC sync time and the highest applied `updated_at` watermark per table. Each table's rows, deletion reconciliation, and metadata commit in one local transaction; a failed table refresh rolls back that table. Tables with `updated_at` sync changed rows and reconcile deletions, while tables without it are read again in full. If a remote write succeeds but the mirror update fails, the successful response is retained and the mirror is marked unusable until a complete sync. When the remote returns, journal entries replay in order, conflicts preserve remote rows and are recorded without row values, and a full mirror refresh completes before remote writes resume. Health reports the database as degraded while the mirror serves traffic; without a complete encrypted mirror, the server enters maintenance.

When a remote primary becomes unreachable, a complete local SQLite mirror can serve reads and writes, including when the server starts while the remote is already down. Local writes are journaled transactionally and replayed in order when the remote returns; conflicting remote rows are kept and recorded without including row values. Recovery then performs a full mirror refresh before remote writes resume. Health reports `checks.database: degraded` and `features.database.fallback: true` while the mirror serves traffic. If no complete encrypted mirror is available, the server enters maintenance instead.

The server generates `/static/css/runtime.css` from the validated accent and toast settings; this response carries a content-derived validator and is not stored as a source file. The Swagger and GraphiQL pages load their own page-scoped generated theme stylesheets from the shared dark/light palettes. Those generated stylesheets are served dynamically and follow the same theme classes as the rest of the interface.

## Configuration files and secrets

`server.yml` is the base and may contain any setting. Optional drop-ins in `server.d/` override it in byte-wise filename order; each file can group settings however the operator prefers. The server never splits a combined file, moves settings between files, or creates drop-ins. Server-written non-secret values are saved to the layer currently supplying them, or to `server.yml` when only a built-in default applies. Credentials are always saved to `secrets.yml`. `APPLICATION_NAME` and `APPLICATION_TAGLINE` seed `server.yml` only on first run and never override saved values. Any setting may appear in any drop-in. The server fixes private file and directory modes at startup and rejects unsafe read-only mounts. During hot reload, malformed YAML uses that file's last valid contents while valid sibling changes still apply; unsafe file or directory modes reject the reload and retain the running configuration until repaired. `server.baseurl` must be an origin-relative path prefix, such as `/myproject`; trailing slashes are removed, an empty value means `/`, and trusted proxy prefix headers override it for each request. `secrets.yml` stores generated and operator-supplied credentials with restrictive file permissions; do not place secret values in source control. The SQLite database stores the persistent installation secret and token state. Back up the configuration directory and application data together; never add either to a public repository.

HTTPS is active when `ssl.enabled` is true, the single listener port is `443`, or `server.port` uses the `{http},{https}` dual-port form. The `ssl_renewal` task runs daily at `03:00` by default and renews only app-managed certificates under `{config_dir}/ssl/letsencrypt/{fqdn}/` when 30 days or fewer remain; `scheduler.ssl_renewal.schedule` changes the run time. Valid explicit certificates outside that app-managed directory, system certificates under `/etc/letsencrypt/live/`, and certificates under `ssl/local/` are not renewed by the application.

### Configuration file roles

| File | Role |
|---|---|
| `server.yml` | Base configuration and first-run generated non-secret values. |
| `server.d/*.yml`, `server.d/*.yaml` | Optional operator-organized overrides; the server does not create these files. |
| `secrets.yml` | Credential values only. |


On startup, legacy key aliases are applied in place to each source. Canonical values take precedence when both old and new names exist; aliases for old logging, scheduling, security, database, branding, page-content, and administrator settings are migrated to their current names. Removed settings remain recoverable from the private `.bak` copy. Legacy database-owned rotation secrets are imported into `app_secrets` before missing database secrets are generated, and their file copies are removed only after schema setup and integrity checks succeed. The migration is idempotent across restarts; if it cannot safely write, it emits one warning and continues with the merged configuration. Built-in scheduler tasks that still match their defaults are omitted from generated configuration; custom task settings are preserved.

Custom email templates use `{config_dir}/template/email/{name}.txt`. Each file starts with `Subject: ...`, a `---` separator, and a plain-text body using `{variable}` placeholders. Overrides are read for each send; invalid overrides are ignored with a warning and the embedded default is used. Templates cover startup/shutdown, backup completion/failure, low-disk alerts, contact submissions, encrypted security-report notices, researcher acknowledgments and status changes, SSL expiration/renewal outcomes, update availability/staging/installation/failure, and maintenance entry, exhausted self-healing, and recovery. Maintenance emails go only to `contact.admin.email`; `maintenance.notify.on_enter` and `.on_exit` control entry and recovery mail. Email timestamps use the selected locale and configured server timezone. Shutdown webhook and email notices make one best-effort attempt under a shared five-second deadline.

Operator notification language follows `server.i18n.default_language`. A security-report acknowledgment uses the submitter's `lang` cookie, then `Accept-Language`, then the configured default language; an unsupported default falls back to English. Every built-in email subject and body is translated in all six supported languages. Operator-authored custom templates are sent with their literal text.

Every built-in email subject and body is resolved through `email.templates.{name}.subject` and `email.templates.{name}.body` translation keys in the selected language. All six catalogs preserve the same placeholders; operator-authored templates remain literal in every language.

GeoIP databases are downloaded at first run and updated weekly by the built-in scheduler. Downloads are validated as MMDB files and stored under the data directory's `security/geoip` directory. Missing or stale databases do not block requests; country filtering fails open and health reports the database status as degraded. Country filtering runs after rate limiting and requires only the Country database; ASN and City databases provide optional enrichment. Private/internal and allowlisted addresses bypass country lookup.

Blocklists are stored under `security/blocklists/`. The built-in `firehol_level1` source cannot be disabled; operator sources use unique lowercase IDs, a declared `ip` or `domain` type, and HTTPS URLs. Each source is updated atomically by the built-in daily scheduler, and a failed update leaves its last good copy active. The middleware checks client IPs and submitted Origin/Referer, email-domain, and URL targets. Freshness is fixed at 72 hours and appears as per-source checks on the health endpoint. Low disk notifications run on the configured built-in scheduler interval and recover after usage drops five percentage points below the threshold.

`--maintenance backup [filename]` creates and verifies a root-layout `.tar.gz` archive. Manifests record `type`, UTC `snapshot_at`, normalized `source_driver`, per-file metadata for full snapshots, and a canonical `sha256` over sorted file digest/path lines; incrementals bind `base_sha256` to the base manifest's `sha256`. It includes configuration files and an existing local SQLite database; `--include-data` and `--include-ssl` add their respective directories. A configured `backup.encryption.password` encrypts the archive and adds the `.enc` suffix. Without it, the command warns that the archive is unencrypted. Encrypted archives use AES-256-GCM and the bounded Argon2id header documented in [Security and privacy](security.md). The built-in `backup_daily` task creates a verified dated full archive and daily incremental, and `backup_hourly` creates hourly incrementals when enabled. Scheduled full and incremental archives are staged and restored for verification before publication; a failed run leaves existing valid rolling incrementals in place. Retention preserves any full backup needed by retained incrementals. `--maintenance backup test [file]` verifies a selected archive without changing live data. Remote libSQL, PostgreSQL, MySQL/MariaDB, and MSSQL data stays with the provider; backups include application secrets, and an empty remote database can be seeded from a restored local SQLite snapshot. `--maintenance restore <file>` verifies and stages an archive before installing it. First-run restore is allowed only for an empty local SQLite database or an empty remote database. Root restore requires interactive confirmation; the `jokes` service account must enter the operator token.

Operator restore extraction limits are configured under `server.restore`: `max_archive_size` defaults to `20GB`, `max_expanded_size` to `50GB`, `max_files` to `1000000`, and `max_path_length` to `4096` bytes. The same limits apply when verifying backups and scheduled backup snapshots. A limit breach aborts before live files are changed and reports `ERR_RESTORE_LIMIT`; import limits remain separate. Restoring an encrypted backup asks for its archive password and a separate new scheduled-backup password; `JOKES_BACKUP_PASSWORD_NEW` supplies the latter for noninteractive restores. The new value is encrypted in the staged `secrets.yml` before the restore is installed.

The service has no web-based configuration editor. A configuration watcher detects file and asset changes and reapplies supported settings, including `server.baseurl`, request limits, and HTTP timeouts. Restart the server after changing the listener address/port, database driver, TLS lifecycle, or service settings; consult the release notes for the settings supported by the running version's reload path.

## Complete configuration key reference

This reference lists the canonical server configuration keys, defaults, and meanings from AI.md PART 5. Credential values use these same dotted paths in `secrets.yml`.

### `server.*`: Server identity

| Key | Default | Description |
|-----|---------|-------------|
| `server.port` | `{random}` | Listen port; empty picks a free port in the 64xxx range at first run, then keeps it; `0:{https}` or `none:{https}` serves HTTPS only |
| `server.address` | `"[::]"` | Listen address; quote it, a bare `[::]` is a YAML list (default dual-stack) |
| `server.mode` | `production` | `production`, `development` or `debug` (explicit opt-in) |
| `server.fqdn` | `{hostname}` | Host name detected at first run, informational: `DOMAIN` fixes the public host |
| `server.api_version` | `v1` | API version prefix of `/api/{api_version}/` routes |
| `server.pid` | `true` | Create and check the PID file at start (false: none outside containers) |
| `server.daemonize` | `false` | Detach from the terminal at start (a service manager is the normal way) |
| `server.baseurl` | `/` | Path prefix when served below a sub-path; empty or `/` serves from the root |
| `server.token` | `(generated)` | Operator token (secret): generated at first run when empty, kept in `secrets.yml` |

### `config.*`: Directories

| Key | Default | Description |
|-----|---------|-------------|
| `config.dir` | `{config_dir}` | Configuration directory (`--config`, then `CONFIG_DIR`, then the platform default; the file locates itself through these, so the app never writes this key to the file, and a value an operator writes here is accepted but informational and never used to find the file) |

### `data.*`: Directories

| Key | Default | Description |
|-----|---------|-------------|
| `data.dir` | `{data_dir}` | Data directory (`--data`, then `DATA_DIR`, then this key) |
| `data.cve.source` | `"https://nvd.nist.gov/feeds/json/cve/2.0"` | Base URL of the NVD (NIST National Vulnerability Database) JSON 2.0 data feeds |
| `data.trivy.enabled` | `false` | Aqua Trivy vulnerability database (optional, for container scanning) |
| `data.trivy.source` | `"ghcr.io/aquasecurity/trivy-db:2"` | Trivy database source (OCI layer, schema version 2) |

### `cache.*`: Cache

| Key | Default | Description |
|-----|---------|-------------|
| `cache.dir` | `{cache_dir}` | Cache directory (`--cache`, then `CACHE_DIR`, then this key) |
| `cache.type` | `memory` | `none`, `memory`, `valkey` or `redis` (valkey or redis for an external cache) |
| `cache.url` | `""` | Connection URL; when set it wins over host, port, password and db |
| `cache.host` | `localhost` | Individual connection settings (alternative to url) |
| `cache.port` | `6379` | Cache port |
| `cache.username` | `""` | ACL username (Redis 6+) |
| `cache.password` | `""` | Cache password (secret) |
| `cache.db` | `0` | Cache database number |
| `cache.tls` | `false` | TLS settings (for secure connections) |
| `cache.tls_skip_verify` | `true` | true = accept any certificate (self-signed); a set `cache.tls_ca` with no mode stated verifies the certificate instead ("TLS", `verify-full`) |
| `cache.tls_ca` | `""` | Private CA and client certificate |
| `cache.tls_cert` | `""` | Client certificate for TLS |
| `cache.tls_key` | `""` | Client key for TLS |
| `cache.pool_size` | `10` | Connection pool |
| `cache.min_idle` | `2` | Minimum idle connections |
| `cache.timeout` | `5s` | Operation timeout |
| `cache.prefix` | `"{project_name}:"` | Key prefix to avoid collisions (use unique prefix per app) |
| `cache.ttl` | `1h` | TTL of an entry a project writes without naming its own; every content type of "Cache TTL Defaults" keeps its own fixed TTL, which this key never changes |

### `db.*`: Database

| Key | Default | Description |
|-----|---------|-------------|
| `db.driver` | `sqlite` | `sqlite`, `libsql`, `postgres`, `mysql` (`mariadb`) or `mssql`; empty keeps the SQLite default (MongoDB is only a project-specific block, never `db.driver`) |
| `db.url` | `""` | Full connection URL; empty uses SQLite at `{db_dir}/server.db`; when set it wins over host, port, name, username and password; `${DATABASE_URL}` ties it to the environment |
| `db.token` | `""` | libSQL auth token (secret, kept in `secrets.yml`; "Secrets File") |
| `db.host` | `localhost` | Database host (remote drivers) |
| `db.port` | `""` | Database port; empty uses the driver default (PostgreSQL `5432`, MySQL and MariaDB `3306`, SQL Server `1433`) |
| `db.name` | `{project_name}` | Database name |
| `db.username` | `{project_name}` | Database user |
| `db.password` | `""` | Database password (secret); `${DB_PASSWORD}` ties it to the environment |
| `db.sslmode` | `""` | `disable`, `prefer`, `require`, `verify-ca` or `verify-full`; empty: TLS only when the connection string asks for it ("TLS") |
| `db.cache.path` | `{data_dir}/db/cache.db` | Local SQLite mirror file kept beside a remote primary database |
| `db.cache.sync_interval` | `30s` | How often the mirror pulls changes from the remote |
| `db.cache.max_age` | `1h` | Mirror age after which a read goes to the remote while it is reachable |
| `db.pool.max_open` | `25` | Max open connections |
| `db.pool.max_idle` | `5` | Max idle connections |
| `db.pool.max_lifetime` | `5m` | Max connection lifetime |
| `db.pool.max_idle_time` | `1m` | Max idle time before close |
| `db.ssl_ca` | `""` | Private CA (not used by `libsql`) |
| `db.ssl_cert` | `""` | Client certificate path (mutual TLS; not used by `libsql`) |
| `db.ssl_key` | `""` | Client key path (mutual TLS; not used by `libsql`) |

### `log.*`: Logging

| Key | Default | Description |
|-----|---------|-------------|
| `log.dir` | `{log_dir}` | Log directory (`--log`, then `LOG_DIR`, then this key) |
| `log.level` | `""` | `debug`, `info`, `warn` or `error`; empty follows the mode |
| `log.access.type` | `apache` | Access log layout: `apache`, `nginx`, `json` or `custom` |
| `log.access.file` | `access.log` | Access log file name inside `log.dir` |
| `log.error.file` | `error.log` | Error log file name inside `log.dir` |
| `log.custom` | `""` | Format string of the ACCESS log when `log.access.type` is `custom` (`custom` is accepted for the access log only; every other kind keeps the formats of its own row in "Log Files", and a `type: custom` set on another kind is invalid and ignored with one warning, the kind keeping its default). `log.access.custom` wins over this key. When the type is `custom` and both are empty, the access log uses its default layout, `apache`, with ONE warning; a configuration is never rejected for it ("Startup Never Fails") |
| `log.access.custom` | `""` | The access log's own format string, used when `log.access.type` is `custom`; it wins over `log.custom`; an empty value falls back to `log.custom`, and when both are empty the access log uses `apache` with ONE warning |
| `log.rotate` | `weekly,50MB` | Rotation policy for every log: any combination the "Rotation Options" table lists (`never`, `daily`, `weekly`, `monthly`, `yearly`, a size alone such as `50MB` or `1GB`, or a time and a size joined by a comma, whichever comes first) |
| `log.keep` | `none` | Rotated files kept: `none` deletes each file right after rotation, `N` keeps N files, `Nd`, `Nw` and `Nm` keep files for N days, weeks or months, `forever` never deletes ("Retention Options") |
| `log.compress` | `false` | Compress rotated files of every log kind with gzip (only useful when `log.keep` is not `none`); `log.audit.compress` is the only per-kind override (when it is `true` or `false` it wins for the audit log; the other kinds always follow `log.compress`) |
| `log.access.rotate` | `monthly` | Rotation policy of the access log, overriding `log.rotate` |
| `log.server.type` | `text` | Server log format |
| `log.error.type` | `text` | Error log format |
| `log.audit.enabled` | `true` | Write the audit log |
| `log.audit.type` | `json` | Audit log format |
| `log.audit.rotate` | `daily` | Rotation policy of the audit log |
| `log.audit.compress` | `""` | `true` or `false` for the audit log; empty follows `log.compress` (only useful when `log.audit.keep` is not `none`) |
| `log.security.type` | `fail2ban` | Security log format |
| `log.debug.enabled` | `false` | Debug log has an enabled flag since it's for troubleshooting only |
| `log.debug.type` | `text` | Debug log format |
| `log.syslog.enabled` | `false` | requires a valid address when enabled |
| `log.syslog.forward_debug` | `false` | true also forwards the debug stream to this sink only |
| `log.syslog.address` | `""` | Syslog target: `host`, `host:port` (an IPv6 literal in brackets, `[::1]:514`) or an absolute Unix socket path; a missing port takes the default of `log.syslog.transport` (UDP and TCP 514, TLS 6514); empty = no syslog |
| `log.syslog.transport` | `udp` | `udp`, `tcp` or `tls` |
| `log.syslog.app_name` | `"{project_name}"` | Syslog APP-NAME |
| `log.syslog.facility` | `user` | Syslog facility |
| `log.syslog.tls_verify_peer` | `true` | Verify the syslog server certificate (TLS only) |
| `log.syslog.tls_ca_file` | `""` | CA bundle for the syslog server |
| `log.syslog.tls_client_cert_file` | `""` | Client certificate for mutual TLS to syslog |
| `log.syslog.tls_client_key_file` | `""` | Client key for mutual TLS to syslog |
| `log.audit.file` | `audit.log` | Audit log file name inside `log.dir`: 1–64 characters of `[A-Za-z0-9._-]`; a name that ends in `.anchor` or equals another log file of the server (`server.log`, `access.log`, `error.log`, `security.log`, `debug.log`) is invalid, because the anchor `{stem}.anchor` or the other stream would share the file |
| `log.audit.keep` | `none` | none, N, Nd, Nw, Nm, or `forever` (never deleted) ("Audit Log Retention") |
| `log.audit.group` | `""` | System mode: an existing group that may read the audit log; empty = none |
| `log.audit.include_user_agent` | `true` | Add `actor.user_agent` to audit entries that come from a request ("Audit Log Format") |

### `output.*`: Terminal output

| Key | Default | Description |
|-----|---------|-------------|
| `output.color` | `auto` | Color of the server's own terminal output: `auto`, or any truthy or falsey value (`--color`, `{PROJECT_NAME}_OUTPUT_COLOR`); a non-empty `NO_COLOR` overrides it (PART 8) |
| `output.emoji` | unset | Truthy or falsey forces emojis on or off; unset is automatic (`{PROJECT_NAME}_OUTPUT_EMOJI`); a non-empty `NO_COLOR` overrides it (PART 8) |

### `metrics.*`: Metrics and Loki

| Key | Default | Description |
|-----|---------|-------------|
| `metrics.loki.url` | `""` | Full Loki push URL, which MUST end in `/loki/api/v1/push` ("Loki sink"); empty = no Loki forwarding |
| `metrics.loki.token.push` | `""` | Bearer token sent to Loki on every push (secret, set by the operator, never generated) |
| `metrics.loki.token.pull` | `""` | Token that protects `/server/metrics/loki` (secret, generated into `secrets.yml` when unset) |
| `metrics.loki.enabled` | `false` | Forward logs to Loki; requires a valid `metrics.loki.url` |
| `metrics.loki.debug` | `false` | true also forwards the debug stream to this sink only |
| `metrics.loki.tenant` | `""` | Loki tenant ID (`X-Scope-OrgID`) |
| `metrics.loki.username` | `""` | secret for Basic authentication |
| `metrics.loki.password` | `""` | secret for Basic authentication |
| `metrics.loki.environment` | `""` | Value of the `environment` label |
| `metrics.enabled` | `true` | Serve the metrics endpoint |
| `metrics.root.enabled` | `true` | Also serve metrics at the root path |
| `metrics.allow_unauthenticated` | `false` | Skip metrics token checks, for firewalled internal networks only |
| `metrics.prometheus.token` | `""` | Per-service bearer tokens - generated into secrets.yml when unset |
| `metrics.grafana.token` | `""` | Bearer token for Grafana scrapes (secret) |
| `metrics.include_system` | `true` | Include system metrics (CPU, memory, disk) |
| `metrics.include_runtime` | `true` | Include runtime metrics |
| `metrics.duration_buckets` | `[0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10]` | Histogram buckets for request duration (seconds) |
| `metrics.size_buckets` | `[100, 1000, 10000, 100000, 1000000, 10000000]` | Histogram buckets for request size (bytes) |

### `ssl.*`: TLS

| Key | Default | Description |
|-----|---------|-------------|
| `ssl.enabled` | `false` | Serve HTTPS directly (false: plain HTTP behind a reverse proxy) |
| `ssl.letsencrypt.enabled` | `false` | Obtain and renew certificates from Let's Encrypt |
| `ssl.cert` | `""` | Manual certificate path (PEM, full chain; user managed, no auto-renewal); when set and loadable the pair is used INSTEAD of auto-detection |
| `ssl.key` | `""` | Manual private-key path (PEM); empty means the key is in the `ssl.cert` file; a key without `ssl.cert` is ignored with ONE warning; a pair that cannot be loaded is ONE warning and auto-detection applies ("Startup Never Fails") |
| `ssl.min_version` | `"TLS1.2"` | TLS1.2, TLS1.3 |
| `ssl.letsencrypt.email` | `""` | ACME account e-mail; empty uses `contact.admin.email` |
| `ssl.letsencrypt.challenge` | `http-01` | http-01, tls-alpn-01, dns-01 |
| `ssl.letsencrypt.staging` | `false` | Use staging server for testing |
| `ssl.letsencrypt.domains` | `[]` | Certificate domains |
| `ssl.letsencrypt.dns_provider` | `""` | DNS provider ID; used by the `dns-01` challenge only |
| `ssl.letsencrypt.dns_credentials` | `{}` | ONE flat map of the provider's lego environment variable names to string values (secrets, kept in `secrets.yml`; the one exception is the key file path `DNSUPDATE_TSIG_FILE`, which stays in `server.yml` or a drop-in), for example `DNSUPDATE_TSIG_KEY: "acme"` |

### `limit.*`: Limits

| Key | Default | Description |
|-----|---------|-------------|
| `limit.read.requests` | `120` | per minute per IP (per token when authenticated) |
| `limit.read.window` | `60` | Window in seconds of the `read` class |
| `limit.write.requests` | `10` | per minute per IP (per token when authenticated) |
| `limit.write.window` | `60` | Window in seconds of the `write` class |
| `limit.health.requests` | `120` | per minute per IP (per token when authenticated) (health/status endpoints) |
| `limit.health.window` | `60` | Window in seconds of the `health` class |
| `limit.strict.requests` | `10` | Token issue, reveal, rotate and revoke: requests per window |
| `limit.strict.window` | `900` | Window in seconds of the `strict` class |
| `limit.auth_failures.requests` | `5` | Failed authentications per IP before lockout |
| `limit.auth_failures.window` | `900` | Window in seconds of the `auth_failures` class |
| `limit.auth_failures.prefix_requests` | `20` | Failed comparisons against one token prefix, all IPs together |
| `limit.auth_failures.global_requests` | `1000` | failed attempts server-wide |
| `limit.global_burst` | `240` | per minute per IP (per token when authenticated) (absolute ceiling across all endpoint types) |
| `limit.max_body_size` | `10MB` | Largest accepted request body |
| `limit.max_active_requests` | `CPU-scaled` | Optional override; omitted, it is `max(32, min(4096, logical CPUs × 64))` |
| `limit.read_timeout` | `30s` | HTTP read timeout |
| `limit.write_timeout` | `30s` | HTTP write timeout |
| `limit.idle_timeout` | `120s` | HTTP keep-alive idle timeout |

### `compression.*`: Compression

| Key | Default | Description |
|-----|---------|-------------|
| `compression.enabled` | `true` | Compress responses (gzip, brotli) when the client accepts it |
| `compression.level` | `5` | Compression level 1-9 |
| `compression.types` | `[text/html, text/css, text/javascript, application/json, application/xml]` | MIME types to compress |

### `web.*`: Web

| Key | Default | Description |
|-----|---------|-------------|
| `web.cors` | `"*"` | `*` (default: every origin allowed, credentials not allowed, no allow-list is built), `fqdn`, `remote`, an origin list or a mix; empty = no CORS |
| `web.hsts.enabled` | `true` | Send the `Strict-Transport-Security` header |
| `web.hsts.max_age_seconds` | `63072000` | HSTS lifetime in seconds (2 years, preload-list eligible) |
| `web.hsts.include_subdomains` | `true` | Add `includeSubDomains` to the HSTS header |
| `web.hsts.preload` | `true` | Add `preload` to the HSTS header |
| `web.reports.rate_limit_per_minute` | `60` | Public reports endpoints: refill rate per IP |
| `web.reports.rate_limit_per_ip_burst` | `10` | Token-bucket capacity per IP |
| `web.headers.coop` | `"unsafe-none"` | Modern / privacy / cross-origin headers — see subsections below |
| `web.headers.coep` | `"unsafe-none"` | Cross-Origin-Embedder-Policy |
| `web.headers.corp` | `"cross-origin"` | Cross-Origin-Resource-Policy |
| `web.headers.origin_agent_cluster` | `true` | Send the `Origin-Agent-Cluster` header |
| `web.headers.cross_domain_policies` | `"none"` | X-Permitted-Cross-Domain-Policies |
| `web.headers.dns_prefetch_control` | `""` | "" = omit (browser default) |
| `web.headers.honor_sec_gpc` | `true` | Treat a `Sec-GPC: 1` request as an opt-out of sale and sharing |
| `web.headers.honor_dnt` | `false` | DNT is dead in modern browsers — off by default |
| `web.headers.sec_fetch_validation` | `true` | Reject cross-site state-changing requests on frontend routes only (a CSRF defense layer) |
| `web.headers.server_timing_in_debug_only` | `true` | `true`: Server-Timing is emitted in debug mode only; `false`: it is never emitted, not even in debug mode. The production prohibition is absolute and no value of this key lifts it ("Server-Timing (Debug Mode Only)") |
| `web.headers.clear_site_data_on_consent_withdrawal` | `true` | Send `Clear-Site-Data` when consent is withdrawn |
| `web.headers.clear_site_data_execution_contexts` | `false` | `true`: token-revocation responses also send `executionContexts`, which reloads open SPA tabs (Forget, which revokes nothing, never does) |
| `web.headers.nel_enabled` | `true` | Send Network Error Logging headers |
| `web.headers.nel_max_age_seconds` | `2592000` | NEL `max_age` in seconds (30 days) |
| `web.headers.nel_include_subdomains` | `true` | NEL covers subdomains |
| `web.headers.nel_sample_rate` | `1.0` | 0.0..1.0 — sample failures to control volume |
| `web.csp.enabled` | `true` | Send the `Content-Security-Policy` header |
| `web.csp.mode` | `enforce` | enforce \| report-only |
| `web.csp.reports_enabled` | `true` | Accept and store CSP violation reports |
| `web.csp.reports_sample_rate` | `1.0` | Share of CSP violation reports that are stored, `0.0` to `1.0` |
| `web.robots.allow` | `- / - /api` | `robots.txt` Allow lines |
| `web.robots.deny` | `[]` | `robots.txt` Disallow lines |
| `web.security.report_url` | `"https://github.com/{project_org}/{project_name}/security/advisories/new"` | Primary contact — GitHub private vulnerability reporting |
| `web.security.keyservers` | `- keys.openpgp.org` | PGP keyservers the security key is published to |
| `web.security.expires` | `"{1year}"` | Auto-calculated 1 year from generation |
| `web.llms.include_endpoints` | `true` | Auto-generate endpoint list from routes |
| `web.llms.include_schemas` | `false` | Include request/response schemas (verbose) |
| `web.llms.custom_sections` | `[]` | Sections appended after the generated ones, in this order |
| `web.custom_domains.enabled` | `true` | Accept valid public host names whose DNS resolves to this server; see PART 8, “Custom Domains (DNS Only)” |
| `web.custom_domains.max` | `50` | Maximum accepted custom host names at once; `0` is unlimited |
| `web.ui.theme` | `dark` | Default theme for visitors without a theme cookie |
| `web.ui.accent` | `""` | Brand color `#RRGGBB`; empty = built-in |
| `web.announcements.enabled` | `true` | Show announcement banners |
| `web.announcements.messages` | `[]` | List of announcement messages |
| `web.csrf.enabled` | `true` | CSRF protection; disable only for an API-only deployment with no browser forms |
| `web.csrf.secure` | `auto` | `Secure` flag of the CSRF cookie: `auto` follows the scheme |
| `web.csrf.exempt_paths` | `[]` | Frontend paths exempt from CSRF (globs); `/api/**` never needs one |
| `web.headers.clear_site_data_on_token_revocation` | `true` | Send `Clear-Site-Data` when a token is revoked |
| `web.security.policy` | `""` | Disclosure policy page body (Markdown); empty uses the built-in safe-harbor text |

When custom domains are enabled, the server accepts only RFC 1123 host names with an ICANN public suffix and an effective top-level domain plus one. It rejects IPs, the reserved development suffixes (`localhost`, `test`, `example`, `invalid`, `local`, `lan`, `internal`, `home`, `localdomain`, `home.arpa`, `intranet`, `corp`, `private`), the project-name suffix, and overlay suffixes (`onion`, `i2p`, `exit`). A and AAAA records, following CNAMEs, must resolve to a detected server interface address. Successful checks are cached for one hour and failures for five minutes. A name beyond `web.custom_domains.max` is rejected with one warning; `0` removes the accepted-name cap. Accepted hosts are used in request-derived URLs and own-origin checks, with private or loopback direct destinations excluded for DNS-rebinding protection. HTTP-01 and TLS-ALPN-01 can obtain certificates for accepted names at the first handshake; DNS-01 remains limited to configured `DOMAIN` names, and reverse proxies hold their own certificates. ACME orders are limited to one per host every five minutes and ten per minute overall; a valid managed certificate outside its 30-day renewal window does not consume an order slot.

### `security.*`: Security

| Key | Default | Description |
|-----|---------|-------------|
| `security.encryption_key` | `""` | Base64 key (32 bytes) for data at rest; empty = generated at first run (secret) |
| `security.encryption_key_version` | `1` | Version of the at-rest key, raised by each rotation; kept in `secrets.yml` next to the key (not a secret itself) |
| `security.blocklists.enabled` | `true` | Master enable/disable for all blocklist enforcement |
| `security.blocklists.extra_sources` | `[]` | Blocklist sources the operator adds (the built-in firehol_level1 is always on) |
| `security.allowlist` | `[]` | A YAML list of IPs and CIDR ranges that bypass blocklists and country blocking. Each entry is an object with a required `cidr` (an IP or a CIDR) and an optional `description`, as in "Allowlist" of PART 12; a bare string entry is accepted as the `cidr` of an entry with no description. An entry whose `cidr` does not parse is invalid and skipped with one warning. The entries of the configuration example are illustrative, never defaults |
| `security.reports.retention_days` | `365` | Days closed security reports are kept |
| `security.blocked_ips` | `[]` | IPs and CIDR ranges blocked at start (list) |

### `restore.*`: Restore

| Key | Default | Description |
|-----|---------|-------------|
| `restore.max_archive_size` | `20GB` | Largest disaster-recovery archive file |
| `restore.max_expanded_size` | `50GB` | Largest total size of the expanded base plus incremental |
| `restore.max_files` | `1000000` | Most entries in the expansion |
| `restore.max_path_length` | `4096` | Longest entry path in bytes |

### `proxy.*`: Proxy

| Key | Default | Description |
|-----|---------|-------------|
| `proxy.trusted` | `[]` | Additional IPs/CIDRs to trust (the always-trusted ranges are never listed here) |
| `proxy.ip_header` | `auto` | Header that carries the client IP |

### `url_detection.*`: URL detection

| Key | Default | Description |
|-----|---------|-------------|
| `url_detection.learning` | `true` | Enable smart domain learning |
| `url_detection.min_samples` | `3` | Trusted-proxy requests before a learned host counts (an integer from 1 to 1000; an invalid value is handled like every invalid configuration value, "Unset, empty and invalid values") |
| `url_detection.sample_window` | `5m` | Time window for pattern analysis (a duration from `1m` to `24h`; an invalid value is handled like every invalid configuration value, "Unset, empty and invalid values") |
| `url_detection.log_changes` | `true` | Log domain changes to application log |
| `url_detection.live_reload` | `true` | Allow live reload without restart |

### `token.*`: Tokens

| Key | Default | Description |
|-----|---------|-------------|
| `token.cookie_max_age` | `1y` | Owner cookie lifetime; sliding, refreshed on use |
| `token.idle_purge_days` | `0` | Delete owners with no resources after this many idle days; 0 = never |
| `token.max_linked` | `25` | Most active linked tokens per owner |

### `notify.*`: Notifications

| Key | Default | Description |
|-----|---------|-------------|
| `notify.email.smtp_host` | `""` | SMTP host; empty autodetects a local server |
| `notify.email.smtp_port` | `587` | SMTP port |
| `notify.email.smtp_username` | `""` | SMTP user |
| `notify.email.smtp_password` | `""` | SMTP password (secret) |
| `notify.email.smtp_tls` | `auto` | `auto`, `starttls`, `tls` or `none` |
| `notify.email.from_name` | `""` | Sender name; empty = the application title |
| `notify.email.from_email` | `""` | Sender address; empty = `no-reply@{fqdn}` |
| `notify.email.reply_to` | `""` | Reply-To address of outgoing e-mail; empty = none |
| `notify.database_error.enabled` | `true` | Notify on repeated database errors |
| `notify.database_error.failures` | `3` | Failures before notifying |
| `notify.database_error.repeat` | `24h` | Minimum time between repeats |
| `notify.disk_low.enabled` | `true` | Notify when free disk space is low |
| `notify.disk_low.threshold_percent` | `85` | Used-space percent that triggers it |
| `notify.disk_low.repeat` | `24h` | Minimum time between repeats |
| `notify.webui.position` | `top-right` | Toast position |
| `notify.webui.duration` | `3` | Success and info toast seconds (0 = manual) |
| `notify.webui.warning_duration` | `5` | Warning toast seconds (0 = manual) |
| `notify.email.events_startup` | `false` | E-mail on startup |
| `notify.email.events_shutdown` | `false` | E-mail on shutdown |
| `notify.email.events_backup_complete` | `false` | E-mail on backup complete |
| `notify.email.events_backup_failed` | `true` | E-mail on backup failed |
| `notify.email.events_ssl_expiring` | `true` | E-mail on ssl expiring |
| `notify.email.events_ssl_renewed` | `false` | E-mail on ssl renewed |
| `notify.email.events_ssl_renewal_failed` | `true` | E-mail on ssl renewal failed |
| `notify.email.events_security_alert` | `true` | E-mail on security alert |
| `notify.email.events_scheduler_error` | `true` | E-mail on scheduler error |
| `notify.email.events_update_available` | `false` | E-mail on update available |
| `notify.email.events_update_installed` | `true` | E-mail on update installed |
| `notify.email.events_update_failed` | `true` | E-mail on update failed |
| `notify.email.events_update_staged` | `true` | E-mail on update staged |
| `notify.email.events_ip_blocked` | `false` | E-mail on an IP block other than the abuse-detection block, which always emails (through the `security_alert` template) |

### `contact.*`: Contacts

| Key | Default | Description |
|-----|---------|-------------|
| `contact.admin.email` | `"webmaster@{fqdn}"` | Server-internal recipient (RFC 2142 role mailbox, never public); empty is the same as unset. |
| `contact.admin.webhooks_telegram` | `""` | Telegram webhook URL for admin contact messages |
| `contact.admin.webhooks_discord` | `""` | Discord webhook URL for admin contact messages |
| `contact.admin.webhooks_slack` | `""` | Slack webhook URL for admin contact messages |
| `contact.admin.webhooks_generic` | `""` | Generic webhook URL for admin contact messages |
| `contact.security.email` | `"security@{fqdn}"` | RFC 2142 standard role mailbox |
| `contact.security.webhooks_telegram` | `""` | Telegram webhook URL for security contact messages |
| `contact.security.webhooks_discord` | `""` | Discord webhook URL for security contact messages |
| `contact.security.webhooks_slack` | `""` | Slack webhook URL for security contact messages |
| `contact.security.webhooks_generic` | `""` | Generic webhook URL for security contact messages |
| `contact.abuse.email` | `""` | RFC 2142 standard role mailbox is abuse@{fqdn} — opt in explicitly |
| `contact.abuse.webhooks_telegram` | `""` | Telegram webhook URL for abuse contact messages |
| `contact.abuse.webhooks_discord` | `""` | Discord webhook URL for abuse contact messages |
| `contact.abuse.webhooks_slack` | `""` | Slack webhook URL for abuse contact messages |
| `contact.abuse.webhooks_generic` | `""` | Generic webhook URL for abuse contact messages |
| `contact.dpo.name` | `""` | Data protection officer name |
| `contact.dpo.email` | `""` | Data protection officer e-mail |
| `contact.general.email` | `""` | General contact e-mail; empty means there is no PUBLIC general address (`{api_contact}` is omitted and the privacy page's DPO fallback shows no address) while delivery to the `general` recipient still goes to `contact.admin.email` ("Resolution Order Per Role") |
| `contact.general.webhooks_telegram` | `""` | Telegram webhook URL for general contact messages |
| `contact.general.webhooks_discord` | `""` | Discord webhook URL for general contact messages |
| `contact.general.webhooks_slack` | `""` | Slack webhook URL for general contact messages |
| `contact.general.webhooks_generic` | `""` | Generic webhook URL for general contact messages |

### `scheduler.*`: Scheduler

| Key | Default | Description |
|-----|---------|-------------|
| `scheduler.geoip_update.enabled` | `true` | Run the geoip update task |
| `scheduler.geoip_update.schedule` | random minute on Sunday from 03:00 to 05:59, saved at first run ("Randomized start time") | Cron expression or `@every {duration}` |
| `scheduler.geoip_update.retry_on_fail` | `true` | Retry the geoip update task after a failure |
| `scheduler.geoip_update.retry_delay` | `1h` | Wait before the retry |
| `scheduler.blocklist_update.enabled` | `true` | Run the blocklist update task |
| `scheduler.blocklist_update.schedule` | random minute from 03:00 to 05:59, saved at first run ("Randomized start time") | Cron expression or `@every {duration}` |
| `scheduler.blocklist_update.retry_on_fail` | `true` | Retry the blocklist update task after a failure |
| `scheduler.blocklist_update.retry_delay` | `1h` | Wait before the retry |
| `scheduler.cve_update.enabled` | `true` | Run the cve update task |
| `scheduler.cve_update.schedule` | random minute from 03:00 to 05:59, saved at first run ("Randomized start time") | Cron expression or `@every {duration}` |
| `scheduler.cve_update.retry_on_fail` | `true` | Retry the cve update task after a failure |
| `scheduler.cve_update.retry_delay` | `5m` | Wait before the retry |
| `scheduler.log_rotation.enabled` | `true` | Run the log rotation task |
| `scheduler.log_rotation.schedule` | `"0 0 * * *"` | Cron expression or `@every {duration}` |
| `scheduler.token_cleanup.enabled` | `true` | Run the token cleanup task |
| `scheduler.token_cleanup.schedule` | `"@every 15m"` | Cron expression or `@every {duration}` |
| `scheduler.backup_daily.enabled` | `true` | Run the backup daily task |
| `scheduler.backup_daily.schedule` | `"0 2 * * *"` | Cron expression or `@every {duration}` |
| `scheduler.ssl_renewal.enabled` | `true` | Run the ssl renewal task |
| `scheduler.ssl_renewal.schedule` | `"0 3 * * *"` | Cron expression or `@every {duration}` |
| `scheduler.healthcheck_self.enabled` | `true` | Run the healthcheck self task |
| `scheduler.healthcheck_self.schedule` | `"@every 5m"` | Cron expression or `@every {duration}` |
| `scheduler.tor_health.enabled` | `true` | Run the tor health task |
| `scheduler.tor_health.schedule` | `"@every 10m"` | Cron expression or `@every {duration}` |
| `scheduler.timezone` | `America/New_York` | Timezone of scheduled tasks |
| `scheduler.catch_up_window` | `1h` | Catch-up window |
| `scheduler.cookie_key_rotation.schedule` | `"20 3 * * *"` | Cron expression or `@every {duration}` |
| `scheduler.update_check.schedule` | random minute from 03:00 to 05:59, saved at first run ("Randomized start time") | Cron expression or `@every {duration}` |
| `scheduler.update_check.enabled` | `true` | Run the update check task |
| `scheduler.public_ip_refresh.schedule` | `"@every 12h"` | Cron expression or `@every {duration}` |
| `scheduler.public_ip_refresh.enabled` | `true` | Refresh public IPv4/IPv6 addresses used for display URLs; checks `ifcfg.us`, `ifconfig.co`, `ifconfig.me`, `api.ipify.org`, `icanhazip.com`, then `checkip.amazonaws.com` |
| `scheduler.keyserver_retry.schedule` | `"@every 15m"` | Cron expression or `@every {duration}` |
| `scheduler.keyserver_retry.enabled` | `true` | Run the keyserver retry task |
| `scheduler.backup_hourly.schedule` | `"@hourly"` | Cron expression or `@every {duration}` |
| `scheduler.backup_hourly.enabled` | `false` | Run the backup hourly task |
| `scheduler.database_check.schedule` | `"@every 1m"` | Cron expression or `@every {duration}` |
| `scheduler.disk_check.schedule` | `"@every 5m"` | Cron expression or `@every {duration}` |
| `scheduler.security_cleanup.enabled` | `true` | Run the security cleanup task |
| `scheduler.security_cleanup.schedule` | `"30 3 * * *"` | Cron expression or `@every {duration}` |
| `scheduler.ip_block_cleanup.enabled` | `true` | Run the ip block cleanup task |
| `scheduler.ip_block_cleanup.schedule` | `"@every 1m"` | Cron expression or `@every {duration}` |
| `scheduler.health_probe.enabled` | `true` | Run the health probe task |
| `scheduler.health_probe.schedule` | `"@every 30s"` | Cron expression or `@every {duration}` |
| `scheduler.i2p_health.enabled` | `true` | Run the i2p health task |
| `scheduler.i2p_health.schedule` | `"@every 10m"` | Cron expression or `@every {duration}` |
| `scheduler.disk_check.enabled` | `true` | Run the disk check task |
| `scheduler.database_check.enabled` | `true` | Run the database check task |

### `maintenance.*`: Maintenance

| Key | Default | Description |
|-----|---------|-------------|
| `maintenance.self_healing.retry_interval` | `30s` | Time between recovery attempts |
| `maintenance.self_healing.max_attempts` | `0` | Attempts before giving up; 0 = unlimited |
| `maintenance.cleanup.disk_threshold` | `90` | Start cleanup above this used-disk percent |
| `maintenance.cleanup.log_retention_days` | `7` | Days of logs kept by cleanup |
| `maintenance.notify.on_enter` | `true` | Email when maintenance mode starts (the `maintenance_entered` template, to `contact.admin.email`; needs email configured) |
| `maintenance.notify.on_exit` | `true` | The one switch of the `maintenance_recovered` email, sent to `contact.admin.email` when the server leaves maintenance mode (needs email configured); it gates no other notification, and the `server.maintenance_exited` audit event is written either way |

### `backup.*`: Backup

| Key | Default | Description |
|-----|---------|-------------|
| `backup.dir` | `{backup_dir}` | Backup directory (`--backup`, then `BACKUP_DIR`, then this key) |
| `backup.encryption.password` | `""` | Backup password (secret, kept in `secrets.yml`); when set, backups are encrypted with it |
| `backup.encryption.enabled` | `false` | Derived and read-only: `true` exactly when a backup password is set, so it is `false` until the operator sets one (the password is optional) |
| `backup.retention.max_backups` | `1` | Most backups kept (1-365) |
| `backup.retention.keep_weekly` | `0` | Weekly backups kept (0-52) |
| `backup.retention.keep_monthly` | `0` | Monthly backups kept (0-12) |
| `backup.retention.keep_yearly` | `0` | Yearly backups kept (0-10) |
| `backup.retention.max_total_size` | `"10%"` | Hard cap on the total size of all backups |

### `cli.*`: CLI distribution

| Key | Default | Description |
|-----|---------|-------------|
| `cli.binary_download.dir` | `{data_dir}/cli` | Directory holding the release files the server distributes (a directory: a change needs a restart) |
| `cli.binary_download.require_auth` | `false` | `true`: the CLI binary download needs an `Authorization: Bearer` token; `false`: it is public |

### `update.*`: Updates

| Key | Default | Description |
|-----|---------|-------------|
| `update.branch` | `stable` | Release channel |
| `update.auto_install` | `false` | Install updates the update check finds (false: notify only) |
| `update.defer_days` | `0` | Adopt a release only after it is this many days old (0-365) |
| `update.cli_min_version` | `""` | Lowest CLI version the server accepts; empty = no minimum |

### `tor.*`: Tor

| Key | Default | Description |
|-----|---------|-------------|
| `tor.enabled` | `true` | Truthy or falsy: start the hidden service when the `tor` binary exists; false never starts Tor |
| `tor.contact_email` | `""` | E-mail shown on Tor responses; empty = none |
| `tor.binary` | `""` | Path to Tor binary (auto-detected if empty) Leave empty for auto-detection (recommended) |
| `tor.expose` | `false` | Publish the `.onion` address in `/api/autodiscover` |
| `tor.use_network` | `false` | Send outbound requests through Tor |

### `i2p.*`: I2P

| Key | Default | Description |
|-----|---------|-------------|
| `i2p.enabled` | `false` | Truthy or falsy; the default is true in an application container and false elsewhere |
| `i2p.expose` | `false` | Publish the `.b32.i2p` address in `/api/autodiscover` |
| `i2p.binary` | `""` | Path of `i2pd`; empty = detect |
| `i2p.sam_address` | `""` | External SAM bridge `host:port`, used only when no `i2pd` binary exists |

### `geoip.*`: GeoIP

| Key | Default | Description |
|-----|---------|-------------|
| `geoip.deny_countries` | `[]` | Block these ISO country codes |
| `geoip.allow_countries` | `[]` | Allow only these ISO country codes (wins over deny) |
| `geoip.unknown_behavior` | `allow` | `allow` or `block` for a request whose successful lookup finds no country (`UNKNOWN`); independent of the country allowlist, so `allow` keeps those requests unrestricted even when an allowlist is set |
| `geoip.tor_behavior` | `allow` | `allow` or `block` for Tor requests: the requests classified by "Tor Request Detection" (the `Host` matches `tor.onion_address`); no exit-node list is used |
| `geoip.content_restrictions` | `{}` | Map of ISO country code to restricted content IDs |
| `geoip.presets` | `{}` | Named country lists reused in allow and deny |

### `privacy.*`: Privacy

| Key | Default | Description |
|-----|---------|-------------|
| `privacy.data.sold` | `false` | Declare that user data is sold (true selects the sale notice) |
| `privacy.data.stored_on_server` | `true` | Where is user data stored? All data on this server (not third-party cloud) |
| `privacy.data.sharing` | `[{condition: analytics, when: "Tracking configured (tracking.type set) AND user consents", data: "Page views, browser type, country; the provider also receives the visitor's IP address, because the visitor's browser contacts it"}, {condition: email, when: "SMTP configured for sending emails", data: "Email address, message content"}, {condition: user_initiated, when: "User explicitly shares content (social buttons, exports)", data: "Whatever user chooses to share"}]` | When data MAY be shared with third parties |
| `privacy.retention.period` | `""` | How long user data is kept (shown on the privacy page; empty = the translated built-in text) |
| `privacy.retention.export_available` | `true` | Can users export their data? |
| `privacy.retention.deletion_available` | `true` | Can users delete their account? |
| `privacy.consent.show_until_acknowledged` | `true` | Show the banner until the visitor acts |
| `privacy.consent.message` | `"In accordance with the EU GDPR law this message is being displayed. We use cookies for essential site functionality and, with your consent, for preferences and analytics. Your data is stored on our servers and is never sold."` | Non-essential cookies and tracking are OPT-IN |
| `privacy.consent.message_if_sold` | `"In accordance with the EU GDPR law this message is being displayed. We use cookies for essential site functionality and, with your consent, for preferences and analytics. Your data may be shared with or sold to third parties as described in our Privacy Policy."` | Banner message when `privacy.data.sold` is `true` (dynamic) |
| `privacy.consent.policy_text` | `"Privacy Policy"` | Privacy policy link |
| `privacy.consent.policy_url` | `"/server/privacy"` | Privacy policy URL |
| `privacy.consent.policy_version` | `"1"` | Policy version recorded with every consent event |
| `privacy.consent.buttons_decline` | `"Decline"` | Decline button text |
| `privacy.consent.buttons_accept` | `"I Agree"` | Accept button text |
| `privacy.consent.show_preferences` | `true` | Show "Manage Preferences" link for granular control |
| `privacy.consent.preferences_text` | `"Manage Preferences"` | Preferences link text |
| `privacy.cookies.preferences_enabled` | `true` | Offer the preferences cookie category |
| `privacy.cookies.analytics_enabled` | `true` | Offer the analytics cookie category |
| `privacy.third_party.services` | `[]` | Third-party services declared to visitors (list) |

### `compliance.*`: Compliance

| Key | Default | Description |
|-----|---------|-------------|
| `compliance.gdpr` | `false` | All disabled by default - enable individually |
| `compliance.ccpa` | `false` | Declare CCPA compliance |
| `compliance.hipaa` | `false` | Declare HIPAA compliance |
| `compliance.soc2` | `false` | Declare SOC2 compliance |
| `compliance.pci_dss` | `false` | Declare PCI_DSS compliance |
| `compliance.iso27001` | `false` | Declare ISO27001 compliance |
| `compliance.fedramp` | `false` | Declare FEDRAMP compliance |
| `compliance.lgpd` | `false` | Declare LGPD compliance |
| `compliance.pipeda` | `false` | Declare PIPEDA compliance |
| `compliance.appi` | `false` | Declare APPI compliance |
| `compliance.pdpa` | `false` | Declare PDPA compliance |

### `tracking.*`: Tracking

| Key | Default | Description |
|-----|---------|-------------|
| `tracking.type` | `""` | `google`, `matomo`, `piwik`, `owa`, `fathom`, `plausible`, `umami`, `simple`, `cloudflare` or `none` |
| `tracking.id` | `""` | Tracking/Site ID (format depends on type) |
| `tracking.url` | `""` | Self-hosted analytics URL (required for matomo, piwik, owa, umami) |

### `third_party.*`: Third-party services

| Key | Default | Description |
|-----|---------|-------------|
| `third_party.maps.enabled` | `false` | The project's source sets the default |
| `third_party.maps.provider` | `openstreetmap` | openstreetmap or custom |
| `third_party.maps.tile_url` | `"https://tile.openstreetmap.org/{z}/{x}/{y}.png"` | Map tile URL template |
| `third_party.maps.attribution` | `"© OpenStreetMap contributors"` | Map attribution text |
| `third_party.maps.proxy` | `false` | `true`: the server fetches the tiles and no browser contacts the provider (required for Tor and I2P visitors) |
| `third_party.maps.geocoder_url` | `"https://nominatim.openstreetmap.org"` | Geocoder URL |

### `branding.*`: Branding

| Key | Default | Description |
|-----|---------|-------------|
| `branding.title` | `{app_name}` | The application name shown everywhere (brand, page titles, About, email `{app_name}`): the IDEA.md project variable `app_name` (the display name, for example `Jokes API`; `project_name` when `app_name` is absent), never the lowercase slug unless that is the display name; setting the key overrides it |
| `branding.tagline` | `""` | Short slogan: one string, or a map of language tag to string |
| `branding.description` | `""` | Longer description for page metadata (meta and OpenGraph description, manifest, `llms.txt`, health); it never replaces the visible About content, which comes from IDEA.md |
| `branding.favicon` | `""` | https URL, data |
| `branding.logo` | `""` | https URL, data |
| `branding.content.{name}.format` | `md` | `md` (default), `html` or `txt`; `header` and `footer` are `html` only. `{name}` is `header`, `about`, `privacy`, `terms` or `footer` ("Page Content") |
| `branding.content.{name}.body` | (empty) | One string for every language, or a map from language code to string with an optional `default` key (`{ default: ..., fr: ... }`); empty or absent means no entry: the built-in content alone |

### `seo.*`: SEO

| Key | Default | Description |
|-----|---------|-------------|
| `seo.keywords` | `[]` | Meta keywords (list) |
| `seo.author` | `""` | Author/organization name |
| `seo.og_image` | `""` | OpenGraph image URL for social sharing |
| `seo.twitter_handle` | `""` | Twitter @handle for cards |
| `seo.title_separator` | `" - "` | Separator between the title and the tagline in <title> |
| `seo.meta_tags` | `{}` | Extra <meta name="..." content="..."> tags |
| `seo.canonical` | `""` | Absolute https URL that replaces the request origin in canonical and og:url links |
| `seo.noindex` | `false` | true = every page is marked noindex,nofollow (a private instance) |
| `seo.opengraph.enabled` | `true` | false = no og:* tags |
| `seo.opengraph.type` | `website` | og:type |
| `seo.opengraph.site_name` | `""` | og:site_name |
| `seo.twitter.enabled` | `true` | false = no twitter:* tags |
| `seo.twitter.card` | `summary_large_image` | summary or summary_large_image |
| `seo.twitter.creator` | `""` | @handle of the content creator |
| `seo.verification.google` | `""` | Google Search Console verification code |
| `seo.verification.bing` | `""` | Bing Webmaster Tools |
| `seo.verification.yandex` | `""` | Yandex Webmaster |
| `seo.verification.baidu` | `""` | Baidu Webmaster |
| `seo.verification.pinterest` | `""` | Pinterest verification |
| `seo.verification.facebook` | `""` | Facebook domain verification |
| `seo.verification.custom` | `[]` | Custom meta tags (see below) |
| `seo.sitemap.max_urls` | `50000` | Sitemap protocol limit |
| `seo.sitemap.include_images` | `false` | Add <image:image> entries for each page's images (see "Sitemap images") |
| `seo.feed.max_items` | `50` | Entries per feed |
| `seo.feed.title` | `""` | Channel/feed title |

### `page.*`: Pages

| Key | Default | Description |
|-----|---------|-------------|
| `page.contact.enabled` | `true` | Enable the report form (security, abuse, DMCA, privacy) |
| `page.contact.captcha` | `simple` | Captcha type: `simple`, `recaptcha` or `hcaptcha` |
| `page.contact.captcha_site_key` | `""` | Provider keys, required only for recaptcha and hcaptcha (ignored for simple) |
| `page.contact.captcha_secret_key` | `""` | Captcha secret (secret) |
| `page.contact.success_message` | `"Thank you for your message. We'll respond soon."` | Success message after form submission |
| `page.help.content` | `""` | Help page content (markdown supported) Project-specific - must be defined per application |
| `page.help.mcp` | `""` | MCP help section (#project), appended after the base MCP help sections |

### `i18n.*`: Languages

| Key | Default | Description |
|-----|---------|-------------|
| `i18n.default_language` | `en` | Language used when the visitor has no preference |
| `i18n.available_languages` | `[en, es, fr, de, it, ar]` | Languages offered in the language picker (enabled languages); the shown default is the required minimum, and every extra locale the project embeds and registers is added to it |

### `debug.*`: Debug

| Key | Default | Description |
|-----|---------|-------------|
| `debug.pprof` | `true` | Serve pprof under `/debug/pprof/` in debug mode |
| `debug.log_queries` | `true` | Log SQL queries in debug mode |
| `debug.log_cache` | `true` | Log cache operations in debug mode |
| `debug.log_bodies` | `false` | Log request and response bodies in debug mode |
| `debug.max_body_log_size` | `10KB` | Largest body logged |
| `debug.block_profile_rate` | `1` | Block profile rate (0 = off) |
| `debug.mutex_profile_fraction` | `1` | Mutex profile fraction (0 = off) |
| `debug.runtime_endpoints` | `true` | Serve runtime endpoints in debug mode |

### `healthz.*`: Health

| Key | Default | Description |
|-----|---------|-------------|
| `healthz.root.enabled` | `false` | Also mount `/healthz` on the same handler as `/server/healthz` |
