# API

The API uses `/api/{api_version}` (the current version is `v1`). Joke retrieval is public and read-only. Linked owner tokens have a `read` or `read-write` scope; `read-write` is the default, and a primary token always has `global` scope. Scope limits operations on owner resources, while token management remains primary-token-only. API responses default to JSON. Supported GET routes return plain text when `.txt` is appended or the request accepts `text/plain`; `Accept: application/json` selects JSON unless the URL ends in `.txt`. API JSON uses two-space indentation and ends with one newline. JSON API responses use `{ "ok": true, "data": ... }` on success and `{ "ok": false, "error": "ERROR_CODE", "message": "...", "details": {} }` on failure. Health responses remain the bare health object. GraphQL uses its native `data`/`errors` response map, and MCP uses its protocol-native JSON-RPC response shape.

Every GET route also accepts HEAD and returns the corresponding response status and headers without a body. HEAD does not set cookies or consume one-use security-report status links.

Public pages also honor `Accept: application/json` by returning the same response as their paired public API GET route. `/server/preferences/tokens` has no JSON page representation and returns `406 Not Acceptable`; its HTML page remains available for browser token management. The emailed security-report status page is a one-shot link and has no API mirror.

## Public Pages

The server renders these pages as HTML. Pages under `/server/` use the shared document shell, locale catalog, and theme. Most page content is public; the owner-token page offers initial token creation or restoration and requires the owner credential for existing-token management, while security-report status requires its single-use link token.

| Method | Path | Purpose |
|---|---|---|
| GET | `/` | Localized homepage with live joke and category counts |
| GET | `/browse` | Paginated joke collection |
| GET | `/search` | Search jokes |
| GET | `/random` | Random joke page |
| GET | `/jokes/{id}` | Joke detail by public UUID |
| GET | `/categories` | Category list |
| GET | `/categories/{category}` | Category collection |
| GET | `/server` | Permanent redirect to `/server/about` |
| GET | `/server/about` | About and attribution |
| GET | `/server/help` | Help index |
| GET | `/server/help/mcp` | MCP connection help |
| GET | `/server/healthz` | Human-readable service health |
| GET | `/server/privacy` | Privacy policy |
| GET | `/server/tracking.js` | Consent-gated same-origin analytics initialization; no cache and `404` when disabled, unconsented, or served through Tor/I2P |
| GET | `/server/terms` | Terms of service |
| GET | `/server/dpo` | Data protection contact |
| GET | `/server/contact` | Contact and report form |
| GET | `/server/security` | Security overview and reporting instructions |
| GET | `/server/security/policy` | Security policy |
| GET | `/server/security/thanks` | Security acknowledgments |
| GET | `/server/security/report/{tracking_id}` | Token-gated report status |
| GET | `/server/preferences` | Guest preferences |
| GET | `/server/preferences/tokens` | Owner-token management |
| GET | `/server/preferences/sync` | Preference export/import |
| POST | `/server/announcements/dismiss` | Dismiss an active, dismissible public announcement |
| GET | `/server/docs/swagger` | Interactive OpenAPI reference |
| GET | `/server/docs/graphql` | GraphiQL editor |

Preference, consent, CCPA, contact, and token actions use HTML forms and server-side validation. Preferences submit with POST `/server/preferences`; the response redirects with `303`, and a visitor without preference-cookie consent receives `consent_required=1` on the redirect target. The landing page displays a notice linking to the privacy controls. Invalid preference values are ignored on the web form; a missing or invalid CSRF token returns `403`. The cookie banner's Manage Preferences link opens the consent dialog with JavaScript and points to `/server/privacy#cookie-preferences` without JavaScript; that privacy-page form submits `choice=save` with selected `consent_preferences` and `consent_analytics` fields to `/server/consent`. `choice=accept` and `choice=decline` remain the banner's accept-all and essential-only actions. CCPA requests use POST `/server/ccpa`. Owner-token actions use POST `/server/preferences/token/{create|restore|reveal|rotate|revoke|forget}`. Linked-token actions use POST `/server/preferences/tokens` and `/server/preferences/tokens/{token_id}/{reveal|rotate|update|revoke}`. The sync form accepts a pasted share URL, query string, or base64url code at POST `/server/preferences/sync`; shared links use GET `/server/preferences/sync/import` and apply immediately with a `303` redirect.

