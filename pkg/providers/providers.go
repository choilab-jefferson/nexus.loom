package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
)

// DefaultMaxOutputTokens is the per-response output cap used when neither the
// task spec, --max-output-tokens nor LOOM_MAX_OUTPUT_TOKENS sets one.
const DefaultMaxOutputTokens = 8192

// OllamaNumCtx is the Ollama context size (num_ctx) and, when no output cap is configured, also
// the num_predict default: thinking tokens count toward num_predict, so the generic default would
// starve a thinking model of its answer, while an unbounded generation could run forever.
const OllamaNumCtx = 32768

// StopReason represents the canonical Loom v0.1 Invariant I1 stop reason kinds.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopError     StopReason = "error"
	StopUnknown   StopReason = "unknown"
)

// StopPaused is Anthropic pause_turn: the model yielded mid-turn; not a completion.
const StopPaused StopReason = "paused"

// RawStopKind maps a vendor raw stop string to a canonical kind without
// considering tool calls. Anthropic: refusal, pause_turn,
// model_context_window_exceeded. Gemini: MAX_TOKENS, MALFORMED_FUNCTION_CALL,
// RECITATION, OTHER, BLOCKLIST, PROHIBITED_CONTENT, SPII.
func RawStopKind(raw string) StopReason {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stop", "end_turn", "eos", "stop_sequence", "completed", "finish":
		return StopEndTurn
	case "tool_calls", "tool_use", "function_call":
		return StopToolUse
	case "length", "max_tokens", "model_length", "model_context_window_exceeded":
		return StopMaxTokens
	case "pause_turn":
		return StopPaused
	case "error", "content_filter", "safety", "refusal",
		"malformed_function_call", "recitation", "other", "blocklist",
		"prohibited_content", "spii":
		return StopError
	default:
		return StopUnknown
	}
}

// IsTruncatedOrAborted reports whether a raw stop string means the response
// must not be acted on (tool calls in it may be partial or unsafe).
func IsTruncatedOrAborted(raw string) bool {
	switch RawStopKind(raw) {
	case StopMaxTokens, StopError, StopPaused:
		return true
	}
	return false
}

// NormalizeStopReason enforces Invariant I1: if len(toolCalls) > 0, StopToolUse wins
// regardless of the provider's raw stop string.
func NormalizeStopReason(raw string, toolCalls []compact.ToolCall) StopReason {
	if len(toolCalls) > 0 {
		return StopToolUse
	}
	return RawStopKind(raw)
}

// geminiStopReason is NormalizeStopReason for the Gemini generateContent family (gemini, google-agent-platform):
// Gemma MaaS on Agent Platform omits finishReason, so a text answer with none is a normal end (end_turn) instead of
// an unknown stop. An empty answer with no finishReason stays unknown (retried once by the engine).
func geminiStopReason(raw string, toolCalls []compact.ToolCall, content string) StopReason {
	if raw == "" && len(toolCalls) == 0 && strings.TrimSpace(content) != "" {
		return StopEndTurn
	}
	return NormalizeStopReason(raw, toolCalls)
}

// Response is the normalized model response returned by a Provider.
type Response struct {
	Content         string             `json:"content"`
	ToolCalls       []compact.ToolCall `json:"tool_calls,omitempty"`
	StopReason      StopReason         `json:"stop_reason"`
	RawStopReason   string             `json:"raw_stop_reason"`
	PromptTokens    int                `json:"prompt_tokens"`
	PromptEvalCount int                `json:"prompt_eval_count"`
	OutputTokens    int                `json:"output_tokens"`
	// Cache tokens (0 when the provider does not report them). Anthropic reports
	// them separately from PromptTokens; OpenAI/Gemini cached tokens are a subset
	// of PromptTokens.
	CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
	CacheReadTokens     int `json:"cache_read_tokens,omitempty"`
	// ReasoningTokens is the provider-reported reasoning subset of OutputTokens
	// (OpenAI usage.completion_tokens_details.reasoning_tokens, Gemini
	// usageMetadata.thoughtsTokenCount). It is recorded on its own and is NEVER
	// added on top of OutputTokens by the engine. OpenAI already counts it inside
	// completion_tokens; Gemini does not, so the Gemini provider folds it into
	// OutputTokens itself. Anthropic reports no separate figure (thinking is
	// billed and counted as output_tokens).
	ReasoningTokens int    `json:"reasoning_tokens,omitempty"`
	Model           string `json:"model"`
	Provider        string `json:"provider"`
	// Reasoning is the thinking text returned next to the content (OpenAI-compatible local
	// servers: reasoning_content or reasoning). The engine keeps it on the assistant message.
	Reasoning string `json:"reasoning,omitempty"`
}

