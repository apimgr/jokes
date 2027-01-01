# Backend Rules (PART 9, 10, 11, 31)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Log secrets or store plaintext passwords/tokens; use the specified encryption/hash scheme for each credential type.
- ❌ Skip server-side validation, authorization, rate limits, or audit/security events.
- ❌ Add a database engine or schema path that bypasses the prescribed SQLite/libSQL behavior.

## CRITICAL - ALWAYS DO
- ✅ Use typed errors and the specified cache behavior; keep DB access behind the store layer.
- ✅ Apply secure headers, token handling, privacy controls, and structured logging from PART 11.
- ✅ Keep public surfaces safe for unauthenticated global access; never expose true secrets or user-correlated data, and preserve coordinated security-report disclosure and audit-log integrity.
- ✅ Implement Tor auto-detection and I2P defaults/opt-in according to PART 31.
- ✅ Keep generated secrets in `app_secrets`; keep non-secret persistent lifecycle state such as owner-cookie migration deadlines in `server_state`.
- ✅ Keep the specification migration list, runner, and fixture test empty; remove data conversions, backfills, legacy schema/path handling, and table rebuild code.
- ✅ Restrict security-report details to the owner authorization contract, preserve report integrity, and send only allowlisted structured audit fields through the output sanitizer.

For complete details, see AI.md PART 9, 10, 11, 31