When the server runs in debug mode, `/debug/components` renders the shared and project component gallery. It requires the operator token as a Bearer credential; the route is not mounted when debug mode is off.

Security contact reports use the two-step review flow. A confirmed API submission returns `{ "ok": true, "data": { "tracking_id": "sec_..." } }`; the HTML form renders the tracking ID and mentions an acknowledgment email only when delivery succeeded.

## Discovery and Static Routes

| Method | Path | Purpose |
|---|---|---|
| GET, HEAD | `/robots.txt` | Crawler rules |
| GET, HEAD | `/sitemap.xml` | Sitemap |
| GET, HEAD | `/feed.xml` | Atom feed; the current corpus has no item creation timestamps, so the feed is valid and empty |
| GET, HEAD | `/rss.xml` | RSS 2.0 feed; the current corpus has no item creation timestamps, so the feed is valid and empty |
| GET, HEAD | `/favicon.ico` | Configured browser favicon or embedded default |
| GET, HEAD | `/branding/assets/{filename}` | Validated local branding image |
| GET, HEAD | `/.well-known/security.txt` | Security contact and policy metadata, including Encryption while a key is published |
| GET, HEAD | `/.well-known/pgp-key.asc` | Active security-report public key; 404 when unavailable or publication is disabled |
| GET, HEAD | `/.well-known/llms.txt`, `/llms.txt` | Machine-readable project guidance |
| GET | `/manifest.json` | Web app manifest |
| GET | `/sw.js` | Service worker |
| GET | `/static/*` | Static assets |
| GET | `/api/autodiscover` | API and CLI release discovery |
| GET | `/api/{api_version}/cli/binaries/{filename}` | Published CLI binary download |

