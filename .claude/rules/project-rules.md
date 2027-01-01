# Project Rules (PART 2, 3, 4)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Add prohibited root files/directories, credentials, runtime output, or generated build artifacts to source control.
- ❌ Assume provenance or licensing requirements outside the scope specified for `src/data/**`.
- ❌ Change project-variable identity without the required user confirmation.

## CRITICAL - ALWAYS DO
- ✅ Preserve required project structure, canonical names, and singular source package names (including documented exceptions).
- ✅ Use MIT in `LICENSE.md` and attribute third-party licensed works. Owner-supplied `src/data/**` content needs no provenance, license, permission, ownership, or source-key record.
- ✅ Resolve project variables from IDEA.md first, then git remote, then directory path; never derive `project_name` from the repository slug when IDEA.md defines it.
- ✅ Keep runtime config/data/logs in OS-specific directories; use project-scoped temporary directories for execution artifacts.
- ✅ Keep IDEA.md's required product sections and align its business behavior with AI.md.

## Key Locations
- Source: `src/`; Docker: `docker/`; docs: `docs/`; runtime files must not be added to the repository.
- Required root project metadata and provider files are listed in PART 3; verify against the full inventory.
- Optional `.aider/` and `.ai/` team configuration directories are committed only when used; their presence is not a universal project requirement.

For complete details, see AI.md PART 2, 3, 4
