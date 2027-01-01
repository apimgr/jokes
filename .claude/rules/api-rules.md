# API Rules (PART 13, 14, 15)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Change public endpoints or response contracts without keeping OpenAPI, GraphQL, docs, and tests synchronized.
- ❌ Return unstructured ad hoc errors or expose internal details in public responses.
- ❌ Skip TLS/ACME validation, renewal, or failure handling required by the spec.

## CRITICAL - ALWAYS DO
- ✅ Keep health/version semantics and API routing/versioning aligned with PART 13–14.
- ✅ Validate API input at the server, use the shared response envelope, and enforce documented auth/rate limits.
- ✅ Implement certificate provisioning and renewal according to PART 15.
- ✅ Preserve route pairing exceptions exactly: browser pages and human-facing APIs share behavior; machine-only and credential-gated operations follow their explicit route-table contracts.
- ✅ Keep well-known routes limited to registered RFC/IANA paths implemented by the project; unknown paths return 404.
- ✅ Preserve health aliases and content negotiation, and keep the canonical error envelope defined in PART 14 across API and frontend responses.

For complete details, see AI.md PART 13, 14, 15
