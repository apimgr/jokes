## Project description

Jokes is a service for readers to browse and retrieve over 5,160 curated jokes across 16 categories. It gives readers a web catalog and gives developers REST, GraphQL, and CLI access. Jokes are single one-liners or two-part setup/punchline pairs.

## Project variables

project_name: jokes
project_org: apimgr
internal_name: jokes
internal_org: apimgr
app_name: Jokes API
tagline: Curated jokes for web, API, and CLI.
resource_label: joke
resource_label_plural: jokes
owner_token: jokes_owner_token_wnggjttn
repo: https://github.com/apimgr/jokes
license: MIT
binary: jokes
client_binary: jokes-cli

## Business logic

### Product scope & non-goals

**In scope:**
- 5,160+ jokes across 16 categories: anime, chucknorris, dadjokes, programming, and others
- Two joke formats: `single` (one-liner) and `twopart` (setup + delivery/punchline)
- Random joke retrieval (any category or filtered by category)
- Category-filtered retrieval
- Joke lookup by ID
- Joke detail pages by ID, with a themed not-found experience for unknown IDs
- Paginated full list and per-category list
- Category listing with joke counts
- Keyword search across all jokes
- Responsive browser experience with dark/light/auto themes and installable offline access to eligible public pages
- Width-aware startup output shows the server's active listener, process identity, available overlay addresses, and a detected public address when no configured host name is available; first-run operator credentials are shown once
- Public server information pages for the service, help, health, privacy, and terms
- Health reports the loaded catalog size as the public aggregate `stats.jokes_total`, alongside request and connection counts
- Registered help and preferences hubs and their configured sub-pages, including token and preference-sync flows
- Optional operational and security capabilities as required by AI.md
- When an enabled specification reset applies to an older install, startup clears its application configuration and data as specified; the operator must configure the new settings again
- Optional connections to external release/feed sources, CAPTCHA and email providers, GeoIP data, and Tor/I2P services
- Remote database deployments keep a local encrypted SQLite mirror that continues serving reads and writes during an outage; local writes replay when the primary returns, and remote values win row conflicts
- CLI client (`jokes-cli`) for shell-pipeline use, including homepage data, random retrieval, search, ID lookup, collection and category listing, counts, and health; an applicable spec-version reset clears its component-owned configuration, profiles, tokens, data, cache, and logs, requiring reconfiguration
- OpenAPI/Swagger documentation and a GraphQL endpoint with a browser query form

**Non-goals:**
- No user accounts, registration, or login of any kind
- No browser-based deployment management panel
- No user-submitted or community jokes (curated dataset only, updated via releases)
- No paid tiers or API-key plans. The operator, anonymous-owner, and service tokens required by AI.md are infrastructure credentials, not paid access tiers or user accounts.
- No content rating or flagging system

### Roles & permissions

There are no user accounts or user roles. Public joke pages and retrieval endpoints are anonymous; system, operator, and credential-only owner-token endpoints follow AI.md.

| Actor | Access |
|-------|--------|
| **Anonymous visitor (browser)** | Full read access to public web pages and joke data |
| **Anonymous API client (curl/CLI)** | Full read access to public joke API endpoints |
| **Anonymous token holder** | Uses an owner token to access owner-scoped features without creating an account or profile |
| **Server operator** | Manages deployment settings and protected maintenance functions; no web management interface |

### Data model & sensitivity

**Joke record** (contains no PII):

| Field | Type | Sensitivity |
|-------|------|-------------|
| `id` | opaque UUID v4 persisted by the server for public lookup and links | Public |
| `source_id` | integer — identifier from the embedded curated dataset; internal only and never returned by a public surface | Internal |
| `categories` | string array — category names | Public |
| `type` | string — `single` or `twopart` | Public |
| `joke` | string — full joke text (single-type only) | Public |
| `setup` | string — setup line (twopart only) | Public |
| `delivery` | string — punchline (twopart only) | Public |

No PII stored or served.

The public content type used by operator GeoIP content restrictions is `joke`;
its canonical ID is the persisted public UUID v4 in the `id` field. A
restriction entry uses `joke:{id}` and applies to that record across public
API, GraphQL, and server-rendered joke surfaces.

### Remote database availability

When configured with a remote primary, the service uses a completed local SQLite mirror during a remote outage, including when startup occurs while the primary is unavailable. Outage writes are stored locally and replayed when connectivity returns. A conflicting remote row is preserved and reported to the operator. Writes pause with a retryable maintenance response during the recovery full sync. If no complete mirror is available, startup remains in maintenance until the remote database returns.

### Trust boundaries & external services

| Boundary | Trust level | Notes |
|----------|-------------|-------|
| Joke dataset | Trusted application data | The project owner states that the curated joke corpus is their own work and is in the public domain. That status is separate from the MIT-licensed application code. |
| Incoming HTTP requests | **Untrusted** | Request data is not trusted as a source of product data or policy |
| External providers and network sources | **Untrusted** | Optional integration availability and failure behavior follow the corresponding AI.md feature requirements. |


### Threat model & abuse cases

**Primary assets:** service availability.

