# 2. Provider and model

Part of the [SDK architecture](../architecture.md) reference; this page is
normative for §2.

aharness supports one provider, `opencode-go`, through three wire dialects:
OpenAI Chat Completions, OpenAI Responses, and native Gemini generateContent.
An unknown provider is a configuration error. The usable model set, display
names, context/input limits, advertised output ceilings, status, dialect, base
URL, reasoning support, and per-model reasoning effort levels are discovered
from the [models.dev](https://models.dev) catalog and normalized in `model`.
Deprecated models are selectable and labeled. Models without tool calls, text
output, a positive context window, or a supported SDK are retained in the
catalog with an `Unavailable` reason and omitted from the usable set. A new
session requires a usable model in `ModelSpec`; there is no hardcoded default model, fallback, routing, or provider matrix.

The harness opens network connections only through the dialect adapters, the
catalog source, the configured SearXNG instance, the builtin `web_fetch`
client, the operator-configured `web_fetch`, `generate_image`, and
`generate_model` endpoints. `web_search` contacts only the operator-configured
base URL; it never fetches a model-supplied URL. `web_fetch` contacts the
model-supplied URL through the builtin client, whose dial-time address guard
refuses private, loopback, link-local, metadata, and other special-purpose
addresses; a non-builtin provider contacts only the operator endpoint and moves
target egress there. `run_command` may use whatever network the host allows.
Provider-specific model shapes stay behind `model.OpenAIChat`,
`model.OpenAIResponses`, and `model.Gemini`; image and 3D model shapes stay in
`tools/generate_image.go` and `tools/generate_model.go`.
The host supplies the provider token when it constructs the adapter. The token
is optional: when set, the adapter sends it as a Bearer token; when unset or
empty, it omits `Authorization`, supporting local no-auth endpoints and
`httptest` servers, while an endpoint that requires auth returns
`provider_error` (401). The token stays in memory, is redacted from logs, and
is excluded from tool environments; v1 does not discover credentials.

## 2.1 Wire format and SDKs

The dialect adapters use plain HTTP against the resolved catalog base URL.
A discovered `opencode-go` base URL must be a safe HTTPS URL: hierarchical,
with a host, and no userinfo, query, or fragment. The documented new-session
OpenAI base is `https://opencode.ai/inference/go/openai/v1`; a Google entry
resolves to its model resource route, for example
`https://opencode.ai/inference/go/google/v1beta/models/gemini-4-argon`. An
explicit `ModelSpec.BaseURL` wins over discovery and may use any valid HTTP(S)
host, including loopback test servers. Existing sessions keep their recorded
base URL.

- **Chat Completions:** `POST <base>/chat/completions`.
- **Responses:** `POST <base>/responses`.
- **Gemini:** `POST <base>:generateContent` and
  `POST <base>:streamGenerateContent?alt=sse`, where `<base>` is the model
  resource URL (`.../models/<model>`).

The dialect comes from the model's AI SDK package (`model.provider.npm`,
falling back to `provider.npm`):

| SDK package | Native protocol | Effective dialect |
|---|---|---|
| `@ai-sdk/openai-compatible` | `chat-completions` | `openai-chat` |
| `@ai-sdk/openai` | `responses` | `openai-responses` |
| `@ai-sdk/anthropic` | `messages` | `openai-chat` (translated) |
| `@ai-sdk/google` | `generate-content` | `gemini` (native) |
| anything else | unknown | unavailable |

Anthropic models still use the OpenAI Chat base URL and adapter: OpenCode
documents that every text model also works through the other APIs, so those
models are translated through Chat. Google models use the native Gemini
adapter against the catalog's model-level Google base plus `/models/<id>`; a
missing or unsafe model-level Google base marks the model unavailable.
Unknown SDKs fail closed: the model is unavailable and an explicit selection
reports the SDK. The native protocol and SDK are retained on the catalog record
for display and diagnostics. If a model misbehaves through a dialect, fix that
adapter or add its native dialect behind the same canonical model; do not
change the loop. The wire dialect is not the internal schema; all adapters map
into the canonical model (Section 2.2).

Do not use an OpenCode SDK at this boundary. The published Go SDKs
(`opencode-sdk-go` and forks) are generated clients for the OpenCode server
REST API; adopting one would move the loop, tools, and session state into
OpenCode, which the architecture rejects. There is no official Go SDK for the
OpenCode Go inference endpoint: its routes are plain HTTP, and the stdlib
adapters are smaller than an SDK mapping layer. An inference SDK would also own
retries, error bodies, and decoding, hiding the `model_retry` events and
redaction the log depends on; available Go clients target an older server API
or carry no license.

