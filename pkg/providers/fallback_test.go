package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
)

type errProvider struct {
	err   error
	calls int32
}

func (e *errProvider) Chat(context.Context, compact.PrefixHeader, []compact.Message, int) (Response, error) {
	atomic.AddInt32(&e.calls, 1)
	return Response{}, e.err
}
func (e *errProvider) ProviderName() string { return "bad" }
func (e *errProvider) ModelName() string    { return "m1" }

func okProvider(name string) *ScriptedMockProvider {
	return NewScriptedMockProvider(Response{Content: "ok", RawStopReason: "stop", Provider: name, Model: name + "-model"})
}

func collectSwitches(ctx context.Context) (context.Context, *[]SwitchEvent) {
	var got []SwitchEvent
	return WithSwitchObserver(ctx, func(e SwitchEvent) { got = append(got, e) }), &got
}

func TestSwitchReasonClassification(t *testing.T) {
	cases := []struct {
		err    error
		reason string
		ok     bool
	}{
		{&StatusError{Status: 503}, "server_error", true},
		{&StatusError{Status: 529}, "server_error", true},
		{&StatusError{Status: 429}, "rate_limited", true},
		{&TransportError{Msg: "connection refused"}, "transport_error", true},
		{&ModelNotFoundError{Status: 404}, "model_not_found", true},
		{&AuthError{Status: 401}, "", false},
		{&ContextOverflowError{Status: 400}, "", false},
		{&policy.ViolationError{Reason: "phi"}, "", false},
		{errors.New("HTTP 400 from x: bad request"), "", false},
	}
	for _, c := range cases {
		r, _, ok := SwitchReason(c.err)
		if r != c.reason || ok != c.ok {
			t.Errorf("%T: got (%q,%v), want (%q,%v)", c.err, r, ok, c.reason, c.ok)
		}
	}
}

// A provider that answers 503 on every try (retries exhausted) hands the call to the fallback; later
// calls stay on the fallback and the switch is reported once.
func TestFallbackSwitchesOn503ThenSticks(t *testing.T) {
	fastRetries(t)
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	primary := &OpenAIProvider{BaseURL: srv.URL, Model: "big", Name: "xai", Client: srv.Client()}
	fb := okProvider("local")
	p := NewFallback(primary, fb)

	ctx, got := collectSwitches(context.Background())
	resp, err := p.Chat(ctx, wirePrefix, wireMsgs, 100)
	if err != nil || resp.Provider != "local" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if n := atomic.LoadInt32(&hits); n != int32(maxRetries+1) {
		t.Errorf("primary hit %d times, want %d (retries exhausted first)", n, maxRetries+1)
	}
	want := SwitchEvent{From: "xai:big", To: "local:local-model", Reason: "server_error", Status: 503, ToProvider: "local", ToModel: "local-model"}
	if len(*got) != 1 || (*got)[0] != want {
		t.Fatalf("switches = %+v, want [%+v]", *got, want)
	}
	before := atomic.LoadInt32(&hits)
	if _, err := p.Chat(ctx, wirePrefix, wireMsgs, 100); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&hits) != before || len(*got) != 1 {
		t.Errorf("second call must stay on the fallback: hits %d->%d, switches %d", before, hits, len(*got))
	}
	if id := p.(Identity); id.ProviderName() != "local" || id.ModelName() != "local-model" {
		t.Errorf("identity after switch = %s/%s", id.ProviderName(), id.ModelName())
	}
}

