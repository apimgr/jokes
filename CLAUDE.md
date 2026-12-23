# Project SPEC

Project: jokes
Role: Efficient loader for AI.md

⚠️ **THIS FILE IS AUTO-LOADED EVERY CONVERSATION. FOLLOW IT EXACTLY.** ⚠️

## Purpose

- This file is a short loader for the most important project rules.
- `AI.md` is the complete implementation source of truth and is read-only.
- `IDEA.md` records product behavior; where it conflicts with `AI.md`, align IDEA.md to AI.md.
- Read the relevant AI.md PART before changing code, configuration, docs, or infrastructure.

## Asking Questions

- Continue implied work without asking for permission to proceed.
- Never guess material behavior; check AI.md, IDEA.md, code, and repository state first.
- Surface unresolved product or safety questions to the coordinating apimgr session.
- Preserve user changes and keep project edits inside this repository.

## Before Any Code Change

1. Read the applicable AI.md PART.
2. Confirm the change follows the spec and the final compliance checklist.
3. Search for existing code, constants, components, and configuration before adding new ones.
4. Inventory the topic's names, synonyms, files, values, limits, and rules across the project; read every hit, classify it as change or keep, update all required references, then search again and account for each remaining hit.
5. Read each file before editing it; leave no stubs, TODOs, or commented-out code.

## Binary Terminology

- `jokes` is the server binary.
- `jokes-cli` is the required companion client.

## Project Variables

- `project_name`: jokes
- `project_org`: apimgr
- `internal_name`: jokes
- `internal_org`: apimgr
- `app_name`: Jokes API
- `binary`: jokes
- `client_binary`: jokes-cli

## Never

- Never modify `AI.md`, use CGO, run external cron, store plaintext secrets, or add client-side rendering.
- Never guess product behavior, add forbidden root files, or place runtime/build output in source control.
- Never run Go tools on the host; use the project container workflow.
- Never claim validation without running and checking its output.

## Always

- Keep server-side processing authoritative and every public page usable without JavaScript.
- Meet PART 16 page-shell, mobile, and accessibility requirements for every registered server page.
- Keep README, docs, IDEA.md, OpenAPI, GraphQL, and CLI help aligned with behavior.
- Keep settings file-based and hot-reloadable as specified; use the built-in scheduler.
- Follow all applicable AI.md PARTs, FINAL checklist, TODO rules, test/lint gates, and commit rules.
- Prepare `.git/COMMIT_MESS` with every changed file and commit/push through `gitcommit` only.

## File Locations

- Config: `{config_dir}/server.yml`
- Data: `{data_dir}/`
- Logs: `{log_dir}/`
- Source: `src/`
- Docker: `docker/`

## Where to Find Details

- AI behavior and critical restrictions: `.claude/rules/ai-rules.md` (PART 0–1)
- Project structure and paths: `.claude/rules/project-rules.md` (PART 2–4)
- Frontend and server pages: `.claude/rules/frontend-rules.md` (PART 16)
- Testing, documentation, and localization: `.claude/rules/testing-rules.md` (PART 28–30)
- Full implementation specification: `AI.md` (source of truth)

## Progress

Do not put progress or date-specific state in this loader or AI.md. Track AI-owned implementation work in `TODO.AI.md` or `PLAN.AI.md`.