Each adapter takes the base URL, provider token, session ID, and host
User-Agent. It sends `Authorization: Bearer <token>`,
`Content-Type: application/json`, `x-opencode-session: <session-id>`, and the
caller-supplied `User-Agent`; there is no default identity, and an empty value
is rejected before the request is built. An empty token omits `Authorization`;
the session header carries the run's UUIDv7 session ID.
The base URL is a constructor argument; for Gemini it is the model resource URL
before the method suffix. The caller resolves it from an explicit
`ModelSpec.BaseURL`, then the catalog entry; the override supports tests and
local endpoints. Production runs use the catalog URL.

All adapters send the full projected input on every call and keep no
server-side conversation state. Responses sets `store: false`, never uses
`previous_response_id`, and asks for `reasoning.encrypted_content` so a
stateless tool round can replay reasoning; servers returning plaintext
reasoning ignore the include field and use the same raw-item replay.
Continuation is adapter-owned in every dialect; canonical messages never carry
raw provider shapes.

## 2.2 Canonical model and dialect adapters

The `model` package defines one internal canonical model. Every provider
dialect is an adapter that maps its wire format into these types; the loop sees
only the canonical model. The canonical model covers what the loop can act on:
system and user text, assistant text, display-only thinking text, tool calls and
results correlated by ID, one optional request-side control (the
provider-neutral thinking effort), image parts on a tool result, a normalized
finish reason, token usage, and normalized errors.

Canonical does not mean lossless. Provider-specific material - encrypted
reasoning items, reasoning identifiers, citations, safety metadata, cache
controls, opaque options, and streaming events - stays in the adapter and is
dropped unless the loop or the dialect's continuation needs it. Thinking text is
the one exception: it maps into the typed display-only
`model.Response.Reasoning` field and is never logged or projected. An adapter
may separately retain its provider's continuation material in memory; that is
adapter state, not a canonical field. Add a typed canonical field only when the
loop consumes it, never a raw provider-shaped field. A lossless union schema
for OpenAI Responses, OpenAI Chat, Anthropic, and Gemini would push optional
provider fields and invalid states into the loop; OpenAI Chat is a dialect,
not a neutral standard, so it is not the canonical model either.

Each adapter owns the wire format, authentication, tool-schema translation, and
the mapping of finish reasons, usage, and errors. It uses
`http.NewRequestWithContext`, closes and caps the response body at 1 MiB, and
never uses `http.DefaultClient`. With no caller client, buffered requests carry
a total client timeout (15 minutes by default, selectable on the adapter) while
streaming requests carry none: headers are bounded by the same value on the
transport (unless the host replaced `http.DefaultTransport`) and the body by
the stream idle timeout (Section 2.3). A caller-supplied client is used exactly
as supplied on both paths and the timeout argument is ignored. A timeout error
names the bound that fired (total or response-header), elapsed time, and - for
a body read - bytes received. Provider error bodies are capped and redacted
before logging.

| Layer | Owns |
|---|---|
| Canonical `model` types | System/text messages, display-only thinking text, tool calls/results, optional request-side thinking effort, normalized finish reason, usage, normalized errors. |
| `model.OpenAIChat` | Chat Completions wire format, nested function schemas, `tool_calls[].id`, `reasoning_content`/`reasoning` thinking text and tool-round continuation, prompt/completion usage. |
| `model.OpenAIResponses` | Responses wire format, flat function tools, `function_call.call_id`, reasoning summaries and raw reasoning-item continuation, input/output usage, `store: false` full replay. |
| `model.Gemini` | Gemini generateContent wire format, `systemInstruction`, ordered parts (`thought`/`thoughtSignature`, `functionCall`, `functionResponse`), `parametersJsonSchema`, prompt/tool-use/candidates/thoughts usage, native-part continuation. |
| Shared `model` HTTP helper | Request execution, auth/session headers, 1 MiB body cap, typed error decoding. |

Image input:

- `model.ImagePart` carries `media_type`, the decoded bytes, and the delivered
  dimensions, and `model.Message.Images` holds at most one entry per tool
  result. Only `image/png` and `image/jpeg` cross this boundary; the SDK
  normalizes anything else. An adapter that is handed another media type returns
  an error instead of forwarding a mislabeled payload.