**Attacker/abuser goals:**
- DoS via high-rate requests
- Bulk scraping of the full dataset

**Defenses:**
- Rate limiting on all endpoints
- Configured IP allowlists and permanent blocks, plus excessive-traffic protections that may temporarily block an address and record security events; trusted addresses do not bypass authentication
- Request size limits on all inputs
- Paginated list endpoints limit per-request data volume
- No password-based account or registration flow; token abuse remains covered by AI.md PART 11

### Security decisions & exceptions

- **Public joke data**: joke retrieval endpoints are public and require no authentication. There are no user accounts, password login, or browser-based management panel.
- **Cross-origin access**: Public endpoints can be read by external clients. Credentialed browser access requires an explicitly permitted origin.

### UI components

The browser experience includes the project-specific components below across the catalog, browsing, health, token, contact, and policy pages.

| Name | Block and elements | Variants | States |
|---|---|---|---|
| Joke display | `.joke-display`, `.joke-card`, `.joke-header`, `.joke-header-title`, `.joke-content`, `.joke-text`, `.joke-meta`, `.joke-id`, `.joke-categories`, `.category-badge` | single, two-part | default, long text, categorized |
| Joke list | `.joke-list`, `.category-list` | none | default, empty |
| Landing hero | `.hero`, `.subtitle`, `.tagline`, `.key-points`, `.key-point`, `.key-point-warning`, `.quick-start`, `.quick-start-title` | none | default |
| Feature cards | `.features`, `.features-title`, `.feature-grid`, `.feature-card`, `.feature-card-title`, `.feature-card-description`, `.feature-icon` | none | default |
| Statistics | `.stats-grid`, `.stat-card`, `.stat-number`, `.stat-label` | none | zero, populated |
| Health status | `.health-header`, `.health-address`, `.status-badge` | `.status-ok`, `.status-warning`, `.status-error`, `.status-disabled` | healthy, degraded, failed, disabled |
| Health feature list | `.feature-list`, `.feature-list-item`, `.feature-enabled`, `.feature-disabled` | enabled, disabled | default |
| Token record | `.token-card`, `.token-card-title`, `.token-card-list`, `.token-list`, `.selectable-value`, `.api-token` | primary, linked | masked, revealed, revoked |
| Contact form | `.contact-form`, `.contact-captcha`, `.contact-captcha-fallback`, `.contact-review`, `.contact-review-email`, `.contact-security-pointer`, `.contact-honeypot` | contact, security report | default, validation error, review |
| Privacy content | `.privacy-section`, `.privacy-summary` | none | default, consent required |
| Code and copy | `.code-block`, `.code-block-pre`, `.code-block-code`, `.code-content`, `.copy-btn`, `.copy-value`, `.copyable-url`, `.uuid` | `.copied` | default, copy feedback, success |
| Message and error | `.message`, `.error-page`, `.error-code`, `.loading` | `.success`, `.info`, `.warning`, `.error` | success, loading, not found, unavailable |
| Modal | `.modal`, `.modal-content`, `.modal-header`, `.modal-header-title`, `.modal-body`, `.modal-footer`, `.modal-close`, `.modal-actions` | none | open, closing, focus trapped, backdrop |
| Tooltip | `.tooltip`, `.tooltip-text` | none | hidden, revealed |
| Help install card | `.install-card`, `.install-steps`, `[data-install-action]` | browser-family instructions, supported browser action | static instructions, install action hidden until supported |
| Page heading | `.page-title`, `.page-lead` | none | default |
| Public header | `.logo`, `.site-brand-mark`, `.site-header-link`, `.brand-title`, `.mobile-menu-toggle`, `.icon` | none | desktop, mobile, current theme |
| Public footer | `.footer-content`, `.footer-section`, `.footer-section-title`, `.footer-section-list`, `.footer-section-item`, `.footer-section-link`, `.footer-bottom`, `.footer-last-update` | none | default |
| Offline indicator | `.offline-indicator` | offline, reconnecting | offline, reconnecting |
| Health details | `.info-list` | none | default, empty |
| Shared component size and state hooks | `.btn-sm`, `.btn-lg`, `.btn-xl`, `.input-sm`, `.input-lg`, `.toggle-sm`, `.toggle-lg`, `.tile-sm`, `.tile-lg`, `.tile-xl`, `.badge-sm`, `.badge-lg`, `.form-group--error`, `.form-group--success` | documented in AI.md Component catalog | documented size and state matrix |
| Icon sizing and illustration | `.icon-hero`, `.illustration` | icon size scale, responsive illustration | default |
| Homepage | `.site-main`, `.page-home`, `.homepage-badge`, `.homepage-actions`, `.homepage-stats`, `.stat`, `.stat-value`, `.homepage-section`, `.homepage-commands`, `.homepage-command-lang`, `.homepage-component`, `.search-form`, `.search-form--lead`, `.search-form-row` | lead, actions, statistics, item sections, command sections, functional component | empty optional blocks, narrow viewport, populated |

