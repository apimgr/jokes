# Service Rules (PART 23, 24)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Perform privileged operations without the specified narrow escalation mechanism.
- ❌ Report service success when install/start/stop/status operations failed.

## CRITICAL - ALWAYS DO
- ✅ Keep privilege escalation least-privilege, platform-specific, and explicit.
- ✅ Support required service managers and accurate lifecycle/status behavior on supported operating systems.
- ✅ Keep service support built into the binary; bind ports before dropping privileges and honor system versus user service scope.
- ✅ Preserve safe permissions and clear actionable errors for service operations.
- ✅ Keep system and user service scopes distinct; resolve each lifecycle operation against the exact installed scope.

For complete details, see AI.md PART 23, 24