- A dialect that accepts image parts in a tool result maps them in place; one
  that does not maps the result to text and emits an adjacent `user` message
  with the caption and image. The OpenAI adapters take the second path because
  some gateways silently drop image parts in tool messages; Gemini emits the
  function response, caption, and `inlineData` parts in one `user` content.
- The image bytes are base64 in a `data:` URL (about 1.37 times declared size)
  or Gemini `inlineData`; the 512 KiB delivered cap bounds that.

Image capability follows the model in use, not the construction call:

- `Config.Model.Spec.ImageInput` sets a session's first-run gate;
  `RunOptions.Model` or `engine.RunSpec.ImageInput` replaces it per run.
  Switching to an unknown capability clears the gate so the provider decides.
- A delegated child resolves its own model: `agent.ModelResolution.ImageInput`
  carries that capability, and a child on a different model follows it while a
  child keeping the parent's model keeps the parent's gate.
- Neither path records the capability in the log. It is a run-time property of
  the selected model, like the base URL and limits `run_start` records, and a
  session resumed with no explicit model leaves the gate unknown.

Normalization rules:

- The canonical system prompt is the first message; adapters place it in their
  system slot (`system` message, top-level `system`, or `systemInstruction`).
- Every canonical tool call has a non-empty ID and raw JSON arguments. When a
  dialect omits call IDs (Gemini may), the adapter synthesizes a deterministic
  ID and uses it for the matching result. When a dialect supplies IDs, a
  missing or duplicate wire ID is `protocol_error` and is not repaired.
  Responses correlates with `function_call.call_id`, not the output item `id`.
- Canonical finish reasons are `stop`, `length`, `tool_calls`,
  `content_filter`, and `other`; adapters map dialect-specific stop reasons.
- Canonical usage has input and output totals plus three additive subsets:
  cached input, cache-write input, and reasoning output. Cached and cache-write
  tokens are disjoint subsets of input; reasoning is a subset of output.
  `Total()` remains input+output; `Reported` distinguishes a provider usage
  object (including all-zero) from an absent one; adapters reject subsets that
  exceed totals as `protocol_error`. Chat prefers
  `prompt_tokens_details.cached_tokens` and falls back to
  `prompt_cache_hit_tokens`; both OpenAI dialects map cache-write and reasoning
  details. Gemini maps `toolUsePromptTokenCount` into input,
  `thoughtsTokenCount` into output and reasoning, and
  `cachedContentTokenCount` into cached input. Old v2 logs decode with
  `reported=false` and zero subsets. Every aggregate - run, cumulative,
  subagent, reconstructed state, and delegate details - adds all fields, so
  subsets survive the fold; an aggregate is `reported` when any response was.
- Canonical errors are typed (`HTTPError`, `TransportError`, `ProtocolError`,
  and context overflow); adapters map HTTP statuses and provider error bodies.
- Adapters replay the canonical projection; Responses sets `store: false` and
  never uses `previous_response_id`. Each adapter keeps a bounded,
  adapter-owned copy of its native continuation material and replays it with
  the matching assistant output; it is not a canonical message and is not
  projected from the log. Gemini replays its native `thought`/signed parts in
  provider order before the matching tool call.

**Thinking effort.** The public name is *thinking effort*; the provider and
catalog call the same control *reasoning effort*. `model.Request` carries one
optional provider-neutral field:

```go
type Request struct {
	Model           string
	Messages        []Message
	Tools           []ToolSchema
	MaxOutputTokens int
	ThinkingEffort  string // empty means the provider/model default
}
```

| Canonical | Chat Completions | Responses | Gemini | Empty |
|---|---|---|---|---|
| `ThinkingEffort` | top-level `reasoning_effort` | `reasoning: {"effort": "<value>", "summary": "auto"}` | `generationConfig.thinkingConfig.thinkingLevel` (value unchanged) beside `includeThoughts: true` | Field omitted in the OpenAI dialects; Gemini still sends `includeThoughts: true` with no level. |

- All adapters construct buffered and streaming requests with the same
  `payload` function, so the mapping cannot diverge between paths. Tool-call
  rounds reuse the run configuration, so every model call in a run carries the
  same value.
- The value is sent unchanged; adapters do not rename it between providers,
  do not validate catalog membership, and never synthesize a value from a
  toggle or token-budget control. Resolution and membership checks happen in
  `cmd` before the run (Section 9).
