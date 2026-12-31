# LiteLLM catalog source

Use `model.NewLiteLLMModelInfoSource` to populate a `model.Catalog` from a
LiteLLM gateway's `GET /model/info`. This is a component API; root facade
discovery still uses models.dev, and `/v1/models` still discovers IDs only.

Pass `LiteLLMModelInfoOptions` with the full endpoint `URL`, `StateDir`, and
`UserAgent`. The URL must use HTTPS (or loopback HTTP), without user information,
query, or fragment. Optional `Token` sends bearer authorization, and optional
`Client` supplies the transport and may further restrict redirects. The source
copies the client and refuses redirects that change scheme or host (including
port), even with a custom client. `Now`, `TTL`, `Timeout`, and `MaxBytes`
control the clock, freshness, total request time, and response size. Zero or
nil selects the [catalog defaults](../limits.md#1-session-budgets-and-timeouts).
See the [runnable constructor example](../../model/catalog_litellm_example_test.go).

The source follows the [normal cache contract](packages.md#32-core-contracts)
and caches only normalized entries. `provider` labels the catalog and selects
its cache file; it does not filter deployments on the gateway. Use separate
state directories or provider names for credentials with different model access.

## Deployment mapping

Each `data[]` row supplies `model_name` as the public model ID, and `model_info`
as the metadata. LiteLLM passes through operator-defined fields under
`model_info`; put SDK-specific fields in `model_info.aharness`:

| Field in `model_info` | Catalog mapping |
|---|---|
| `aharness.dialect`, `aharness.base_url` | Required client-facing dialect and HTTPS inference base URL. Supply the full model resource base for Gemini. The source does not use `litellm_params` or derive a route from the catalog URL. |
| `aharness.name`, `aharness.status` | Optional display name (defaults to the ID) and status (`deprecated` labels but does not disable). |
| `max_input_tokens`, `aharness.context_window` | Input ceiling; the explicit context window wins, otherwise the input ceiling is used as the context budget. Input and output ceilings accept whole numbers and their legacy string forms within the [representation bounds](../limits.md#1-session-budgets-and-timeouts). |
| `max_output_tokens` | Optional advertised completion ceiling. The ambiguous legacy `max_tokens` field is ignored. |
| `supports_function_calling`, `supports_vision`, `supported_modalities` | Tool and image-input capabilities. Only tool support is required. An explicit vision flag wins over the input modality list. |
| `aharness.text_output`, `supported_output_modalities`, `mode` | Text output is required. The explicit flag wins, then presence of `text` in the modality list, then mode `chat` or `responses`. |
| `supports_reasoning`, `reasoning_effort_levels` | Reasoning capability and normalized effort labels. When the list is absent, use explicit `supports_*_reasoning_effort` flags. An advertised effort establishes reasoning support unless `supports_reasoning` is explicitly false. |
| `input_cost_per_token`, `output_cost_per_token`, `cache_read_input_token_cost`, `cache_creation_input_token_cost` | Mapped base rates in USD per token, normalized to micro-USD per million tokens. Missing or invalid base rates, or invalid supplied cache rates, leave the model usable without a price snapshot. Explicit zero is a valid rate. |

Neither upstream connection parameters (including masked credentials) nor raw
deployment IDs are returned or cached. Identical normalized rows for one
public name coalesce. If only prices differ, the model stays selectable without
a price snapshot. Other conflicts leave that model unavailable. Missing required or invalid
eligibility metadata leaves an unavailable reason. Malformed responses and
invalid public IDs return `model.ErrCatalogInvalid` when no cache fallback
applies.
