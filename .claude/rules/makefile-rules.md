# Makefile Rules (PART 25)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Use Makefile targets from CI/CD workflows.
- ❌ Build or test Go directly on the host when the project requires containerized execution.

## CRITICAL - ALWAYS DO
- ✅ Keep Makefile targets for local development, build, test, lint, docs, and clean workflows as PART 25 defines.
- ✅ Keep exactly the six specified targets (`build`, `test`, `release`, `docker`, `clean`, `help`); CI runs tools directly and never calls Make targets.
- ✅ Set required environment variables explicitly and keep outputs in the prescribed ignored directories.
- ✅ Keep target names, commands, and docs synchronized.
- ✅ Apply configured coverage floors by package scope and keep release output freshness without deleting unrelated files.

For complete details, see AI.md PART 25
