# 2. Provider and model

Part of the [SDK architecture](../architecture.md) reference; this page is
normative for §2.

aharness supports one provider, `opencode-go`, through four wire dialects:
OpenAI Chat Completions, OpenAI Responses, native Gemini generateContent, and
native Anthropic Messages. An unknown provider is a configuration error. The
usable model set, display names, context/input limits, advertised output
ceilings, status, dialect, base URL, reasoning support, and per-model reasoning
effort levels are discovered from the [models.dev](https://models.dev) catalog
and normalized in `model`. Deprecated models are selectable and labeled.
Models without tool calls, text output, a positive context window, or a
supported SDK are retained in the catalog with an `Unavailable` reason and
omitted from the usable set. A new session requires a usable model in
`ModelSpec`; there is no hardcoded default model, fallback, routing, or
provider matrix.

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
`model.OpenAIResponses`, `model.Gemini`, and `model.Anthropic`; image and 3D
model shapes stay in `tools/generate_image.go` and `tools/generate_model.go`.
The host supplies the optional provider token: when set, the adapter sends it
as a Bearer token; when unset or empty, it omits `Authorization`, supporting
local no-auth endpoints and `httptest` servers, while an endpoint that requires
auth returns `provider_error` (401). The token stays in memory, redacted from
logs, and excluded from tool environments; v1 does not discover credentials.

## 2.1 Wire format and SDKs

The dialect adapters use plain HTTP against the resolved catalog base URL,
which must be a safe HTTPS URL: hierarchical, with a host, and no userinfo,
query, or fragment. The documented new-session OpenAI base is
`https://opencode.ai/inference/go/openai/v1`; a Google entry resolves to
`<model-level base>/models/<id>` and an Anthropic entry to its model-level
Anthropic base such as `https://opencode.ai/inference/go/anthropic/v1`. An
explicit `ModelSpec.BaseURL` wins over discovery and may use any valid HTTP(S)
host, including loopback test servers; sessions keep their recorded base URL.

- **Chat Completions:** `POST <base>/chat/completions`.
- **Responses:** `POST <base>/responses`.
- **Gemini:** `POST <base>:generateContent` and
  `POST <base>:streamGenerateContent?alt=sse`, where `<base>` is the model
  resource URL (`.../models/<model>`).
- **Anthropic:** `POST <base>/messages`; required `max_tokens` defaults to 8192
  when the canonical request carries no output budget.

The dialect comes from the model's AI SDK package (`model.provider.npm`,
falling back to `provider.npm`):

| SDK package | Native protocol | Effective dialect |
|---|---|---|
| `@ai-sdk/openai-compatible` | `chat-completions` | `openai-chat` |
| `@ai-sdk/openai` | `responses` | `openai-responses` |
| `@ai-sdk/anthropic` | `messages` | `anthropic` (native) |
| `@ai-sdk/google` | `generate-content` | `gemini` (native) |
| anything else | unknown | unavailable |

Anthropic models use the native Anthropic adapter against the catalog's
model-level Anthropic base; a provider whose own SDK is `@ai-sdk/anthropic` may
set it at provider level, and otherwise a missing base marks the model
unavailable. Google models use the native Gemini adapter against the catalog's
model-level Google base plus `/models/<id>`; a missing model-level Google base
marks the model unavailable. Unknown SDKs fail closed: the model is
unavailable and an explicit selection reports the SDK. The native protocol and
SDK are retained on the catalog record for display and diagnostics. If a model
misbehaves through a dialect, fix that adapter or add its native dialect behind
the same canonical model; do not change the loop. The wire dialect is not the
internal schema; all adapters map into the canonical model (Section 2.2).

Do not use an OpenCode SDK at this boundary: the published Go SDKs are
generated clients for the OpenCode server REST API, and adopting one would
move the loop, tools, and session state into OpenCode. There is no official
Go SDK for the inference endpoint, and an inference SDK would hide the retry,
error-body, and redaction behavior the log depends on.

