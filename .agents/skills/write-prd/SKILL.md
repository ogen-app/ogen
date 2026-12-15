---
name: write-prd
description: Write a product requirements document (PRD) for an issue or idea. It grounds every claim in the real code and prior work, gets the decisions that change the spec from the user, writes the PRD into the tracker issue, splits it into per-repo issues, and hands off to development with a PR plan. Use when the user asks for a PRD, spec, requirements, "requirements_available", a feature write-up, an ideation page or concept boards, or asks to turn an issue or idea into something a developer can build.
tools: Read, Edit, Write, Glob, Grep, Bash, Agent, AskUserQuestion, WebFetch, WebSearch
---

# Write PRD Skill

A PRD is the contract between the person who decides and the person (or agent) who builds. A good one lets someone with no context build the feature without asking a question, and lets a reviewer check the result against a list. This skill describes the process; `template.md` next to it has the section skeleton.

Four rules matter more than anything else:

1. **Ground it in reality.** Every statement about the current system comes from code, data or docs you actually read, with `path:line` pointers. Never write a spec against guesses.
2. **The user decides scope.** You recommend; the user chooses. Never drop, cut or swap scope on your own, and never treat your own proposal as decided.
3. **One source of truth.** The PRD lives in the tracker issue's description. Decisions, changes and deviations go back into it, not into chat or a side document.
4. **The PRD is not the code.** During PRD work, "rename X", "add a field" or "use prefix Y" means change the PRD. Touch code only when the user explicitly asks for it.

## Phase 0: Intake

- Read the whole issue: description, comments, attachments, images, parent, sub-issues, relations. Comments often hold the real ask.
- Classify the work. It decides which sections apply (see "Adapting the structure"):
  - **Feature (backend/API)**: data model, contract, behaviour.
  - **Feature (UI)**: screens, states, interaction; consumes an API contract.
  - **Ideation**: several concepts to compare before anything is specified.
  - **Integration / vendor change**: an external API, migration or replacement.
  - **Infra / deploy**: configuration, environments, rollout; usually no app code.
- Name the repos and services it touches. Each one usually becomes its own issue later.

## Phase 1: Ground it

Do the research before asking questions, so the questions are informed and few.

- **Explore the code.** Fan out read-only agents for broad sweeps; read the key files yourself. Find:
  - the current data model (tables, columns, types, constraints, nullability);
  - the existing flows the feature touches, end to end;
  - the closest existing feature: the pattern to copy, not reinvent;
  - every reader and writer of anything you plan to change;
  - what already happens "for free" (jobs, triggers, invalidations, caches) so you don't specify it twice.
- **Read prior art.** Finished sibling issues, their PRs, and the PRDs that worked. Mirror their patterns and naming.
- **Read external docs** for any vendor or API involved. Note what the docs say versus what you have verified.
- **Keep two lists while you research:**
  - *Verified facts*, each with a pointer (`path:line`, query, doc URL).
  - *Unverified assumptions*. These become a **spike list** in the PRD, not requirements.
- If the work spans several layers, write down the current behaviour per layer in a table (e.g. "how each flow handles X today"). Inconsistencies found here are often the real requirements.

## Phase 2: Ideate (only when there is a real choice)

When the shape of the solution is open (UX, data model or architecture), show options before writing requirements.

- Build an ideation page or canvas: one board for the concept and open questions, then one board per screen or step. Each concept is labelled (A, B, …) and shown side by side.
- Mockups use the product's **real** design tokens, fonts, icons and existing components, read from the UI code. Before drawing a screen, check for already approved designs; an approved board beats what the code shows today.
- Put your assumptions on the board in their own frame, marked as assumptions.
- **The user picks the concept.** If they ask to polish one you didn't recommend, that is their choice: ticket that one. Before filing issues, ask which concept ships if there is any doubt, and check each issue's mockup is the one last approved.
- Keep the boards in sync with later decisions before embedding them in issues. Stale boards are a source of wrong builds.

## Phase 3: Clarify

- Ask only about decisions that **change the spec**: scope, behaviour visible to users, data model, irreversible choices, cost. Settle conventions and defaults yourself and state them.
- Use structured questions with concrete options; put previews (payload shapes, mockups, tables) in the options when they help. Put your recommended option first and say why.
- Batch the questions: one round, up to four, after the research.
- Record the outcome in the PRD:
  - answered → mark the item **(RESOLVED)**, with the date and the choice;
  - your proposal the user hasn't confirmed → mark it **PROPOSED**, and list it under open questions;
  - a consequence of an answer (e.g. "no replies" removes a status) → apply it and tell the user you did.
- Never turn an open question into a requirement without asking.

## Phase 4: Write the PRD