- The catalog supplies the capability: only `reasoning_options` entries whose
  type is `effort` contribute values, trimmed, validated against
  `[a-z][a-z0-9_-]*` and at most 32 bytes, with the reserved clear sentinel
  `default` dropped, duplicates removed, ordered `none`, `minimal`, `low`,
  `medium`, `high`, `xhigh`, `max`, then unknown values lexicographically, and
  capped at 16 values. `reasoning` is retained separately so the host can tell
  a model that reasons without an effort control from one that does not reason.
- Thinking text is display-only. `model.Response.Reasoning` carries the
  provider's thinking: Chat reads `reasoning_content` (DeepSeek-compatible) and
  falls back to `reasoning`; Responses concatenates `reasoning` item summary
  and content text and ignores encrypted content for display; Gemini reads
  `thought` part text. Responses always pairs an explicit effort with
  `"summary": "auto"` so thinking text is displayed in the buffered item and
  the `response.reasoning_summary_text.delta` / `response.reasoning_text.delta`
  stream. Display text is capped at 64 KiB, never counted against the canonical
  response cap, and never written to the log or projected. Usage already counts
  reasoning tokens as output tokens, so no accounting change is needed.
  Adapters also retain native continuation material in a bounded in-memory
  cache (4 MiB per response, 16 MiB per adapter) and replay it before the
  matching assistant output when the loop sends a tool result. Chat replays
  thinking as `reasoning_content`; Responses replays raw `reasoning` output
  items (encrypted content or plaintext `reasoning_text`; a summary alone is
  display-only); Gemini replays native `thought`/signed model parts in provider
  order. The cache is keyed by the canonical assistant message, never logged,
  and lives only as long as the adapter (one run); it is not a reason to add a
  canonical reasoning message shape.
- A provider rejection of a catalog-advertised value (400 or 422) is a typed
  `provider_error`; the harness does not retry or fall back to a default.

Provider responses are decoded with `encoding/json/v2` defaults: duplicate
object names and invalid UTF-8 map to `protocol_error`; unknown members are
ignored for forward compatibility. Tool arguments are stricter: typed decoding
uses `RejectUnknownMembers(true)` (Section 5); do not set it for provider
responses.

v1 has no opaque provider options or per-adapter capability knobs. Catalog
reasoning and effort values are discovery metadata resolved by the host, not
adapter options; add knobs only when a dialect requires them, outside the loop.

v1 ships `model.OpenAIChat`, `model.OpenAIResponses`, and `model.Gemini` over
the `opencode-go` base URL. Anthropic models remain translated through Chat
until a provider needs a native adapter; every adapter maps into the same
canonical model without changing the loop. Share HTTP, retry, and fixture
plumbing; do not share a universal request/response schema beyond the canonical
model.

## 2.3 Streaming

Each adapter optionally implements:

```go
type StreamHandler struct {
	Text      func(string) error // assistant text
	Reasoning func(string) error // thinking text
}

type StreamCompleter interface {
	CompleteStream(ctx context.Context, req Request, stream StreamHandler) (Response, error)
}
```

`CompleteStream` is used when streaming is requested. Batch enables it through
`Start`; `Run` is buffered, and an explicit request not to stream
there is a config error. The agent keeps `Completer` and falls back to `Complete`
when the adapter does not implement streaming. A nil callback discards that
kind. Both callbacks are display-only; the returned canonical `Response` is
authoritative and is the only transcript record. Tool calls are assembled inside
the adapter and are never exposed as deltas.

- Chat Completions sends `stream: true` and
  `stream_options: {"include_usage": true}`. It assembles text, thinking text
  (`reasoning_content` then `reasoning`), tool-call fragments by index, finish
  reason, and usage from the chunks.
- Streaming requests use the same adapter `payload` builder as buffered
  requests, so token and effort mapping is identical on both paths; the only
  additions are stream flags and dialect options.
- Responses consumes `response.output_text.delta`,
  `response.reasoning_summary_text.delta`, `response.reasoning_text.delta`,
  `response.function_call_arguments.delta`, and the terminal
  `response.completed`/`response.incomplete`/`response.failed` events. The
  completed response is authoritative; its reasoning item, when present,
  replaces the accumulated streamed thinking.
- Gemini consumes SSE chunks of `GenerateContentResponse`: `thought` and text
  parts stream display deltas, complete `functionCall` parts assemble tool
  calls, and `finishReason`/`usageMetadata` arrive in the stream. A provider
  error object in a chunk maps to a typed error; usage is required by EOF.
- A 2xx response whose content type is not `text/event-stream` is decoded as a
  normal JSON response, so local compatible servers keep working.