Each adapter takes the base URL, provider token, session ID, and host
User-Agent. It sends `Authorization: Bearer <token>`,
`Content-Type: application/json`, `x-opencode-session: <session-id>`, and the
caller-supplied `User-Agent`; there is no default identity; an empty value is
rejected before the request is built. An empty token omits `Authorization`.
Anthropic also sends `x-api-key: <token>` when set,
`anthropic-version: 2023-06-01`, and the run's session ID in top-level
`metadata.user_id`, which unorouter's default Claude channel-affinity rule uses
to pin a session to an upstream lane. Both OpenAI adapters send the run's
UUIDv7 session ID in `x-opencode-session` and, when non-empty, as top-level
`prompt_cache_key` on buffered and streaming requests; an empty session ID
omits the key. A delegated child sends its own session ID in both. The base URL
is a constructor argument; Gemini adds the method suffix to its model URL. The
caller resolves it from `ModelSpec.BaseURL` or the catalog entry; overrides
serve tests and local endpoints; production uses the catalog URL.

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
dropped unless the loop or the dialect's continuation needs it. Thinking text
maps into the typed display-only `model.Response.Reasoning` field and is never
logged or projected; an adapter may separately retain provider continuation
material in memory. Add a typed canonical field only when the loop consumes it,
never a raw provider-shaped field; OpenAI Chat is a dialect, not the canonical
model either.

Each adapter owns the wire format, authentication, tool-schema translation, and
the mapping of finish reasons, usage, and errors. It uses
`http.NewRequestWithContext`, closes and caps the response body at 1 MiB, and
never uses `http.DefaultClient`. With no caller client, buffered requests carry
a total client timeout (15 minutes by default, selectable on the adapter) while
streaming requests carry none: headers are bounded by the same value on the
transport (unless the host replaced `http.DefaultTransport`) and the body by
the stream idle timeout (Section 2.3). A supplied client overrides both defaults.
With an Anthropic token, both paths reject redirects that change the scheme,
host, or effective port. Timeout errors name the bound, elapsed time, and
bytes received; provider error bodies are capped and redacted before logging.

| Layer | Owns |
|---|---|
| Canonical `model` types | System/text messages, display-only thinking text, tool calls/results, optional request-side thinking effort, normalized finish reason, usage, normalized errors. |
| `model.OpenAIChat` | Chat Completions wire format, nested function schemas, `tool_calls[].id`, `reasoning_content`/`reasoning` thinking text and tool-round continuation, prompt/completion usage. |
| `model.OpenAIResponses` | Responses wire format, flat function tools, `function_call.call_id`, reasoning summaries and raw reasoning-item continuation, input/output usage, `store: false` full replay. |
| `model.Gemini` | Gemini generateContent wire format, `systemInstruction`, ordered parts (`thought`/`thoughtSignature`, `functionCall`, `functionResponse`), `parametersJsonSchema`, prompt/tool-use/candidates/thoughts usage, native-part continuation. |
| `model.Anthropic` | Anthropic Messages wire format, top-level `system`, block messages (`thinking`/`redacted_thinking`, `text`, `tool_use`, `tool_result`), `input_schema` tools with `tool_choice: auto`, `max_tokens`, `output_config.effort` with adaptive thinking, cache-aware usage, signed-thinking continuation. |
| Shared `model` HTTP helper | Request execution, auth/session/dialect headers, 1 MiB body cap, typed error decoding. |

Image input:

- `model.ImagePart` carries `media_type`, the decoded bytes, and the delivered
  dimensions, and `model.Message.Images` holds at most one entry per tool
  result. Only `image/png` and `image/jpeg` cross this boundary; the SDK
  normalizes anything else. An adapter that is handed another media type returns
  an error instead of forwarding a mislabeled payload.
