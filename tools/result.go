// Package tools implements the validated tool registry, workspace
// containment policy, the built-in workspace/web tools, and the per-run todo
// list.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/eddiectc/aharness/model"
)

// Version is the current toolset/prompt version. toolset-v6 raises the
// delegate task cap to eight; v0 through v5 stay replayable.
const Version = "toolset-v6"

// Code is a stable, model-visible tool result code.
type Code string

const (
	CodeOK               Code = "ok"
	CodeInvalidArgs      Code = "invalid_args"
	CodeUnknownTool      Code = "unknown_tool"
	CodeNotFound         Code = "not_found"
	CodeAmbiguous        Code = "ambiguous"
	CodeOutsideWorkspace Code = "outside_workspace"
	CodeGitProtected     Code = "git_protected"
	CodeBinaryFile       Code = "binary_file"
	CodeTooLarge         Code = "too_large"
	// CodeInvalidImage reports a file that is not a decodable image, or an image
	// whose header is corrupt. It is distinct from binary_file so the model can
	// tell "read_file rejects non-UTF-8" from "this is not a usable image".
	CodeInvalidImage Code = "invalid_image"
	// CodeInvalidModel reports provider bytes that are not a valid self-contained
	// GLB 2.0 model.
	CodeInvalidModel Code = "invalid_model"
	CodeTimeout      Code = "timeout"
	CodeCanceled     Code = "canceled"
	CodePanic        Code = "panic"
	CodeSpawnFailed  Code = "spawn_failed"
	CodeUnavailable  Code = "unavailable"
	CodeHTTPError    Code = "http_error"
	CodeFetchFailed  Code = "fetch_failed"
	// CodeBlockedAddress rejects a URL or redirect that resolves to a
	// non-global unicast or special-purpose address.
	CodeBlockedAddress Code = "blocked_address"
	// CodeUnsupportedContentType rejects a non-text media type or an
	// unsupported content encoding.
	CodeUnsupportedContentType Code = "unsupported_content_type"
	// CodeContentUnavailable reports a 2xx response with no usable text, such
	// as a bot challenge, JavaScript shell, or empty extraction.
	CodeContentUnavailable Code = "content_unavailable"
	// CodeSubagentLimit reports that at least one delegated child stopped at
	// its own budget, so its report is partial.
	CodeSubagentLimit Code = "subagent_limit"
	// CodeDetailsTooLarge reports a structured details payload that exceeded
	// its documented cap.
	CodeDetailsTooLarge Code = "details_too_large"
	CodeInternal        Code = "internal"
	// CodePermissionDenied reports a host policy denial from Authorize. The
	// tool did not run; the model sees an actionable, non-retryable result.
	CodePermissionDenied Code = "permission_denied"
	// CodeToolError reports a custom tool that returned an error without a
	// more specific code.
	CodeToolError Code = "tool_error"
)

// Custom-tool recording caps. They bound session_start.custom_tools and the
// public ToolsConfig surface.
const (
	MaxCustomTools           = 32
	MaxCustomToolDescription = 2 << 10
	MaxCustomToolParams      = 32 << 10
	MaxCustomToolBytes       = 64 << 10
	MaxToolNameBytes         = 64
)

// Result is the canonical tool result exchanged with the model and logged in
// the transcript.
type Result struct {
	OK         bool            `json:"ok"`
	Code       Code            `json:"code"`
	Output     string          `json:"output,omitempty"`
	Error      string          `json:"error,omitempty"`
	ExitCode   *int            `json:"exit_code,omitempty"`
	TimedOut   bool            `json:"timed_out,omitempty"`
	Truncated  bool            `json:"truncated,omitempty"`
	DurationMS int64           `json:"duration_ms,omitempty"`
	Details    json.RawMessage `json:"details,omitempty"`
	// Images carries image attachments for the model. The built-in read_image
	// and a caller tool registered through the facade populate it, at most one
	// entry per result; Output remains the human-readable summary so a host that
	// does not render images still shows something useful.
	Images []Image `json:"-"`
}

// Image is one normalized image attachment returned by a tool. Data is the
// encoded bytes in MediaType, which is one of model.MediaTypePNG or
// model.MediaTypeJPEG. SHA256 is the hex digest of Data, recorded so a session
// log can be checked for a truncated or substituted image.
type Image struct {
	MediaType string
	Data      []byte
	Width     int
	Height    int
	SHA256    string
}

// Success returns a successful result with output.
func Success(output string) Result { return Result{OK: true, Code: CodeOK, Output: output} }

// Failure returns a failed result with a stable code and short message.
func Failure(code Code, message string) Result {
	return Result{OK: false, Code: code, Error: message}
}

// Sentinel errors let the dispatcher map tool-internal failures to stable
// codes.
var (
	ErrOutsideWorkspace = errors.New("path outside workspace")
	ErrGitProtected     = errors.New("git directory is protected")
	ErrEditAmbiguous    = errors.New("edit matches more than once")
	ErrEditNotFound     = errors.New("edit target not found")
	ErrBinaryFile       = errors.New("binary or non-utf8 file")
	ErrTooLarge         = errors.New("file too large")
	ErrInvalidImage     = errors.New("invalid or unsupported image")
	ErrNoImageSupport   = errors.New("the configured model does not accept image input")
)