Write it into the issue description, using `template.md`.

**Scope**
- Prefer the smallest scope that fits the existing data model. Offer bigger options; don't assume them.
- Everything mentioned in the issue is either in scope or listed under *Out of scope / future* with a reason. Nothing disappears silently.

**Requirements**
- Number them (FR1, FR2, …) so plans, PRs and tests can reference them.
- Each requirement is testable: inputs, outputs, states and errors, not intentions. "Returns 409 with `code: locked` when the post is submitted", not "handles locked posts".
- Specify contracts exactly: endpoints, methods, request and response bodies with types, nullability, defaults, error codes, events and their payloads. For updates, say whether fields are replace-all or presence-aware.
- Cover edge cases as a list: empty, missing, duplicate, concurrent, deleted-in-between, limits, permissions, partial failure, retries, time zones.
- Name the existing pattern each part follows.
- Additive and backward-compatible by default. For a breaking change, describe the expand → migrate → contract steps and the rollback.

**Acceptance criteria**
- A checklist a reviewer can tick against the finished build, mapped to the requirements. Include the user-visible contract, not only internals.

**Pointers**
- *Affected files* lists where the work goes, with `path:line`. It is a pointer for the builder, not a design.
- Cross-reference related issues at the end. Write example or placeholder issue keys as inline code or `<KEY>`, because trackers auto-link bare keys to real, unrelated issues.

**Style**
- Plain, short sentences. Concrete nouns. Tables for mappings and comparisons. Diagrams only when they show a real mechanism.
- Write for a builder with no context: no "as discussed", no chat references.

## Phase 5: Split and file

- **One issue per repo or service.** Typical split: API/backend issue, UI issue, infra/rollout issue, and an issue per extra service.
- Relations:
  - the UI issue is a **sub-issue** of the API issue it consumes and is **blocked by** it, unless the user asks for a different hierarchy;
  - an umbrella issue holds the ideation and parents the rest when the work spans many issues;
  - rollout or infra issues are blocked by the issues they deploy.
- Each issue carries its own PRD slice: the UI issue embeds the approved mockups and references the API contract instead of copying it.
- Apply the "PRD ready" label convention and an estimate when you are confident. Keep existing labels.
- Before creating an issue, search for an existing one to avoid duplicates.

## Phase 6: Hand off to development

- Post the dev plan as a **comment** on the issue, not in the description:
  - PRs in order, each with its requirements (FR numbers), files and tests;
  - PRs sized to be reviewable but not tiny: two or three related slices each, roughly 10–20 files;
  - cross-repo order (contracts → producers → consumers → UI → rollout);
  - feature flags, migrations, backfills and rollback.
- If the plan departs from the PRD, list every departure in a callout at the top of the comment and ask the user to confirm. Amend the PRD when development starts so the description stays the truth.
- Before a PR is opened, check every PRD item against the diff. Anything not built is asked about first or listed under "Not in this PR" with a follow-up issue.

## Adapting the structure

Start from the full template and drop what doesn't apply; never leave an empty heading.

| Kind | Drop | Add |
|---|---|---|
| Backend / API | UX flows (keep a short "who calls this") | Data model and migration, API contract, events |
| UI | API contract (reference it), data model | Screens and states, wireframes, empty/loading/error states, copy, flags |
| Ideation | Functional requirements, acceptance | Concepts A/B/…, comparison table, assumptions, open questions |
| Integration / vendor | — | Vendor facts (verified vs not), spike list, mapping of vendor states to ours, cutover |
| Infra / deploy | API contract, events | Environments and services, config and secrets, persistence and data safety, rollout and verification steps |

## Iterating on a PRD

- The user's changes go into the PRD; reread it after each change so sections stay consistent (contract, edge cases, acceptance, affected files).
- When an answer has consequences elsewhere in the PRD, apply them and say so.
- When the request sounds like a code change during PRD work, put it in the PRD and confirm before touching code.

## Quality checklist

Before telling the user the PRD is ready:

- [ ] Every claim about the current system has a pointer, and nothing is guessed.
- [ ] Every item from the issue and its comments is in scope or explicitly out of scope.
- [ ] Every decision is RESOLVED (by the user) or PROPOSED (listed as open). None is silently assumed.
- [ ] Requirements are numbered and testable; contracts include types, nullability, defaults and errors.
- [ ] Edge cases cover concurrency, deletion, limits, permissions and partial failure.
- [ ] Acceptance criteria map to the requirements.
- [ ] Unverified external behaviour sits in a spike list, not in the requirements.
- [ ] The issue split, relations, labels and estimate are set; example keys aren't auto-linked.
- [ ] Mockups embedded in issues match the last approved concept.
