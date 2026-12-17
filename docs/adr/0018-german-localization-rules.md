# ADR-0018: German Localization Rules

## Status

Accepted

## Context

English is the source language for the GoModel documentation (`docs/`) and the
admin dashboard (`web/dashboard/messages/en.json`). German translations live in
`docs/de/` and `web/dashboard/messages/de.json`.

The current German translations mix formal (`Sie`) and informal (`du`) forms,
and no shared rules describe how translations should be maintained. This
creates inconsistent tone and makes reviews depend on the reviewer's
preference.

## Decision

### English is the source of truth

- A German page mirrors the structure, content, code samples, links, MDX
  components, and frontmatter of its English source page.
- When an English change makes a German translation stale, update the German
  page in the same pull request.
- Translations must not add, remove, or change technical behavior.

### Prefer neutral phrasing; use `du` for direct address

- Prefer neutral, impersonal phrasing (such as infinitives, passive voice, or
  factual statements without addressing the reader directly) whenever it sounds
  natural and clearer than direct address.
- When direct address reads better or is needed (for example in tutorials,
  step-by-step instructions, or interactive dashboard prompts), use informal,
  gender-neutral `du`: lowercase `du`, `dein`, `dir`, `dich`, and `du`
  imperatives. Lowercase pronouns do not exempt a sentence from German
  sentence capitalization.
- Never use formal `Sie`, `Ihnen`, or `Ihr` to address the reader.
- Do not mechanically replace every `Sie`. Keep formal-looking pronouns and
  verbs when they refer to a third party or system, such as callers, requests,
  shapes, or configurations.
- Apply this rule to German documentation and German dashboard messages. New or
  edited strings follow this rule; existing formal strings are migrated as their
  pages or catalogs are updated. Do not apply these German address rules to other
  locales.
- Review translations against the English source for structural fidelity,
  technical tokens, links and anchors, terminology, and reader address before
  merging.

### Preserve technical content verbatim

- Do not translate code blocks, inline code, commands, API paths, HTTP headers,
  environment variables, configuration keys, model names, provider names, error
  strings, or identifiers.
- Preserve MDX components, tabs, admonitions, images, tables, and frontmatter
  keys.
- Internal links on German pages point to `/de/...` when the German target
  exists. Links to untranslated pages keep their canonical target.
- When translating a heading changes its anchor, update German links that refer
  to that anchor.
- Dashboard message catalogs keep their keys, named inputs, and plural branches
  unchanged. Generated Paraglide files are never edited.

### Prefer natural German

- Translate meaning rather than word order, and keep sentences concise.
- Keep established GoModel technical terms consistent across `docs/de/`
  (for example `Provider`, `Request`, `Endpunkt`, `Gateway`, `Cache`, `Fallback`,
  `Failover`, `Guardrails`, `Streaming`), while keeping the localized UI
  terminology already established in `web/dashboard/messages/de.json` (such as
  `Anbieter`, `Anfragen`, `Nutzung`).
- When referring to a localized dashboard control, use the exact label from
  `web/dashboard/messages/de.json`. Otherwise use the English label as shown.
- Keep relevant English SEO keywords alongside German keywords when they help
  discovery.
- Record recurring terminology decisions in this ADR as they emerge; add a
  glossary only when repeated ambiguity justifies it.

### Changing defaults and locale exceptions

- Change German localization defaults or exceptions by updating this ADR in the
  same pull request as the feature or source-text change.
- Other locales follow their own ADR or best effort. German address rules do
  not apply to them.

## Consequences

- All German documentation pages and dashboard messages follow one consistent
  voice and stay synchronized with their English source.
- Translators and reviewers have explicit rules for links, identifiers,
  terminology, and structural fidelity.
- There is no automated enforcement yet. Add a lint rule only if review finds
  recurring mistakes that cannot be handled by convention.

### Examples

- `Konfigurieren Sie den Endpunkt` → `Konfiguriere den Endpunkt`.
- `Wenn Sie den Model-Override verwenden möchten` → `Wenn du den Model-Override
  nutzen möchtest`.
- `Ihre API-Keys` → `deine API-Keys` for direct address; `API-Keys des Clients`
  for third-party reference.
