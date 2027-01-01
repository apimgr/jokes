# Binary Rules (PART 7, 8, 32)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Enable CGO, change required binary naming/platforms, or omit the required client binary.
- ❌ Let CLI commands, flags, config, or help drift from the actual implementation.
- ❌ Guess TUI interactions not defined by PART 32; surface the precise missing contract.

## CRITICAL - ALWAYS DO
- ✅ Build static binaries with the prescribed platform matrix and release metadata.
- ✅ Embed application assets but keep external databases and other designated datasets out of binaries; detect display capabilities through the shared display package.
- ✅ Keep server and client responsibilities distinct; preserve phone-friendly TUI behavior and accessibility.
- ✅ Read PART 8 for server CLI and PART 32 for the client before making command/interface changes.
- ✅ Use the actual executable name in help/errors; keep the project name in stable internal identifiers and User-Agent values.
- ✅ Route help for value-taking command flags before parsing; preserve the documented distinction between recognized commands and bare search terms.
- ✅ Handle help, version, status, shell, service, maintenance, and update commands before startup. Acquire the instance lock only in the actual server-start phase.

For complete details, see AI.md PART 7, 8, 32
