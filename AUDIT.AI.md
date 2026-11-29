# Project Audit

Started: 2026-11-29
Spec version: AI.md, 54,269 lines

## Issues Found

- [x] PART 1: Gitea and Forgejo release-delete requests lacked the required curl failure flags - fixed.
- [x] PART 3: GitHub CI pinned `staticcheck` to an older Go toolchain - fixed.
- [x] PART 4: launchd identifiers used the wrong `com.*` namespace - fixed across runtime paths, installer, docs, and tests.
- [x] PART 5: Redis URL `tls=` accepted only literal booleans - fixed with the shared boolean parser and regression coverage.
- [x] PART 5: area-file migration, node-only `server.yml` writes, legacy-key migration, secrets, and precedence rules are implemented; generated operator/encryption/webhook secret persistence errors abort config loading before serving, as required by the write-before-serving contract.
- [x] PART 6: debug request logs exposed raw peer addresses; SQL/cache diagnostics and sanitization were incomplete - fixed with bounded logging and regression coverage.
- [x] PART 7: shared client banner, version helper, theme auto handling, and TUI symbol catalogs were missing - implemented; unspecified terminal selectors are tracked only in the shared AI.md issue inbox.
- [x] PART 8: CLI help/output/exit behavior, mode changes, startup order, privileged listener reuse, directory permissions, service identity on Darwin/FreeBSD, and default backup selection had verified gaps - implemented with focused tests and docs.
- [x] PART 9: startup, 30-minute periodic, and post-update cache warming now publishes blocklist data for one hour and GeoIP file metadata for seven days; no database bytes are cached.
- [x] PART 16: both iPhone splash-screen PNGs are present at their required dimensions; manifest screenshots are optional under AI.md.
- [x] PART 13: SSR health HTML ordering and translated frontend plain-text pending-restart state now match the health response order.
- [ ] PART 11: non-CSP browser reports now append privacy-safe security audit events; CSP reports still need their audit event after the AI.md `blocked-uri` versus no-report-URLs conflict is resolved.
- [x] PART 17/30: built-in email subjects and bodies are translated in all supported locale catalogs, and the stale fallback documentation was corrected; regression coverage checks placeholder and rendered translation parity.
- [x] PART 25/28: build outputs, test coverage, and Docker/Incus/E2E runtime artifacts now use project-scoped temporary paths; build and install documentation follows those paths.
- [x] PART 26: test Compose waits for the cache service to become healthy before starting the application.
- [x] PART 15: RFC2136 tests omitted the required one-time unsigned-update warning and credential-environment restoration errors - implemented with regression coverage.
- [x] PART 17: email could be enabled with `no-reply@localhost` when no FQDN was available - fixed with regression coverage.
- [x] PART 20: Grafana dashboard schema and panel types did not meet the required version - fixed with regression coverage and docs.
- [x] PART 19/20: one failed GeoIP source previously stopped all four database updates, and the required Tor metric family was absent; source updates now continue independently and Tor availability/request metrics plus dashboard panels are implemented with regressions. Per-database freshness remains unresolved because the spec defines one shared timestamp while requiring independent health.
- [x] PART 27: CI coverage and image smoke checks did not meet the required covdata/overlay contracts on all providers - fixed in the five provider workflows.
- [ ] PART 2: LICENSE.md does not yet attribute all production Go dependencies; generate and verify the complete inventory with the prescribed scanner.
- [ ] PART 19: GeoIP health uses one shared `.last_updated` timestamp for four database checks; the spec's independent source degradation requirement conflicts with that persistence contract. Await the coordinator's clarification before adding per-source markers.
- [ ] PART 13/18: production scheduler leases have no wired stable node identity; task execution is blocked pending the coordinator's identity decision.
- [ ] PART 16: browsers without Cookie Store API have no offline public HTML variant; fallback semantics are pending the coordinator's decision.
- [ ] PART 31: Tor routing scope for DNS-provider outbound requests is pending the coordinator's decision.
- [ ] PART 32: whether the optional tagged GUI artifact must be shipped is pending the coordinator's decision.
- [ ] Whole repository: complete the requirements-by-requirements comparison of every applicable PART and the FINAL checklist, including all registered server pages, tests, and current docs.

## Sync Required

- [ ] Reconcile README, docs, templates, API schemas, CLI help, and workflow files with every implementation change from the complete audit.
- [ ] Verify local documentation build and hosted ReadTheDocs availability; the configured RTD project has not been registered or built.

## Completed

- Root instruction/spec loaders and the required `.claude/rules/` set were checked against the current AI.md copy.
- Current curl request flags were swept across scripts, docs, tests, and workflows.
- Registered SSR pages are covered by shared page conformance and browser E2E harnesses; detailed cross-PART review remains in progress.
