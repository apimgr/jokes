# Configuration Rules (PART 5, 6, 12)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Parse booleans with `strconv.ParseBool`; use the shared `config.ParseBool` behavior.
- ❌ Put credentials in ordinary config or expose runtime/admin config APIs.
- ❌ Silently accept invalid security/privacy settings when the spec requires normalization or rejection.

## CRITICAL - ALWAYS DO
- ✅ Keep operator configuration file-only, split by the prescribed config/secrets files, and hot-reload supported changes.
- ✅ Keep only current canonical settings and names; no legacy-key migration or compatibility aliases. Apply the SPEC-gated reset/version contract before normal startup.
- ✅ Apply documented defaults, validation, environment overrides, and precedence consistently.
- ✅ Normalize configured identifiers and resource paths with their separate validation contracts; reject traversal and keep middleware ordering before auth and routing.
- ✅ Follow the exact server configuration schema and privacy/consent behavior in PART 12.
- ✅ Persist owner-cookie legacy-name migration start/deadline in non-secret `server_state`; never extend its window on restart or config reload.
- ✅ Keep auto-update policy in the canonical update configuration area; the maintenance drop-in must contain only its assigned sections.

For complete details, see AI.md PART 5, 6, 12