// CommandRewriter is a trusted host optimizer, not an authorization hook.
// Available checks readiness before construction. Rewrite receives the original
// command and its validated absolute cwd. It must honor ctx and must not execute
// the command. A returned error or invalid replacement falls back to the
// original command if ctx is still live. The registry recovers Rewrite panics;
// constructors do not recover Available panics.
type CommandRewriter interface {
	Available(ctx context.Context) error
	Rewrite(ctx context.Context, command, cwd string) (CommandRewrite, error)
}

// CommandRewrite proposes a replacement for the shell command. Set Rewritten
// to false to leave the command unchanged; Command is then ignored.
type CommandRewrite struct {
	Command   string
	Rewritten bool
}

// Options configures harness-owned tool resources. TmpDir is the per-run
// TMPDIR the run_command child receives; WorkDir is the per-run work directory
// used to spill oversized command output, and an empty WorkDir disables
// spilling. SearXNGURL is the validated base URL for web_search; an empty value
// keeps the tool registered but returns an actionable unavailable result.
// UserAgent identifies the host on outbound web and provider requests, for
// example "acode/1.2.0". It is required for web_search, web_fetch,
// generate_image, and generate_model; a missing value makes those tools return
// an unavailable result.
//
// WebTimeout bounds one web_fetch request, covering connect, redirects, and
// body reads; zero selects WebTimeoutDefault. WebFetchProvider selects the
// compiled-in adapter (WebFetchProviderBuiltin or WebFetchProviderCrawl4AI)
// once; an empty value selects builtin. WebFetchURL is the Crawl4AI endpoint and
// WebFetchKey its bearer token, which is never logged. WebFetchUserAgent
// overrides UserAgent for web_fetch only. WebClient is a test seam that routes
// fixture requests; production leaves it nil, and constructors build a
// dedicated client with the address guard. WebAllowLoopback is the matching
// test-only seam: it relaxes the address guard so httptest servers are
// reachable. It is not a flag, environment variable, or config key, and
// production wiring never sets it.
//
// WebAllowedOrigins is the operator-owned counterpart of that seam: exact
// scheme://host:port origins that may resolve to loopback, private, or shared
// address space. Use ParseWebAllowedOrigins to normalize and
// ValidateWebFetchAllowedOrigins to check the provider. Metadata, link-local,
// unspecified, multicast, documentation, benchmarking, reserved, IPv4-mapped,
// and NAT64-wrapped addresses stay blocked even for an allowed origin, and the
// values must come from host configuration, never from model input or fetched
// content. The builtin provider enforces the list on every hop; the Crawl4AI
// provider rejects it.
//
// ImageInput reports whether the configured model accepts image input. Nil
// means unknown, which is the resume/fork default: the tool runs and lets the
// provider decide. An explicit false makes read_image return unavailable
// without reading the file.
//
// ImageGenerationURL, ImageGenerationKey, ImageGenerationModel, and
// ImageGenerationTimeout configure the OpenAI-compatible generate_image
// provider. ImageGenerationURL is the base URL and ImageGenerationModel is
// required together; an all-empty set leaves the tool unconfigured and it
// returns unavailable, while an incomplete or invalid set fails closed the
// same way. ImageGenerationKey is the optional bearer token, kept in memory
// and never logged. ImageGenerationTimeout bounds one provider request,
// covering connect, headers, and body reads; zero selects
// ImageTimeoutDefault and a larger value is clamped to ImageTimeoutMax.
//
// ModelGenerationURL, ModelGenerationKey, ModelGenerationModel, and
// ModelGenerationTimeout configure the generate_model provider. The endpoint
// and model are required together; an all-empty set leaves the tool
// unconfigured and it returns unavailable, while an incomplete or invalid set
// fails closed the same way. ModelGenerationKey is the optional bearer token,
// kept in memory and never logged. ModelGenerationTimeout bounds one provider
// request, covering connect, headers, and body reads; zero selects
// ModelGenerationTimeoutDefault and a larger value is clamped to
// ModelGenerationTimeoutMax.
//
// Spawning runs delegated `delegate` tasks. A nil value keeps the tool
// registered and returns an actionable unavailable result.
type Options struct {
	TmpDir                 string
	WorkDir                string
	SearXNGURL             string
	UserAgent              string
	WebFetchUserAgent      string
	SearchTimeout          time.Duration
	WebTimeout             time.Duration
	WebFetchProvider       string
	WebFetchURL            string
	WebFetchKey            string
	WebAllowedOrigins      []string
	WebClient              *http.Client
	WebAllowLoopback       bool
	ImageInput             *bool
	ImageGenerationURL     string
	ImageGenerationKey     string
	ImageGenerationModel   string
	ImageGenerationTimeout time.Duration
	ModelGenerationURL     string
	ModelGenerationKey     string
	ModelGenerationModel   string
	ModelGenerationTimeout time.Duration
	Spawning               Spawning
	// MaxTaskBytes bounds one delegated task in bytes. 0 selects the default
	// of 16 KiB (maxSubagentTaskBytes); a positive value replaces it. A
	// negative value is a configuration error at facade/engine construction;
	// a directly constructed Registry treats it as 0.
	MaxTaskBytes int
	// CommandRewriter optionally rewrites commands before execution. Nil leaves
	// run_command unchanged. This option is not recorded or enforced on resume
	// or fork. engine.Open and NewRegistryChecked check Available; NewRegistry
	// assumes the host has already checked readiness.
	CommandRewriter CommandRewriter
}

// Schema returns the canonical declaration for one tool.
func schema(name, description string, parameters string) model.ToolSchema {
	return model.ToolSchema{Name: name, Description: description, Parameters: json.RawMessage(parameters)}
}