- Final usage is required. A completed stream without usage is a
  `protocol_error`; the harness does not silently undercount tokens.
- Retries happen only before the first display output. After the first text or
  thinking delta, any failure is terminal and is wrapped in `PartialError`
  carrying capped partial text and the emitted byte count; it is never retried,
  because a retry would duplicate the display and could duplicate tool calls.
- Caps: 4 MiB per SSE event, 1 MiB assembled response, 8 MiB total stream,
  64 KiB partial text. The event cap exceeds the response cap for terminal
  events; over-cap, invalid JSON, duplicate names, and invalid UTF-8 are
  `protocol_error` before any tool executes.
- A streaming body has no total timeout on the default client. Silence for
  `DefaultStreamIdleTimeout` (2 minutes, or `WithStreamIdleTimeout`) fails
  with `ErrStreamIdleTimeout` naming the bound and bytes received; progressing
  streams are bounded only by the caller's context, the caps, and the guard.
- Assistant text passes a loop guard before display: an exact cycle over at
  least 4 KiB, or a 1,024-word window at distinct ratio at most 0.20 after
  32 KiB (all-digit tokens never enter the window), aborts with
  `ErrStreamLoop` in a `PartialError`. The agent records class `loop`,
  appends one `loop-hint`, and continues; a second consecutive abort ends
  `protocol_error`. No tool call has executed, so a hinted retry cannot duplicate side effects. Hosts can opt out with `WithStreamLoopGuard(false)`.
- The durable transcript keeps the executed response: the `model_response`
  payload is capped at 1 MiB total canonical content, and the session line cap
  is 4 MiB so JSON escaping and envelope fields fit. A tool result's text stays
  at 64 KiB; an image is a separate channel with its own 512 KiB encoded cap.
  This avoids a mismatch where a large response is executed but its logged
  fields are truncated, which would break resume.
- A failed stream after deltas appends one `error` event with the partial byte
  count and capped partial text; no `model_response` is written and the partial
  text is not projected. An interactive interrupt appends `interrupt` instead.
- No per-delta events are written. The log size and projection behavior stay
  proportional to complete responses.

With `Start`, text and thinking deltas are emitted as they arrive; a response's
final text is not re-emitted if any delta for it was emitted. If the adapter
falls back to non-streaming, the response text is emitted once. With `Run`, the
final assistant text is returned in `Result.FinalText`.

## 2.4 Continuation for a new dialect

Reasoning continuation is an adapter obligation, not a loop or log feature.
When adding a dialect adapter that serves reasoning models, or enabling a
native provider that already has one, the adapter MUST:

- Retain the provider's exact continuation material - thinking text, raw
  reasoning items, signed thinking blocks, or opaque state - never the display
  summary and never a reconstructed string.
- Request the dialect-specific switch that exposes replayable material:
  Responses sets `include: ["reasoning.encrypted_content"]` for `store: false`;
  Anthropic enables thinking and receives signed `thinking` /
  `redacted_thinking` blocks; Gemini sets `generationConfig.thinkingConfig`
  `includeThoughts: true` and returns `thought` parts with `thoughtSignature`.
  Chat needs no request-side switch.
- Key the material with `continuationKey` (assistant content or tool-call IDs)
  and replay it in provider order, immediately before the assistant output it
  explains. Never append it at the end: DeepSeek's Responses API rejects input
  ending with an assistant or reasoning item, and OpenAI expects it before the
  corresponding output.
- Bound the cache (4 MiB per response, 16 MiB per adapter), never log it or add
  it to `model.Message`, and drop it with the adapter (one run). A new run or
  resumed process starts empty.
- Add a two-round test for buffered and streaming paths. The second wire request
  must contain the native material unchanged, in order, and before the matching
  tool call; the first request must carry the dialect's `include`/thinking
  switch. Chat and Responses have template tests in
  `model/*_continuation_test.go`. Add a real-provider smoke before claiming
  support.
- Do not add a raw provider field to the canonical model or session log. A
  provider that needs continuation across runs changes the durable-reasoning
  contract instead of extending the adapter cache.

The native Gemini adapter applies this checklist to its `thought` parts and
`thoughtSignature` replay, requesting `includeThoughts` and replaying cached
native model parts in provider order; its hosted smoke is still pending.
Anthropic models remain translated through the Chat adapter, and the gateway owns the Anthropic
signature round trip; a native Anthropic adapter applies the checklist to its
signed thinking blocks, not to `reasoning_content`.
