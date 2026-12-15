# PRD template

Copy the sections that apply (see "Adapting the structure" in `SKILL.md`). Keep the numbering so requirements and plans can point at sections.

```markdown
## 1. Summary
Two or three sentences: what changes, for whom, and why now.

## 2. Background / current state
How it works today, with pointers (`path:line`). What is wrong or missing.
A table when behaviour differs across layers or components.

## 3. User stories
- As a <role>, I want <capability>, so that <outcome>.

## 4. Scope
**In:** bullet list.
**Out:** bullet list, each with a reason (or a link to section 15).

## 5. UX & interaction flows
Step-by-step flows, states (empty, loading, error, success), copy, wireframes.
For backend-only work: who calls this and when.

## 6. Functional requirements
- **FR1.** Testable statement: input → behaviour → output/state.
- **FR2.** …
Name the existing pattern each one follows.

## 7. Data model
New/changed tables and columns: type, nullability, default, constraints, indexes.
Migration and backfill. Expand → contract steps for breaking changes.

## 8. API contracts
Per endpoint or RPC: method, path, auth, request, response, errors.
Replace-all or presence-aware updates. Example payloads.

## 9. Events
Name, trigger, payload, audience, ordering and replay.

## 10. Validation & error handling
Rules, limits, error codes and messages, retries, idempotency.

## 11. Edge cases
Empty, duplicate, concurrent writers, deleted in between, limits,
permissions, partial failure, time zones, old clients.

## 12. Telemetry & audit
What is logged, measured or audited, and why.

## 13. Acceptance criteria
- [ ] AC1 (FR1) …
- [ ] AC2 (FR2) …

## 14. Decisions & open questions
- **D1 (RESOLVED <date>):** question → choice.
- **D2 (PROPOSED):** my proposal, awaiting confirmation.
- **Spike:** unverified external behaviour to check before or during the build.

## 15. Out of scope / future
Item, reason, follow-up issue if any.

## 16. Affected files
Pointers for the builder: `path:line` and what changes there.

*Related:* real issue links. Write example keys as `<KEY>` or in inline code.
```

## Extra sections by kind

- **Ideation:** Concepts (A, B, …) with boards · Comparison table · Assumptions (marked as such) · Open questions · Recommendation.
- **Integration / vendor:** Vendor facts (verified, with doc links) · Spike list · State mapping (vendor → ours) · Webhooks and reconciliation · Cutover and rollback.
- **Infra / deploy:** Environments and services · Config and secrets · Persistence and data safety · Rollout order · Verification steps · Rollback.