| Method | Endpoint | Purpose |
|---|---|---|
| GET | `/api/{api_version}/jokes/random` | One random joke; optional category, include/exclude, and name replacement |
| GET | `/api/{api_version}/jokes/random/{count}` | Multiple random jokes; optional category, include/exclude, and name replacement |
| GET | `/api/{api_version}/jokes/{id}` | Joke by opaque UUID v4 with optional name replacement; the embedded dataset's numeric source ID is never exposed |
| GET | `/api/{api_version}/jokes/all` | Collection; pagination, search, category, include/exclude, and name replacement filters |
| GET | `/api/{api_version}/jokes/search?q={query}` | Search the collection |
| GET | `/api/{api_version}/jokes/categories` | Category names and counts |
| GET | `/api/{api_version}/jokes/categories/{category}` | Jokes in a category |
| GET | `/api/{api_version}/jokes/count` | Collection totals |
| GET | `/api/{api_version}/homepage` | Localized homepage content and live collection statistics |
| GET | `/jokes/{id}` | Server-rendered joke detail page by opaque UUID v4; unknown IDs return a themed 404 |
| GET | `/api/{api_version}` | API name, version, collection counts, and route links |
| GET | `/api/{api_version}/server/healthz` | JSON service health |
| GET | `/healthz` | Optional direct alias to the server health handler; enabled with `healthz.root.enabled: true` (default: false) |
| GET | `/api/{api_version}/server/swagger` | OpenAPI document |
| GET, POST | `/api/{api_version}/server/graphql` | Public, read-only GraphQL query; GET uses `query`, optional JSON `variables`, and `operationName` URL parameters, while POST uses a JSON body. A GET without `query` returns HTTP 422 and `application/graphql-response+json` with a `VALIDATION_FAILED` GraphQL error and no `data` field. `/api/graphql` is the direct alias. |
| GET, POST | `/api/{api_version}/server/preferences` | Read or save guest preferences |
| GET | `/api/{api_version}/server/preferences/sync` | Export guest preferences as JSON |
| GET | `/api/{api_version}/server/preferences/sync/import` | Apply guest preferences from query/code |
| GET | `/api/{api_version}/server/{about,help,contact,help/mcp,privacy,terms,dpo,security,security/policy,security/thanks}` | JSON mirrors of public service pages |
| POST | `/api/{api_version}/server/contact` | Submit a contact or report form through its validation and review flow |
| POST | `/api/{api_version}/server/reports/{name}` | Public browser report intake (`csp`, `nel`, `default`, `deprecation`, `intervention`, `crash`, or `error`); bounded body, rate-limited by client IP, no payload echo |
| GET | `/api/{api_version}/server/preferences/tokens` | List tokens for the authenticated primary owner token |
| POST | `/api/{api_version}/server/preferences/tokens/primary` | Issue the caller's primary owner token |
| POST | `/api/{api_version}/server/preferences/tokens/primary/reveal` | Reveal the authenticated primary token once |
| POST | `/api/{api_version}/server/preferences/tokens/primary/rotate` | Rotate the authenticated primary token in place |
| DELETE | `/api/{api_version}/server/preferences/tokens/primary` | Revoke the caller's owner and linked tokens |
| POST | `/api/{api_version}/server/preferences/tokens` | Create a linked token (primary token required) |
| POST | `/api/{api_version}/server/preferences/tokens/{token_id}/reveal` | Reveal a linked token (primary token required) |
| POST | `/api/{api_version}/server/preferences/tokens/{token_id}/rotate` | Rotate a linked token (primary token required) |
| PATCH | `/api/{api_version}/server/preferences/tokens/{token_id}` | Rename or update a linked token (primary token required) |
| DELETE | `/api/{api_version}/server/preferences/tokens/{token_id}` | Revoke a linked token (primary token required) |
| GET | `/api/{api_version}/server/auth/check` | Check the presented token and return its owner/token kind |
| POST | `/api/{api_version}/server/mcp` | Stateless Streamable HTTP MCP endpoint; valid Bearer token required |
| GET | `/api/{api_version}/server/metrics[/{service}]` | Internal metrics services; each service requires its own Bearer token |
| GET | `/api/autodiscover` | Public API version, public origins, exposed overlay addresses, and verified CLI release metadata |

Preference API responses return the effective `theme`, `lang`, and `prefs` object. Sync export adds `url` and `code`; sync import and save add `applied` and `ignored` arrays. Preferences are guest cookies, so these endpoints do not require account authentication or API CSRF tokens. A write is applied only when the visitor has accepted the Preferences cookie category; otherwise the response reports the valid requested keys as ignored and sets `consent_required: true`. Save returns `400 VALIDATION_FAILED` when no submitted value is valid. Import remains a successful response for invalid or empty input. The web form uses normal CSRF protection and `303` redirects.

Autodiscovery returns a standard `{ "ok": true, "data": ... }` envelope. `data` contains the project `name`, running `version`, `api.current_version`, public origin URLs in `urls`, and verified `cli_versions` plus `cli_min_version`. On onion and I2P requests, `urls` is empty to avoid disclosing clearnet origins. The `onion` and `i2p` addresses appear only when the operator explicitly exposes a healthy overlay. It does not publish server settings or option lists.

The versionless service endpoints `/api/healthz`, `/api/healthz.txt`, `/api/swagger`, `/api/graphql`, `/api/metrics[/{service}]`, and `/api/mcp` are aliases; `/mcp` is the root MCP alias. `/healthz` is a separate optional direct alias controlled by `healthz.root.enabled`; it defaults to disabled. OpenAPI is JSON only at `/api/{api_version}/server/swagger` and its `/api/swagger` alias. MCP accepts POST only and requires a valid owner, linked-owner, or operator Bearer token. The central API route registry supplies the mounted API routes, OpenAPI document, llms.txt, text serializer metadata, and MCP tool catalog. Internal metrics routes are not advertised by discovery.