The component catalog includes Button, Input, Form group, Toggle, Check and radio, Tile, Badge, Alert, Toast, Modal and popover, Table, Navigation, Link, Header and footer, Hub list, Info list, Empty state, Site banner, Icon, Joke display, Joke list, Landing hero, Feature cards, Statistics, Health status, Health feature list, Token record, Contact form, Privacy content, Code and copy, Message and error, Tooltip, Cookie banner, Navigation drawer, Status, Stats and lists, Admin shell, Theme toggle, and Skip link. The gallery presents the shared and project components across both themes and text directions; the PWA install card appears only on the Help page.

The gallery also presents shared interface controls alongside the project-specific components listed above.

### Theme palette

The Jokes interface uses a Dracula-inspired dark palette and a neutral light palette. These project-specific color choices apply across the web, CLI, and TUI.

| Role | Dark | Light |
|---|---|---|
| Background | `#282a36` | `#ffffff` |
| Foreground | `#f8f8f2` | `#1f2328` |
| Primary | `#e0c7ff` | `#0969da` |
| Secondary and success | `#50fa7b` | `#1a7f37` |
| Accent | `#ffb3d9` | `#8250df` |
| Warning | `#ffb86c` | `#7d4e00` |
| Error | `#ffb3b3` | `#d1242f` |
| Error text | `#ffb3b3` | `#a40e26` |
| Success text | `#50fa7b` | `#116329` |
| Warning text | `#ffb86c` | `#7d4e00` |
| Information | `#8be9fd` | `#0969da` |
| Information text | `#8be9fd` | `#0550ae` |
| Text on error fill | `#282a36` | `#ffffff` |
| Surface | `#2b2d3a` | `#ffffff` |
| Alternate surface | `#21222c` | `#f6f8fa` |
| Decorative border | `#959bad` | `#818b98` |
| Strong control border | `#abb3c8` | `#59636e` |
| Muted text | `#b8c0e0` | `#59636e` |

### Homepage

The home page introduces the catalog and gives visitors direct access to the searchable joke collection and API reference. The counts come from the currently loaded collection.

| Field | Value |
|---|---|
| Title | Explore `{project_name}` |
| Description | Browse and search curated jokes across categories. |
| Actions | `browse`: Browse jokes at `/browse` (primary); `api-reference`: API reference at `/server/docs/swagger` |
| Statistics | `total-jokes`: live joke count; `categories`: live category count |
| Sections | None |

### API routes

The project-defined joke and catalog routes are public and read-only. The shared AI.md route contract defines the server, security, health, preferences, and integration routes.

| Method | Path | Auth | GraphQL field | Purpose; request and response |
|---|---|---|---|
| GET | `/api/v1/homepage` | Public | `homepage` | Localized home-page content used by `/`; returns the homepage title, description, actions, live collection statistics, and ordered sections. |
| GET | `/api/autodiscover` | Public | `apiAutodiscover` | Discovers API and verified CLI release metadata for the request's public origin. |
| GET | `/api/v1/jokes/random` | Public | `jokesRandom`, `jokesRandomText` | Optional category, include/exclude, and name-replacement filters; returns one random joke. Supports the plain-text representation. |
| GET | `/api/v1/jokes/random/{count}` | Public | `jokesRandomCount` | Count from 1 to 100 plus optional category, include/exclude, and name-replacement filters; returns that many random jokes. Supports the plain-text representation. |
| GET | `/api/v1/jokes/{id}` | Public | `jokesId` | Opaque UUID v4 joke ID with optional name replacement; returns one joke or not found. Supports the plain-text representation. |
| GET | `/api/v1/jokes/all` | Public | `jokesAll`, `jokesAllText` | Optional search, category, include/exclude, and name-replacement filters plus page and limit; returns a paginated collection. Supports the plain-text representation. |
| GET | `/api/v1/jokes/search` | Public | `jokesSearch`, `jokesSearchText` | Required query plus optional category, page and limit; returns paginated matches. Supports the plain-text representation. |
| GET | `/api/v1/jokes/categories` | Public | `jokesCategories`, `jokesCategoriesText` | Returns category names and joke counts. Supports the plain-text representation. |
| GET | `/api/v1/jokes/categories/{category}` | Public | `jokesCategoriesCategory` | Category plus optional page and limit; returns paginated jokes. Supports the plain-text representation. |
| GET | `/api/v1/jokes/count` | Public | `jokesCount`, `jokesCountText` | Returns the total joke count and per-category counts. Supports the plain-text representation. |


### Page routes

| Path | Method | Page or action | Auth | Purpose | Form fields | Paired API route |
|---|---|---|---|---|---|---|
| `/browse` | GET | Browse catalog | None | Searchable, filterable joke catalog. | N/A | N/A |
| `/search` | GET | Search jokes | None | Joke search results for the supplied query and filters. | N/A | N/A |
| `/random` | GET | Random joke | None | Random joke, optionally filtered by category. | N/A | N/A |
| `/jokes/{id}` | GET | Joke detail | None | Joke detail by opaque UUID v4; an unknown ID returns a themed not-found page. | N/A | N/A |
| `/categories` | GET | Category directory | None | Category directory and joke counts. | N/A | N/A |
| `/categories/{category}` | GET | Category jokes | None | Jokes in one category. | N/A | N/A |