- A dialect that accepts image parts in a tool result maps them in place; one
  that does not maps the result to text and emits an adjacent `user` message
  with the caption and image. Anthropic places the caption and image blocks in
  `tool_result.content`. The OpenAI adapters take the adjacent-message path
  because some gateways silently drop image parts in tool messages; Gemini
  emits the function response, caption, and `inlineData` parts in one `user`
  content.
- The image bytes are base64 in a `data:` URL (about 1.37 times declared size)
  or Gemini `inlineData`; the 512 KiB delivered cap bounds that.

Image capability follows the model in use, not the construction call:
`Config.Model.Spec.ImageInput` sets a session's first-run gate and
`RunOptions.Model` or `engine.RunSpec.ImageInput` replaces it per run; an
unknown capability clears the gate so the provider decides. A delegated child
resolves its own model: `agent.ModelResolution.ImageInput` follows a child on a
different model while a child keeping the parent's model keeps the parent's
gate. Neither path records the capability in the log; a resumed session with no
explicit model leaves the gate unknown.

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
  `cachedContentTokenCount` into cached input. Anthropic's `input_tokens`
  excludes cache reads and writes, so the adapter adds `cache_read_input_tokens`
  and `cache_creation_input_tokens` into the input total, maps them to the
  cached and cache-write subsets, and maps
  `output_tokens_details.thinking_tokens` to reasoning. Old v2 logs decode with
  `reported=false` and zero subsets. Every aggregate - run, cumulative,
  subagent, reconstructed state, and delegate details - adds all fields, so
  subsets survive the fold; an aggregate is `reported` when any response was.
- Canonical errors are typed (`HTTPError`, `TransportError`, `ProtocolError`,
  and context overflow); adapters map HTTP statuses and provider error bodies.
- Adapters replay the canonical projection; Responses sets `store: false` and
  never uses `previous_response_id`. Each adapter keeps a bounded,
  adapter-owned copy of its native continuation material and replays it with
  the matching assistant output; it is not a canonical message and is not
  projected from the log. Gemini replays its native `thought`/signed parts and
  Anthropic replays raw signed `thinking`/`redacted_thinking` blocks in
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

| Canonical | Chat Completions | Responses | Gemini | Anthropic | Empty |
|---|---|---|---|---|---|
| `ThinkingEffort` | top-level `reasoning_effort` | `reasoning: {"effort": "<value>", "summary": "auto"}` | `generationConfig.thinkingConfig.thinkingLevel` (value unchanged) beside `includeThoughts: true` | `output_config.effort` (value unchanged) beside `thinking: {"type": "adaptive"}` | Field omitted in the OpenAI dialects and Anthropic; Gemini still sends `includeThoughts: true` with no level. |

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
  `thought` part text; Anthropic reads `thinking` block text. Responses always
  pairs an explicit effort with `"summary": "auto"` so thinking text is
  displayed in the buffered item and the `response.reasoning_summary_text.delta`
  / `response.reasoning_text.delta` stream. Display text is capped at 64 KiB,
  never counted against the canonical response cap, and never written to the
  log or projected. Usage already counts reasoning tokens as output tokens, so
  no accounting change is needed. Adapters also retain native continuation
  material in a bounded in-memory cache (4 MiB per response, 16 MiB per
  adapter) and replay it before the matching assistant output when the loop
  sends a tool result. Chat replays thinking as `reasoning_content`; Responses
  replays raw `reasoning` output items (encrypted content or plaintext
  `reasoning_text`; a summary alone is display-only); Gemini replays native
  `thought`/signed model parts in provider order; Anthropic replays raw signed
  `thinking`/`redacted_thinking` blocks and drops unsigned thinking from
  replay. The cache is keyed by the canonical assistant message, never logged,
  and lives only as long as the adapter (one run); it is not a reason to add a
  canonical reasoning message shape.
- A provider rejection of a catalog-advertised value (400 or 422) is a typed
  `provider_error`; the harness does not retry or fall back to a default.