Every HTTP response includes the public `X-Build` header with the running build stamp (`version-shortcommit`). Browser clients can compare it with the stamp embedded in the rendered page and reload after an update; if a form has unsaved changes, the page offers a reload action instead. For allowed cross-origin requests, `X-Build`, `ETag`, and `Retry-After` are exposed to browser JavaScript. Rendered HTML uses `Cache-Control: no-store` and a build-stamped `ETag`.

The `/api/{api_version}/server/about` and `/api/{api_version}/server/terms` mirrors return `title`, source `content`, and `format`. `/api/{api_version}/server/help` returns those fields plus the ordered registered `pages` list; `/api/{api_version}/server/help/mcp` returns the MCP connection details. `/api/{api_version}/server/security` returns ordered `contacts`, an RFC 3339 `expires` value, the PGP availability object, absolute policy and acknowledgments URLs, and `report_url` only while the report form is enabled. `/api/{api_version}/server/security/thanks` returns `entries` with only `credit`, `date`, and `severity`.

The help mirror includes real API examples and documentation links. It includes Tor and I2P addresses and setup instructions only when the corresponding overlay is enabled, published, and healthy. The privacy mirror's `tracking` object and `third_party.services` reflect the configured analytics provider. Analytics script initialization is served from `/server/tracking.js` only after consent; the route is uncached and returns `404` when disabled, unconsented, or requested through an overlay address. CSP permits only the configured provider domains, and tracking never adds inline scripts.

