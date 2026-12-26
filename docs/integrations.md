# Integrations

## REST

Use the versioned API under `/api/v1/`. Joke retrieval is public and read-only. JSON is the default; supported GET endpoints also accept `.txt` or `Accept: text/plain` for plain text. See [API](api.md).

## GraphQL

Submit read-only queries to `/api/v1/server/graphql` with POST JSON or GET URL parameters. POST accepts `query`, optional `operationName`, and optional `variables` in a JSON object. GET accepts those same values as query parameters, with `variables` encoded as a JSON object string; keep GET for short, non-sensitive queries because URLs may be logged or retained by intermediaries. Both methods validate against the published schema and support standard introspection. The public `health` field mirrors the REST health payload; `features.database.fallback` is present only when the primary database is remote. The versionless alias is `/api/graphql`. The browser editor is at `/server/docs/graphql`.

For example, POST a query:

```bash
curl -q -LSsf -X POST "$JOKES_SERVER_URL/api/v1/server/graphql" \
  -H 'Content-Type: application/json' \
  --data '{"query":"{ jokesCategories { category count } }"}'
```

GET is useful for a simple query:

```bash
curl -q -G -LSsf "$JOKES_SERVER_URL/api/v1/server/graphql" \
  --data-urlencode 'query={ jokesCategories { category count } }'
```

## OpenAPI

The OpenAPI JSON document is available at `/api/v1/server/swagger`; the browser reference is `/server/docs/swagger`.

## Metrics

Metrics endpoints are internal monitoring interfaces. `/server/metrics` and `/server/metrics/prometheus` expose Prometheus text; `/server/metrics/grafana` returns an importable Grafana 12+ dashboard (`schemaVersion: 42`); `/server/metrics/loki` returns read-only delivery status (`enabled`, `state`, `queue_depth`, `last_success_at`, and `last_failure_code`) without log content. The same services are available under `/api/v1/server/metrics/{prometheus,grafana,loki}`, `/api/metrics/{service}`, and the default root aliases `/metrics/{service}`. The Prometheus output includes Tor availability, process, circuit, and hidden-service request metrics. Each service requires its own `Authorization: Bearer <token>` value from `secrets.yml`; query-string tokens are not supported. The only bypass is `server.metrics.auth.allow_unauthenticated: true` on a firewalled internal network. Do not expose these paths through a public reverse proxy. See [configuration](configuration.md) for service and retention settings.

## Tor and I2P

When a Tor binary is installed, the server starts an isolated Tor process and serves the app through its own hidden service backend. The onion hostname appears in health output after Tor is healthy. `server.tor.expose` controls whether autodiscovery publishes the hostname; Tor has no enable or disable switch. With `server.tor.use_network` enabled, app-owned outbound HTTP (including ACME requests, release, GeoIP, vulnerability-feed, configured keyserver/blocklist, configured favicon, CAPTCHA-provider, and configured notification requests) uses Tor. If the Tor transport is unavailable, these requests fail rather than falling back to clearnet. A researcher-provided public-key URL is caller-controlled and remains outside this Tor route. Contact and security-report webhooks are skipped for requests received on the published Tor or I2P address; the submission/report and normal email flow continue.

I2P is controlled by `server.i2p.enabled`; `I2P_ENABLED` seeds that setting only when the server creates its first configuration. It defaults on in application containers and off elsewhere. The server prefers an installed `i2pd` binary and otherwise probes a local SAM bridge. If neither provider responds, it creates no I2P state or backend listener. Health output reports the provider and eepsite state when I2P is enabled.

## MCP

Jokes implements stateless Streamable HTTP MCP at `/api/v1/server/mcp`; `/api/mcp` and `/mcp` are direct aliases. Requests require a valid `Authorization: Bearer <token>` using an existing primary owner, linked owner, or operator token. A linked token is recommended for each MCP client so its access can be revoked independently. Browser cookies are not accepted. Requests use MCP revision `2026-07-28` and carry matching `MCP-Protocol-Version`, `_meta.io.modelcontextprotocol/protocolVersion`, and `Mcp-Method` values. `tools/call` also carries `Mcp-Name` matching the tool name.

The tool catalog is derived from the API route registry and uses each OpenAPI `operationId` as its tool name. It includes public API operations and hides cookie-bound preferences, token management, token checks, and internal routes. Linked tokens can use `read` or `read-write` scope; read-only tokens see only read operations on owner-scoped resources, while primary tokens have global scope. Public joke lookups are read-only; contact submission is a write operation. The server does not expose MCP resources or prompts. See `/server/help/mcp` for client connection examples. `/.well-known/llms.txt` and the generated OpenAPI document use the same route definitions. `/api/autodiscover` provides the API version, public origins, explicitly exposed overlay addresses, and verified CLI releases.

## Other well-known endpoints

- `/.well-known/security.txt` publishes the security report links, policy URL, and an `Encryption` URL while a publishable PGP key is installed.
- `/.well-known/pgp-key.asc` returns the active ASCII-armored report key only when a key file exists and publication is enabled; otherwise it returns 404.
- `/.well-known/llms.txt` publishes machine-readable project and API guidance; `/llms.txt` is an alias. Unknown `/.well-known/*` paths return 404. No WebFinger, OpenID Provider Metadata, native app association, or MTA-STS endpoint is enabled.
- `/robots.txt` publishes the crawler policy and sitemap URL.
- `/sitemap.xml` lists eligible public HTML pages and joke details.
- `/feed.xml` and `/rss.xml` serve empty Atom and RSS feeds because embedded jokes do not carry creation timestamps.
- `/favicon.ico` serves a validated configured icon or the embedded default. `server.branding.logo` accepts an HTTPS URL, image data URI, or an image filename in `{data_dir}/assets/`; the default icon is used when no logo is configured.
- `/branding/assets/{filename}` serves validated local branding images from `{data_dir}/assets/`.

## CORS

The `web.cors` setting controls CORS on every route. Its default `*` allows all origins without credentials; an empty string disables CORS headers. A configured origin list echoes only a matching origin and enables credentials for that origin. Preflight responses include methods registered for the requested route and the explicit headers required by browser clients; an unknown path returns 404 without CORS headers. MCP also validates its `Origin` against the same configured origin policy. CORS is not an authentication mechanism.
