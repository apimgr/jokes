# CI/CD Rules (PART 27)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Call Makefile targets from CI, use unpinned third-party actions, or expose write credentials to untrusted PRs.
- ❌ Skip required providers, security jobs, artifact checks, or failure-blocking behavior.
- ❌ Build or publish Docker images for documentation-only changes; never publish `:devel` from the standalone rolling-binary workflow.

## CRITICAL - ALWAYS DO
- ✅ Keep GitHub, Gitea, Forgejo, GitLab, and Jenkins pipelines aligned with build/test/release behavior.
- ✅ Apply least privilege, full-SHA pinning, secret-scan, vulnerability-scan, and workflow-policy gates.
- ✅ Produce required checksums, SBOM, provenance/attestation, and release metadata.
- ✅ Keep documentation-only event filters and image-scan artifact dependencies consistent across provider workflows; run full-history secret scans on schedule.
- ✅ Keep all five provider workflows aligned; GitHub-only `docs.yml` builds documentation, while only `docker.yml` builds or publishes container images.

For complete details, see AI.md PART 27