The contact-form descriptor includes a `captcha` object. `simple` returns a single-use question challenge; configured `recaptcha` and `hcaptcha` descriptors include the public `site_key` and a built-in `fallback` challenge for API clients. Submit a provider token as `captcha_response` (or the provider's native response field), or submit the fallback `captcha_id` and `captcha_answer`. Provider verification fails closed. Requests served on Tor or I2P always use the simple challenge and never call a clearnet CAPTCHA provider.

The `/api/{api_version}/server/dpo` mirror returns the configured DPO name, the DPO email or general-contact fallback, and an absolute privacy-policy URL resolved for the current request. It returns an empty email when neither address is configured and never publishes the administrator email. The emailed security-report status link is a token-gated HTML page at `/server/security/report/{tracking_id}`; it has no JSON mirror.

Health responses include the public-safe project, status, version/build, runtime, normalized database engine and locality, feature, component-check, and aggregate-stat fields. The loaded catalog size is `stats.jokes_total`. `pending_restart` is present only when a config change requires a restart, and `restart_reason` lists the settings that changed. `degraded_reasons` appears only for `degraded` status when a credential or migration reason is not represented by component checks; its values are `server_token_invalid`, `secrets_unreadable`, `config_conflict`, and `config_migration_failed`. API text prints the stable keys, while HTML and frontend text use localized labels. The JSON `uptime` value and health `.txt` output remain compact machine-readable values; server-rendered health pages format uptime, counts, and human-readable dates with the selected locale. Shared human-readable duration, byte-size, and count formatting uses the six embedded locale catalogs. `stats.requests_total` is persisted in the database and written in batches no more than once every 60 seconds, with a final shutdown flush, so it survives restarts. `stats.requests_24h` uses the current partial hour and the preceding 23 hourly buckets. Both counters exclude health probes and the `/server/metrics` scrape. `stats.active_connections` is sampled with the shared health snapshot and may be zero; serving a cached health response does not count that request in the sample. Cached core probes refresh every 30 seconds: database read/write queries, a configured-cache `SET`/`GET`/`DEL` round trip and in-process cache check, a data-volume probe-file write/removal plus free-space check, and the scheduler heartbeat. Health responses read those cached results rather than running probes. `features.cache.fallback` is `true` while an external rate-limit cache is unreachable and rate-limit counters use the bounded in-process fallback; `checks.cache` remains a separate `ok` or `error` component result. For a remote primary database, `features.database.fallback` is present and `false` unless the local SQLite mirror serves traffic; while it does, `checks.database` is `degraded` and the fallback value is `true`. Local primary databases omit this feature field. `features.geoip` is always the literal `active`; `checks.geoip_country`, `checks.geoip_asn`, `checks.geoip_city_ipv4`, and `checks.geoip_city_ipv6` report dataset availability independently. GeoIP data enriches responses, and its dataset checks do not make the service unhealthy. During maintenance, the response includes `maintenance.reason`, operator guidance in `maintenance.message`, the start time, and self-healing attempt state; the same information is rendered at `/server/healthz`. Database guidance covers connectivity and credentials; disk and write guidance covers capacity, permissions, and configured cleanup. Health is `200` for `healthy`, `degraded`, or `restart_required`; critical failure, maintenance, and shutdown states return `503` while retaining the response body. Health `.txt` output uses machine-readable dot notation.

The health payload's `stats.jokes_total` is the current loaded catalog size and is exposed as a non-negative int64 in OpenAPI and as `HealthStatEntry.value` in GraphQL.

For example, a successful joke request returns `{ "ok": true, "data": { "id": "...", "joke": "..." } }`. Unknown resources return HTTP `404` with `{ "ok": false, "error": "NOT_FOUND", "message": "resource not found", "details": {} }`.

Examples:

```bash
: "${JOKES_SERVER_URL:?Set JOKES_SERVER_URL to the deployed API base URL}"
curl -q -LSsf "$JOKES_SERVER_URL/api/{api_version}/jokes/random"
curl -q -LSsf "$JOKES_SERVER_URL/api/{api_version}/jokes/search?q=programming&limit=10"
curl -q -LSsf "$JOKES_SERVER_URL/api/{api_version}/jokes/categories"
curl -q -LSsf "$JOKES_SERVER_URL/api/{api_version}/server/swagger"
```

Browser references are available at `/server/docs/swagger` and `/server/docs/graphql`. Metrics are internal operational endpoints: `/server/metrics[/prometheus]` returns Prometheus exposition, `/server/metrics/grafana` returns a dashboard, and `/server/metrics/loki` returns read-only delivery status without log content. Each service has a separate Bearer token generated in `secrets.yml`; `/metrics[/{service}]` aliases are enabled by default and can be disabled with `metrics.root.enabled: false`. Restrict these paths at the firewall or reverse proxy.

Database query metrics are recorded per executed SQL statement. Operation and table labels use bounded values from the application's database schema; raw SQL, query parameters, and credentials are never metric labels. Scheduler result labels are `success` or `error`.

Public joke identifiers are UUID v4 values assigned and persisted by the server. The numeric IDs in the embedded dataset are internal source identifiers and are not accepted by public joke lookup routes. Public joke routes are read-only and do not require authentication. Owner-token management uses Bearer tokens; MCP also accepts the operator token. The API reference does not include operator-only maintenance behavior.

The GraphQL handler validates and executes read-only queries against the published schema, including standard schema introspection. It accepts POST JSON bodies and GET URL parameters (`query`, optional `operationName`, and optional JSON-object `variables`). Queries are limited to 64 KiB, depth 20, and 1,000 selection-name occurrences; exceeding the complexity limit returns a GraphQL error with code `QUERY_COMPLEXITY_EXCEEDED` before resolver execution. A GET without `query` returns `422 Unprocessable Content`, `application/graphql-response+json`, and an `errors` array without `data`. Its browser editor is available at `/server/docs/graphql`; use the editor's default `{ jokesCategories { category count } }` query as a starting point. Successful GraphQL responses, including execution errors, retain their standard `data` and `errors` fields with HTTP `200`; malformed GraphQL requests retain the GraphQL `errors` response and appropriate HTTP error status, while authentication and rate-limit failures use the canonical API error envelope.
