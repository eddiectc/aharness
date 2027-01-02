# aharness testing strategy

- **Date:** 2026-11-18
- **Status:** normative for the aharness SDK
- **Related:** [SDK architecture](architecture.md),
  [Go coding standard](coding-standard.md), [limits](limits.md)
- **Agent entry point:** [AGENTS.md](../AGENTS.md)

The SDK is tested at four layers: unit, integration, fuzz, and manual smoke.
Every automated layer is deterministic: no real network, no `time.Sleep`-based
waiting, no dependence on the host terminal, and no shared state outside
`t.TempDir` and `testing/synctest`. Test design rules - fixtures, assertions,
concurrency, and suite speed - are in [coding standard §7](coding-standard.md#7-testing).
The first-party coding agent, acode, tests its CLI/TUI surfaces separately
against this SDK.

## 1. Unit tests

Unit tests live beside the package they exercise and use fakes or `t.TempDir`.
The package boundaries are the test seams; do not add production interfaces
only for tests.

### `agent`

- Runner lifecycle: new/resume/fork, run start and finish, turn counting,
  cumulative usage, stop reasons, interrupt/cancel, steering at turn
  boundaries, and exactly one paired result per tool call.
- Projection: canonical message order, system prompt, tool schemas, grant
  narrowing, custom-tool verification, context estimate, deterministic
  compaction, and retention of the initial task and recent turns.
- Display events: order for streamed, buffered, tool, retry, subagent, and
  interrupt paths; display failures and child serialization; no thinking text
  in durable events.
- History and state: replay of every v2 event, unpaired calls, unknown
  events/fields, torn/older logs, stop-status reconstruction, and cost folding.
- Prompt and agent definitions: versioned prompt inventory, environment block,
  definition parsing and precedence, overrides, and replayability of old
  prompt/toolset versions.
- Retry policy: 429/5xx/transport retries, `Retry-After`, pre-delta retries,
  opt-in post-delta abandonment, context overflow, and repeated-failure hints
  and stops.
- Delegation: child grants, depth one, read-only concurrent fan-out,
  `ConcurrencySafe`, child budgets/accounting, display ordering, and
  parent/child session metadata.
- Child observation: one sink per child with the child's own event order and
  session identity, the streaming gate and its buffered fallback, sibling
  isolation when a sink fails or panics, no registration for a task that never
  starts, and cross-child concurrency under `-race`.

### `engine`

- `Open` in new/resume/fork modes: workspace canonicalization, inheritance,
  prompt/tool-contract validation, fork overrides, `session_start` recording,
  history copy, and lock behavior.
- `Host`: per-run registry/spawner/runner construction, execution grants,
  todo seeding, work-directory reset, `State`, `Close`, lock-free
  inspection/listing, and per-run child-observation wiring (a `RunSpec` hook
  wins over the construction hook).

### `model`

- Canonical mapping and normalization for Chat Completions, Responses, Gemini,
  and Anthropic Messages: messages, tool calls, finish reasons, usage subsets,
  reasoning text, and typed errors.
- Buffered and SSE paths share one payload function; test both with fake HTTP
  servers. Cover malformed JSON, duplicate names, invalid UTF-8, oversized
  bodies/events, missing usage, truncated streams, and provider errors.
- Continuation: Chat reasoning replay, Responses raw reasoning items, Gemini
  native `thought`/signature parts, Anthropic signed `thinking` blocks, bounded
  caches, and adapter isolation per session.
- Catalog: models.dev decode/normalize, eligibility, dialect mapping, cache
  versioning, TTL/conditional GET, stale fallback, refresh, URL policy, and
  warnings.
- User-Agent values are required, sent verbatim, and never defaulted; a missing
  value is a construction error or an `unavailable` tool result.

### `tools`

- Registry validation, grant enforcement, argument decoding, result shape, and
  panic pairing.
- Workspace policy: `os.Root`, `filepath.IsLocal`, `.git` rejection, symlink
  rejection for edits, lexical `ToolRequest.Path`, and outside-workspace
  errors.
- `read_file`, `edit_file`, `search`, and `run_command`: offsets/limits,
  binary/large files, exact-byte replacement, atomic writes, RE2/glob/case
  handling, timeout/process-group kill, output caps and spill files.
  Command rewriter tests cover validation order, fallback, and the shared
  deadline while exercising the same execution path.
- `read_image`, `generate_image`, and `generate_model`: image sniffing/caps,
  GLB container validation, the OpenAI-compatible generations and edits
  requests, the 3D generation JSON/multipart request, output path containment,
  provider errors and timeouts, key redaction, and viewing a generated file
  with `read_image` in the same registry.
- `web_search`: URL validation, SearXNG JSON, dedupe, snippet sanitization,
  timeouts, and absent-configuration results.
- `web_fetch`: URL/address guard tables, redirects, content types, charset
  handling, extraction, paging, caps, and Crawl4AI provider mapping.
- `todo` and `delegate`: argument rules, restoration, versioned task caps and
  concurrency, report caps, hostile text marking, and child definitions.

### `session`

- Create/open/resume/fork, mode and version validation, `flock` behavior,
  torn-line repair, sequence validation, append/sync/close, and event
  canonicalization.
- Corrupt, truncated, v0, and unknown-schema logs fail closed.

### Root facade

- Construction validation, DTO copying, run/start behavior, event iteration
  and backpressure, result/error identity, custom tools, authorization, state,
  session inspection/listing, and model/catalog helpers.
- Transcripts: the root, child, and fork read through one projection, a live
  writer without the session lock, a torn final line, not-found and invalid-ID
  identity, `Agent.Transcript` agreeing with the package reader, and a
  reflection guard that `TranscriptItem` still mirrors `agent.HistoryItem`.
- `testdata/external` builds a separate module against the public facade.

## 2. Integration tests

Integration tests use real stores, real registries, and `httptest` fake
providers. No test contacts models.dev or a real provider.

- New/resume/fork round trips: session log contents, prompt/tool inheritance,
  contract override, work-directory cleanup, and resume after an unpaired call.
- Fake Chat, Responses, Gemini, and Anthropic servers with streaming and
  buffered responses, tool calls, retries, provider errors, and usage
  accounting.
- Custom tools and authorization: denial results, session/agent identity,
  `ToolRequest.Path`, and resume schema matching.
- Delegation: parent and child logs, grants, concurrent read-only fan-out,
  child steering, budgets, and folded usage/cost.
- Child observation through the facade: events stamped with the child session,
  incremental child text with a streaming model, and a merged multi-child view
  whose sinks run concurrently under `-race`.
- Web tools: fake SearXNG and Crawl4AI endpoints; search and fetch result
  pairing; no network beyond `httptest`.
- Image and 3D model generation: fake provider endpoints, generated-file
  read-back through `read_image` in the same session, GLB validation and
  saved-byte equality, and the default grant staying unchanged when no provider
  is configured.
- Catalog: fake models.dev server with ETag/TTL/refresh/stale behavior.
- Cancellation: context deadlines and `Interrupt`/`Cancel` kill the whole
  process group and leave a valid terminal log.

## 3. Fuzzing

Fuzz targets cover the trust boundaries. Run each target for a bounded time in
CI or before a risky change; add seeds for every regression.

- `model`: SSE decoder, Chat stream, Responses stream, Gemini stream, Anthropic
  stream, catalog decoder.
- `session`: v2 JSONL reader and torn-line repair.
- `agent`: history reconstruction and agent-definition parsing.
- `tools`: HTML extraction, URL/address policy, the `generate_image` and
  `generate_model` provider response decoders, and GLB validation.

Fuzz targets must not panic, must keep output valid UTF-8, and must respect the
documented caps.

## 4. Manual smoke

Automated tests use fakes. Before a release that changes the loop, adapters,
tools, or session schema, run the relevant smoke against the hosted
`opencode-go` endpoint and a small temporary repository:

- New session, multi-turn tool use, interrupt/continue, resume, fork.
- All dialects and a reasoning-capable model.
- `web_search` against a local SearXNG and `web_fetch` against a public page and
  a configured Crawl4AI endpoint.
- Delegation with a read-only child and a sequential child.
- Catalog list/refresh and cache behavior with and without network.

Record the exact pending checks when credentials or services are unavailable.
Do not describe an unrun smoke as verified. TUI, CLI, `-ui-json`, terminal
safety, and image smokes belong to acode's testing strategy.
