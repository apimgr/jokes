# Feature Rules (PART 17–22)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Add external cron, incomplete jobs, plaintext backup secrets, or destructive restore behavior.
- ❌ Assume notification, GeoIP, metrics, backup, or update behavior beyond the feature's specified contract.

## CRITICAL - ALWAYS DO
- ✅ Implement email/notifications, scheduler, GeoIP, metrics, backup/restore, and updates using their specified lifecycle and config.
- ✅ Persist SMTP settings at `notify.email.smtp.*` and `notify.email.from.*`; use `user`, nested `tls.mode`, and `from.address` in YAML. API field names may differ.
- ✅ Keep GeoIP always active as a risk signal, source data through the specified updater, and leave country restrictions empty unless an operator configures them.
- ✅ Protect sensitive archives, validate restore inputs, preserve existing data/key material under documented rules, and audit outcomes.
- ✅ Keep scheduled work bounded, observable, retry-safe, and integrated with shutdown.
- ✅ Evaluate `log_rotation` schedules in UTC regardless of scheduler timezone; embed timezone data for other IANA schedules.
- ✅ Metrics bearer tokens are mandatory by default; the explicit unauthenticated setting is permitted only behind a trusted internal firewall.
- ✅ Backup size retention prunes only unprotected archives and preserves all rolling restore bases.
- ✅ Expose Prometheus, Grafana dashboard, and Loki delivery-status monitoring with each service's documented access control.

For complete details, see AI.md PART 17, 18, 19, 20, 21, 22
