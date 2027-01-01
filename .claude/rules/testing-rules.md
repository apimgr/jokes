# Testing Rules (PART 28, 29, 30)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Claim tests, lint, docs, accessibility, or coverage passed without inspecting the actual command result.
- ❌ Leave documentation navigation, translations, or accessibility checks stale after changes.
- ❌ Run host toolchains when the repository prescribes containerized checks.

## CRITICAL - ALWAYS DO
- ✅ Follow required unit, integration, end-to-end, security, coverage, lint, and quality gates in PART 28.
- ✅ Keep all disposable outputs under the project temp tree; only promote reviewed generated candidates to declared source snapshots.
- ✅ Build MkDocs with strict navigation and keep ReadTheDocs configuration aligned with PART 29.
- ✅ Keep all locale keys synchronized and apply the accessibility requirements in PART 30.
- ✅ Primary session runs wrapped tests/linters and reports exact commands/results.
- ✅ Human-facing timestamps use request-aware locale formatting: UTC for Tor, configured `TZ` (default `America/New_York`) otherwise; requestless formatting always receives an explicit IANA zone.
- ✅ Run tests, Go commands, docs, and lint only through the prescribed container and wrapper workflows.

For complete details, see AI.md PART 28, 29, 30