// A primary that fails twice with 503 and then recovers inside its own retry budget never switches.
func TestFallbackNotUsedWhenRetriesSucceed(t *testing.T) {
	fastRetries(t)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"primary"}}]}`))
	}))
	defer srv.Close()
	primary := &OpenAIProvider{BaseURL: srv.URL, Model: "big", Client: srv.Client()}
	fb := &errProvider{err: errors.New("must not be called")}
	ctx, got := collectSwitches(context.Background())
	resp, err := NewFallback(primary, fb).Chat(ctx, wirePrefix, wireMsgs, 100)
	if err != nil || resp.Content != "primary" || len(*got) != 0 || fb.calls != 0 {
		t.Fatalf("resp=%+v err=%v switches=%v fbcalls=%d", resp, err, *got, fb.calls)
	}
}

func TestFallbackNeverSwitchesOnPolicyAuthOrContentErrors(t *testing.T) {
	for name, perr := range map[string]error{
		"policy":   &policy.ViolationError{Reason: "PHI mode prohibits cloud"},
		"auth":     &AuthError{Status: 401, Msg: "bad key"},
		"overflow": &ContextOverflowError{Status: 400, Msg: "too long"},
		"bad_req":  errors.New("HTTP 400 from x: invalid request"),
	} {
		primary := &errProvider{err: perr}
		fb := okProvider("local")
		ctx, got := collectSwitches(context.Background())
		_, err := NewFallback(primary, fb).Chat(ctx, wirePrefix, wireMsgs, 100)
		if !errors.Is(err, perr) || len(*got) != 0 || len(fb.RecordedHash) != 0 {
			t.Errorf("%s: err=%v switches=%v fallback calls=%d", name, err, *got, len(fb.RecordedHash))
		}
	}
}

func TestFallbackModelNotFoundAndTransportAndChain(t *testing.T) {
	// model_not_found -> second provider; transport error -> third; context carries over unchanged.
	p1 := &errProvider{err: &ModelNotFoundError{Provider: "a", Model: "nope", Status: 404}}
	p2 := &errProvider{err: &TransportError{Msg: "connection refused"}}
	p3 := okProvider("third")
	ctx, got := collectSwitches(context.Background())
	resp, err := NewFallback(p1, p2, p3).Chat(ctx, wirePrefix, wireMsgs, 100)
	if err != nil || resp.Provider != "third" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if len(*got) != 2 || (*got)[0].Reason != "model_not_found" || (*got)[1].Reason != "transport_error" || (*got)[1].From != "bad:m1" {
		t.Fatalf("switches = %+v", *got)
	}
	if len(p3.RecordedMsgs) != 1 || p3.RecordedMsgs[0][0].Content != "hi" || p3.RecordedHash[0] != wirePrefix.PrefixHash() {
		t.Errorf("fallback did not receive the same prefix and messages")
	}
}

// With the chain exhausted the last error comes back unchanged so the engine classifies it as before.
func TestFallbackExhaustedReturnsLastError(t *testing.T) {
	last := &StatusError{Status: 502, Msg: "HTTP 502"}
	ctx, got := collectSwitches(context.Background())
	_, err := NewFallback(&errProvider{err: &StatusError{Status: 503}}, &errProvider{err: last}).Chat(ctx, wirePrefix, wireMsgs, 100)
	if err != error(last) || len(*got) != 1 {
		t.Fatalf("err=%v switches=%v", err, *got)
	}
}

func TestFallbackNoSwitchOnCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	primary := &errProvider{err: &TransportError{Msg: "context canceled"}}
	fb := okProvider("local")
	_, err := NewFallback(primary, fb).Chat(ctx, wirePrefix, wireMsgs, 100)
	if err == nil || len(fb.RecordedHash) != 0 {
		t.Fatalf("err=%v fallback calls=%d", err, len(fb.RecordedHash))
	}
}

func TestTransportErrorFromRefusedConnection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url, client := srv.URL, srv.Client()
	srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := doJSONPost(ctx, client, url, nil, map[string]any{}, "")
	if r, _, ok := SwitchReason(err); !ok || r != "transport_error" {
		t.Fatalf("err=%v", err)
	}
}

func TestNewFallbackWithoutFallbacksIsPrimary(t *testing.T) {
	m := okProvider("x")
	if NewFallback(m) != Provider(m) {
		t.Fatal("no fallbacks must return the primary unchanged")
	}
}
