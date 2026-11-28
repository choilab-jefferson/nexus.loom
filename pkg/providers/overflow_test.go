package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
)

func TestContextOverflowDetectedOn400And413(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
		want bool
	}{
		{400, `{"error":{"message":"This model's maximum context length is 32768 tokens."}}`, true},
		{400, `{"error":{"message":"prompt is too long: 50000 tokens > 48000 maximum"}}`, true},
		{413, `{"error":{"message":"request too large"}}`, true},
		{400, `{"error":{"message":"invalid JSON syntax"}}`, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.code)
			_, _ = w.Write([]byte(tc.body))
		}))
		p := NewOpenAIProvider(srv.URL, "k", "gpt-4o-mini", false)
		_, err := p.Chat(context.Background(), compact.PrefixHeader{SystemPrompt: "s"}, []compact.Message{{Role: "user", Content: "hi"}}, 64)
		srv.Close()
		if got := IsContextOverflow(err); got != tc.want {
			t.Errorf("code=%d body=%q: IsContextOverflow=%v want %v (err=%v)", tc.code, tc.body, got, tc.want, err)
		}
	}
}