Provider responses are decoded with `encoding/json/v2` defaults: duplicate
object names and invalid UTF-8 map to `protocol_error`; unknown members are
ignored for forward compatibility. Tool arguments are stricter: typed decoding
uses `RejectUnknownMembers(true)` (Section 5); do not set it for provider
responses. v1 has no opaque provider options or per-adapter capability knobs;
catalog reasoning and effort values are discovery metadata resolved by the
host, not adapter options; add knobs only when a dialect requires them,
outside the loop.

v1 ships `model.OpenAIChat`, `model.OpenAIResponses`, `model.Gemini`, and
`model.Anthropic`; every adapter maps into the same canonical model without
changing the loop. Share HTTP, retry, and fixture plumbing; do not share a
universal request/response schema beyond the canonical model.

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

`Start` uses `CompleteStream`, falling back to `Complete` when unavailable;
`Run` is buffered. An explicit request not to stream is a config error.
Callbacks are optional and display-only; the returned `Response` is authoritative.
All four adapters measure `FirstTokenLatency` from issuing the HTTP request to
its first nonempty text, thinking, or tool arguments, streamed or decoded whole.
Tool-argument deltas are never displayed, and empty placeholders do not count.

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
  parts stream display deltas, and whole `functionCall` parts count as argument
  deltas for timing. `finishReason`/`usageMetadata` arrive in the stream. A
  provider error object maps to a typed error; usage is required by EOF.
- Anthropic consumes `message_start`, `content_block_start`/`delta`/`stop`,
  `message_delta`, `message_stop`, `ping`, and `error`. An opening empty tool
  input counts only if no argument deltas replace it. Text, thinking, and signature
  deltas assemble blocks; cumulative usage merges by field. `message_stop`
  and usage are required; an error event maps to a typed error.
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
  32 KiB (all-digit tokens never enter the window), aborts with `ErrStreamLoop`
  in a `PartialError`. The agent records class `loop`, appends one `loop-hint`,
  and continues; a second consecutive abort ends `protocol_error`. No tool call
  has executed, so a hinted retry cannot duplicate side effects. Hosts can opt
  out with `WithStreamLoopGuard(false)`.
- The durable transcript keeps the executed response: the `model_response`
  payload is capped at 1 MiB total canonical content, and the session line cap
  is 4 MiB so JSON escaping fits. A tool result's text stays at 64 KiB and an
  image is a separate channel with its own 512 KiB encoded cap, so an executed
  response is not logged truncated and resume stays consistent.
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
  summary or a reconstructed string.
- Request the dialect switch that exposes replayable material: Responses sets
  `include: ["reasoning.encrypted_content"]` for `store: false`; Anthropic
  enables thinking and receives signed `thinking`/`redacted_thinking` blocks;
  Gemini sets `includeThoughts: true` and returns `thought` parts with
  `thoughtSignature`; Chat needs no switch.
- Key the material with `continuationKey` and replay it in provider order
  immediately before the assistant output it explains: DeepSeek's Responses API
  rejects trailing assistant or reasoning items, and OpenAI expects it first.
- Bound the cache (4 MiB per response, 16 MiB per adapter), never log it or add
  it to `model.Message`, and drop it with the adapter (one run). A new run or
  resumed process starts empty.
- Add a two-round test for buffered and streaming paths: the second request must
  contain the native material unchanged, in order, and before the matching tool
  call; the first request must carry the dialect's `include`/thinking switch.
  Chat, Responses, Gemini, and Anthropic have template tests in
  `model/*_continuation_test.go`. Add a real-provider smoke before claiming
  support.
- Do not add a raw provider field to the canonical model or session log; a
  provider needing continuation across runs changes the durable-reasoning
  contract instead of extending the adapter cache.

The native Gemini and Anthropic adapters apply this checklist to their
`thought`/`thoughtSignature` parts and signed `thinking` blocks; smokes are pending.