// Provider is the single-turn model inference interface for Loom v0.1.
type Provider interface {
	Chat(ctx context.Context, prefix compact.PrefixHeader, msgs []compact.Message, maxTokens int) (Response, error)
}

// ResolveAPIKey checks every candidate in os.Getenv() (in the order given: put
// standard names first, NEXUS_* aliases after), then the file given with
// --token-file, if any. No file is read otherwise.
func ResolveAPIKey(envAndStoreKeys ...string) string {
	return policy.ResolveAPIKey(envAndStoreKeys...)
}

var (
	reGoogleKey = regexp.MustCompile(`AIza[0-9A-Za-z_\-]{20,}`)
	reSkKey     = regexp.MustCompile(`sk-[0-9A-Za-z_\-]{20,}`)
)

// RedactSecret scrubs secret (if non-empty) and common API key patterns from error strings.
func RedactSecret(msg, secret string) string {
	if secret != "" && len(secret) >= 6 {
		msg = strings.ReplaceAll(msg, secret, "<REDACTED>")
	}
	msg = reGoogleKey.ReplaceAllString(msg, "<REDACTED>")
	msg = reSkKey.ReplaceAllString(msg, "<REDACTED>")
	return msg
}

// IsLocalEndpoint verifies that rawURL resolves to a loopback or RFC1918 private host for PHI mode.
func IsLocalEndpoint(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}

// Resilience knobs (vars so tests can shrink them).
var (
	maxResponseBytes int64 = 32 << 20
	maxRetries             = 3
	retryBaseDelay         = 500 * time.Millisecond
	maxRetryDelay          = 60 * time.Second

	// 429 without Retry-After: waits grow rateLimitBase, 2x, ... capped at
	// rateLimitCap each, until the LOOM_RETRY_MAX_WAIT budget is spent.
	rateLimitBase = 2 * time.Second
	rateLimitCap  = 30 * time.Second
)

// defaultRetryMaxWait is the default total wait budget for 429 responses that
// carry no Retry-After. With the default schedule it is spent as
// 2+4+8+16+30+30 = 90s (6 retries).
const defaultRetryMaxWait = 90 * time.Second

// retryMaxWait returns the global 429 wait budget (see retryMaxWaitFor).
func retryMaxWait() time.Duration { return retryMaxWaitFor("") }

// retryMaxWaitFor returns the total 429 wait budget for provider:
// LOOM_RETRY_MAX_WAIT_<PROVIDER> (name upper-cased, non-alphanumerics -> "_",
// e.g. LOOM_RETRY_MAX_WAIT_XAI) when set and valid, else LOOM_RETRY_MAX_WAIT
// (Go duration like "45s", or bare seconds), default 90s. 0 disables the long
// schedule, so a 429 without Retry-After falls back to the short 5xx backoff.
func retryMaxWaitFor(provider string) time.Duration {
	if provider != "" {
		suffix := strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' {
				return r - 32
			}
			if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
				return r
			}
			return '_'
		}, provider)
		if d, ok := parseWait(os.Getenv("LOOM_RETRY_MAX_WAIT_" + suffix)); ok {
			return d
		}
	}
	if d, ok := parseWait(os.Getenv("LOOM_RETRY_MAX_WAIT")); ok {
		return d
	}
	return defaultRetryMaxWait
}

func parseWait(v string) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if d, err := time.ParseDuration(v); err == nil && d >= 0 {
		return d, true
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second, true
	}
	return 0, false
}

