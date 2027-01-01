# Frontend Rules (PART 16)

> Source baseline: AI.md 0.0.202701010244. This summary is not exhaustive; read the referenced PART before changing its subject.


⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- ❌ Client-side rendering/routing, required JavaScript for core use, or business logic in JavaScript.
- ❌ Inline CSS/JS, placeholder pages, broken long strings, or generic content sourced outside IDEA.md/config.
- ❌ Mark up user-controlled content as trusted HTML.

## CRITICAL - ALWAYS DO
- ✅ Render pages with Go templates; ensure core functionality works without JavaScript.
- ✅ For undefined visual details, follow the closest specified pattern and existing project pages; do not invent product behavior or data.
- ✅ Use mobile-first layouts, WCAG 2.1 AA, minimum 44×44px touch targets, shared page shell, and registered routes.
- ✅ Escape untrusted content, use specified privacy/terms/contact sourcing, and keep all links/routes functional.
- ✅ Use scroll-boxes for copyable onion/I2P strings and wrapping rules for other long tokens/addresses.
- ✅ Derive accent colors to meet contrast in dark and light themes; runtime CSS is linked as a generated external stylesheet and omitted when no runtime setting requires it.
- ✅ Preserve exact overlay identity and explicit route authorization on security-report pages; user preference cookies follow the specified CSRF and migration behavior.

For complete details, see AI.md PART 16
