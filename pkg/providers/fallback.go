package providers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
)

// SwitchEvent describes one provider switch made by a Fallback.
type SwitchEvent struct {
	From   string // "provider:model" that failed
	To     string // "provider:model" now serving
	Reason string // model_not_found | rate_limited | server_error | transport_error
	Status int    // HTTP status when known, else 0

	ToProvider, ToModel string // identity of the provider now serving, when it reports one
}

type switchCtxKey struct{}

type switchCapCtxKey struct{}

// WithSwitchOutputCap returns a context that makes a Fallback under it cap the output tokens of the call it
// repeats on the next provider at fn() (when > 0), read after the switch observer ran. The engine uses it so
// the repeated call already carries the budgets recomputed for the fallback model.
func WithSwitchOutputCap(ctx context.Context, fn func() int) context.Context {
	return context.WithValue(ctx, switchCapCtxKey{}, fn)
}

// WithSwitchObserver returns a context that makes a Fallback under it report each switch to fn.
// The engine uses it to emit provider_switch trace events.
func WithSwitchObserver(ctx context.Context, fn func(SwitchEvent)) context.Context {
	return context.WithValue(ctx, switchCtxKey{}, fn)
}

// Fallback is an ordered provider chain. It serves every call from the first provider until that
// provider fails with an outage error (see SwitchReason), then moves to the next one and stays
// there: later calls do not retry a provider that already failed. The failed call is repeated on
// the next provider with the same prefix, messages and output cap, so context carries over unchanged.
// Policy, auth, context-overflow and any other error pass through untouched.
type Fallback struct {
	chain []Provider

	mu     sync.Mutex
	active int
}

// NewFallback chains primary and its fallbacks in order. With no fallbacks it returns primary itself.
func NewFallback(primary Provider, fallbacks ...Provider) Provider {
	if len(fallbacks) == 0 {
		return primary
	}
	return &Fallback{chain: append([]Provider{primary}, fallbacks...)}
}

// SwitchReason classifies err as a reason to switch provider, or ok=false when it is not an outage
// or unserved-model error: retry-exhausted 429/5xx, transport failure, model_not_found.
func SwitchReason(err error) (reason string, status int, ok bool) {
	var se *StatusError
	var te *TransportError
	switch {
	case IsModelNotFound(err):
		return "model_not_found", 0, true
	case errors.As(err, &se):
		if se.Status == http.StatusTooManyRequests {
			return "rate_limited", se.Status, true
		}
		return "server_error", se.Status, true
	case errors.As(err, &te):
		return "transport_error", 0, true
	}
	return "", 0, false
}

func (f *Fallback) current() (Provider, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.chain[f.active], f.active
}

// Chat implements Provider.
func (f *Fallback) Chat(ctx context.Context, prefix compact.PrefixHeader, msgs []compact.Message, maxTokens int) (Response, error) {
	for {
		p, i := f.current()
		resp, err := p.Chat(ctx, prefix, msgs, maxTokens)
		if err == nil || ctx.Err() != nil {
			return resp, err
		}
		reason, status, ok := SwitchReason(err)
		if !ok || i+1 >= len(f.chain) {
			return resp, err
		}
		f.mu.Lock()
		if f.active == i { // a concurrent caller may have switched already
			f.active = i + 1
		}
		f.mu.Unlock()
		next := f.chain[i+1]
		if fn, _ := ctx.Value(switchCtxKey{}).(func(SwitchEvent)); fn != nil {
			ev := SwitchEvent{From: label(p), To: label(next), Reason: reason, Status: status}
			if id, ok := next.(Identity); ok {
				ev.ToProvider, ev.ToModel = id.ProviderName(), id.ModelName()
			}
			fn(ev)
		}
		if fn, _ := ctx.Value(switchCapCtxKey{}).(func() int); fn != nil {
			if c := fn(); c > 0 && (maxTokens <= 0 || c < maxTokens) {
				maxTokens = c
			}
		}
	}
}

// ProviderName and ModelName report the provider currently serving calls (providers.Identity).
func (f *Fallback) ProviderName() string {
	p, _ := f.current()
	if id, ok := p.(Identity); ok {
		return id.ProviderName()
	}
	return ""
}

func (f *Fallback) ModelName() string {
	p, _ := f.current()
	if id, ok := p.(Identity); ok {
		return id.ModelName()
	}
	return ""
}

func label(p Provider) string {
	if id, ok := p.(Identity); ok {
		return fmt.Sprintf("%s:%s", id.ProviderName(), id.ModelName())
	}
	return "unknown"
}