// RetryEvent describes one retry of an HTTP provider call.
type RetryEvent struct {
	Provider   string
	Status     int
	Attempt    int // 1-based retry number for this call
	Wait       time.Duration
	RetryAfter bool // wait came from a Retry-After header
}

type retryCtxKey struct{}

type retryCtx struct {
	provider string
	fn       func(RetryEvent)
}

// WithRetryObserver returns a context that makes HTTP calls under it report
// each retry to fn and use provider for the per-provider wait budget. The
// engine uses it to emit provider_retry trace events.
func WithRetryObserver(ctx context.Context, provider string, fn func(RetryEvent)) context.Context {
	return context.WithValue(ctx, retryCtxKey{}, retryCtx{provider, fn})
}

// rateLimitDelay returns the wait before 429 retry number n (0-based) given the
// time already waited, clipped to the remaining budget. ok is false once the
// budget is spent (or zero).
func rateLimitDelay(n int, waited, budget time.Duration) (time.Duration, bool) {
	remaining := budget - waited
	if remaining <= 0 {
		return 0, false
	}
	d := rateLimitCap
	if n < 30 { // avoid shift overflow
		if b := rateLimitBase << n; b > 0 && b < rateLimitCap {
			d = b
		}
	}
	if d > remaining {
		d = remaining
	}
	return d, true
}

const defaultHTTPTimeout = 600 * time.Second

// httpTimeout returns the per-request HTTP timeout: LOOM_HTTP_TIMEOUT
// (Go duration like "90s", or bare seconds), default 600s: non-streamed
// reasoning responses can take minutes before headers arrive.
func httpTimeout() time.Duration {
	if d, ok := envTimeout("LOOM_HTTP_TIMEOUT"); ok {
		return d
	}
	return defaultHTTPTimeout
}

// envTimeout parses a positive Go duration or bare seconds from env name.
func envTimeout(name string) (time.Duration, bool) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return 0, false
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d, true
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second, true
	}
	return 0, false
}

// ollamaTimeout returns the per-request HTTP timeout for Ollama: LOOM_OLLAMA_TIMEOUT, else an
// explicit LOOM_HTTP_TIMEOUT, else 0 (none). A local model can generate for many minutes before
// the non-streamed /api/chat sends headers, so there is no default whole-request limit; the run
// deadline (deadline_ms) and Ctrl-C still bound it.
func ollamaTimeout() time.Duration {
	if d, ok := envTimeout("LOOM_OLLAMA_TIMEOUT"); ok {
		return d
	}
	d, _ := envTimeout("LOOM_HTTP_TIMEOUT")
	return d
}

// isOpenAIReasoningModel reports o-series and gpt-5 models, which take
// max_completion_tokens and only the default temperature.
func isOpenAIReasoningModel(model string) bool {
	m := strings.ToLower(model)
	if strings.HasPrefix(m, "gpt-5") {
		return true
	}
	return len(m) >= 2 && m[0] == 'o' && m[1] >= '0' && m[1] <= '9'
}

func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

// retryAfter parses a Retry-After header (seconds or HTTP date).
func retryAfter(h http.Header) (time.Duration, bool) {
	ra := strings.TrimSpace(h.Get("Retry-After"))
	if ra == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(ra); err == nil && n >= 0 {
		return time.Duration(n) * time.Second, true
	}
	if t, err := http.ParseTime(ra); err == nil {
		return time.Until(t), true
	}
	return 0, false
}

// retryDelay honors Retry-After (seconds or HTTP date), else exponential backoff.
func retryDelay(h http.Header, attempt int) time.Duration {
	d := retryBaseDelay << attempt
	if ra, ok := retryAfter(h); ok {
		d = ra
	}
	if d < 0 {
		d = 0
	}
	if d > maxRetryDelay {
		d = maxRetryDelay
	}
	return d
}

