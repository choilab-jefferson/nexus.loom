package main

import (
	"fmt"
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
)

// buildProviderChain builds the primary provider and, when fallbacks (PROVIDER:MODEL, ordered) are
// given, wraps them in a providers.Fallback. Every fallback is validated at startup: a malformed
// entry, an unknown provider, a missing key, or (in PHI mode) a non-local provider is a config
// error (exit 2), not a surprise in the middle of a run.
func buildProviderChain(name, model string, fallbacks []string, phiMode bool) (providers.Provider, error) {
	primary, err := buildProvider(name, model, phiMode)
	if err != nil {
		return nil, err
	}
	var chain []providers.Provider
	for _, fb := range fallbacks {
		pn, pm, err := parseFallbackModel(fb)
		if err != nil {
			return nil, err
		}
		if phiMode && !fallbackPHIPermitted(pn) {
			return nil, &policy.ViolationError{Reason: fmt.Sprintf("PHI mode prohibits fallback provider %q: only local providers are allowed", pn)}
		}
		p, err := buildProvider(pn, pm, phiMode)
		if err != nil {
			return nil, fmt.Errorf("fallback model %q: %w", fb, err)
		}
		chain = append(chain, p)
	}
	return providers.NewFallback(primary, chain...), nil
}

// parseFallbackModel splits PROVIDER:MODEL at the first colon (model ids such as qwen3:4b keep theirs).
func parseFallbackModel(s string) (provider, model string, err error) {
	provider, model, _ = strings.Cut(strings.TrimSpace(s), ":")
	provider, model = strings.ToLower(strings.TrimSpace(provider)), strings.TrimSpace(model)
	if provider == "" || model == "" || provider == "auto" {
		return "", "", fmt.Errorf("invalid fallback model %q: want PROVIDER:MODEL with an explicit provider (not auto) and model", s)
	}
	return provider, model, nil
}

// fallbackPHIPermitted is providers.PHIPermitted plus the network-free mock providers, which the
// primary path also accepts under PHI mode.
func fallbackPHIPermitted(provider string) bool {
	return provider == "mock" || provider == "mock2" || providers.PHIPermitted(provider)
}
