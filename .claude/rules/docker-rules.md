# Docker Rules (PART 26)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Put Dockerfile or Compose files in the repository root.
- ❌ Replace the prescribed entrypoint/CMD contract or persist secrets in image layers.

## CRITICAL - ALWAYS DO
- ✅ Keep images and Compose files under `docker/`, with correct user, paths, ports, volumes, and health behavior.
- ✅ Keep production and development Compose contracts distinct; production Compose is for human use and test/runtime volumes belong under project temporary storage.
- ✅ Keep dev and test Compose workflows isolated; put runtime artifacts in project-scoped temporary storage.
- ✅ Match the container's required config, overlays, and application behavior.
- ✅ Build `:devel` only through the designated Docker pipeline from `docker/Dockerfile.dev`; the separate devel workflow emits platform release artifacts only.

For complete details, see AI.md PART 26