func doJSONPost(ctx context.Context, client *http.Client, endpoint string, headers map[string]string, payload any, secret string) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var rlN int                // 429-without-Retry-After retries taken
	var rlWaited time.Duration // total wait spent on them
	rc, _ := ctx.Value(retryCtxKey{}).(retryCtx)
	budget := retryMaxWaitFor(rc.provider)
	retries := 0
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("%s", RedactSecret(err.Error(), secret))
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, &TransportError{Msg: RedactSecret(err.Error(), secret)}
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
		resp.Body.Close()
		if err != nil {
			return nil, &TransportError{Msg: RedactSecret(err.Error(), secret)}
		}
		if int64(len(body)) > maxResponseBytes {
			return nil, fmt.Errorf("response from %s exceeds %d bytes", endpoint, maxResponseBytes)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return body, nil
		}
		wait, retry, longExhausted := time.Duration(0), false, false
		if _, hasRA := retryAfter(resp.Header); resp.StatusCode == http.StatusTooManyRequests && !hasRA {
			// Per-minute quotas send no Retry-After: wait out the window with
			// a longer schedule that has its own budget (not maxRetries).
			if d, ok := rateLimitDelay(rlN, rlWaited, budget); ok {
				wait, retry = d, true
				rlN++
				rlWaited += d
				attempt-- // long-schedule retries do not use the short budget
			} else if budget > 0 {
				longExhausted = true // budget spent: fail now, no short-backoff tail
			}
		}
		if !retry && !longExhausted && retryableStatus(resp.StatusCode) && attempt < maxRetries {
			wait, retry = retryDelay(resp.Header, attempt), true
		}
		if retry {
			retries++
			if rc.fn != nil {
				_, hasRA := retryAfter(resp.Header)
				rc.fn(RetryEvent{Provider: rc.provider, Status: resp.StatusCode, Attempt: retries, Wait: wait, RetryAfter: hasRA})
			}
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, ctx.Err()
			case <-t.C:
			}
			continue
		}
		msg := fmt.Sprintf("HTTP %d from %s: %s", resp.StatusCode, endpoint, strings.TrimSpace(string(body)))
		msg = RedactSecret(msg, secret)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, &AuthError{Status: resp.StatusCode, Msg: msg}
		}
		if isModelNotFound(resp.StatusCode, body) {
			return nil, &ModelNotFoundError{Status: resp.StatusCode, Detail: msg}
		}
		if isContextOverflow(resp.StatusCode, body) {
			return nil, &ContextOverflowError{Status: resp.StatusCode, Msg: msg}
		}
		if retryableStatus(resp.StatusCode) {
			return nil, &StatusError{Status: resp.StatusCode, Msg: msg}
		}
		return nil, fmt.Errorf("%s", msg)
	}
}

// StatusError is an HTTP 429 or 5xx response that survived the retry schedule. It is one of the
// outage errors a Fallback provider may switch on.
type StatusError struct {
	Status int
	Msg    string
}

func (e *StatusError) Error() string { return e.Msg }

// TransportError means no HTTP response arrived (connection refused or reset, DNS failure, request
// timeout) or the body could not be read. It is one of the outage errors a Fallback may switch on.
type TransportError struct{ Msg string }

func (e *TransportError) Error() string { return e.Msg }

// AuthError is an operator-side credential failure (HTTP 401/403); the model
// cannot fix it, so the engine maps it to exit 2 rather than a task failure.
type AuthError struct {
	Status int
	Msg    string
}

func (e *AuthError) Error() string { return e.Msg }

// IsAuthError reports whether err is or wraps an *AuthError.
func IsAuthError(err error) bool {
	var a *AuthError
	return errors.As(err, &a)
}

// DefaultOllamaModel returns the default local model tag for goos. The MLX
// tag only exists on Apple platforms; elsewhere a portable tag is used.
func DefaultOllamaModel(goos string) string {
	if goos == "darwin" {
		return "qwen3.5:4b-mlx"
	}
	return "qwen3:4b"
}

// envModelOr returns LOOM_MODEL when set, else def.
func envModelOr(def string) string {
	if m := strings.TrimSpace(os.Getenv("LOOM_MODEL")); m != "" {
		return m
	}
	return def
}

// OllamaReachable reports whether an Ollama server answers on OLLAMA_HOST
// (default 127.0.0.1:11434) within a short timeout.
func OllamaReachable() bool {
	base := strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	if base == "" {
		base = "http://127.0.0.1:11434"
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	c := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := c.Get(strings.TrimRight(base, "/") + "/api/tags")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// AutoProviderKeys is the auto-detect order: first provider with a key wins.
var AutoProviderKeys = []struct {
	Provider string
	Keys     []string
}{
	{"anthropic", []string{"ANTHROPIC_API_KEY", "NEXUS_ANTHROPIC_API_KEY"}},
	{"gemini", []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "NEXUS_GEMINI_API_KEY"}},
	{"openai", []string{"OPENAI_API_KEY", "NEXUS_OPENAI_API_KEY", "LOOM_API_KEY"}},
}

// PHIPermitted reports whether a provider may run under PHI mode, reusing the
// same endpoint check (IsLocalEndpoint) the providers enforce in Chat. Cloud-only
// providers (anthropic, gemini, ...) are never permitted.
func PHIPermitted(provider string) bool {
	switch provider {
	case "ollama":
		return IsLocalEndpoint(NewOllamaProvider("", "", true).BaseURL)
	case "openai":
		return IsLocalEndpoint(NewOpenAIProvider("", "", "", true).BaseURL)
	}
	return false
}

// ResolveProviderName maps "", "auto" or LOOM_PROVIDER to a concrete provider.
// An explicit non-auto name is returned unchanged. ollamaUp is injectable.
func ResolveProviderName(name string, ollamaUp func() bool) (string, error) {
	return ResolveProviderNamePHI(name, ollamaUp, false)
}

// ResolveProviderNamePHI is ResolveProviderName; when phi is true, auto
// selection skips providers that PHIPermitted rejects.
func ResolveProviderNamePHI(name string, ollamaUp func() bool, phi bool) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || name == "auto" {
		name = strings.ToLower(strings.TrimSpace(os.Getenv("LOOM_PROVIDER")))
	}
	if name != "" && name != "auto" {
		return name, nil
	}
	for _, e := range AutoProviderKeys {
		if ResolveAPIKey(e.Keys...) != "" && (!phi || PHIPermitted(e.Provider)) {
			return e.Provider, nil
		}
	}
	if ollamaUp != nil && ollamaUp() && (!phi || PHIPermitted("ollama")) {
		return "ollama", nil
	}
	return "", fmt.Errorf("no model provider configured: set one of ANTHROPIC_API_KEY, GEMINI_API_KEY (or GOOGLE_API_KEY), OPENAI_API_KEY in the environment " +
		"(or pass --token-file PATH), start Ollama, or pass --provider/LOOM_PROVIDER")
}

// newOllamaHTTPClient is the Ollama client: no timeout unless ollamaTimeout() sets one.
func newOllamaHTTPClient() *http.Client {
	return &http.Client{Timeout: ollamaTimeout()}
}

// selfHostedTimeout is the per-request HTTP timeout for an OpenAI-compatible server on a loopback
// or private address (sglang, vLLM, llama.cpp): an explicit LOOM_HTTP_TIMEOUT, else 0 (none). Like
// Ollama, a non-streamed self-hosted reasoning generation sends headers only when it finishes, which
// can exceed the 600 s cloud default on one GPU (a 27B model writing 20k+ thinking tokens at 20-40
// tok/s); max_tokens, the run deadline_ms and interrupts still bound it.
func selfHostedTimeout() time.Duration {
	d, _ := envTimeout("LOOM_HTTP_TIMEOUT")
	return d
}

// newOpenAIHTTPClient picks the OpenAI-compatible client timeout by endpoint: none by default for a
// self-hosted server (IsLocalEndpoint), httpTimeout() for anything else.
func newOpenAIHTTPClient(baseURL string) *http.Client {
	if IsLocalEndpoint(baseURL) {
		return &http.Client{Timeout: selfHostedTimeout()}
	}
	return newHTTPClient()
}

// newHTTPClient returns the standard provider HTTP client using httpTimeout().
func newHTTPClient() *http.Client {
	return &http.Client{Timeout: httpTimeout()}
}
