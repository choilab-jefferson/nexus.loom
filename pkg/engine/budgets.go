package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
)

const DefaultMaxContextTokens = 28000

// ModelBudgetEntry configures per-model context and output budgets in --model-config.
// Zero fields are placeholders and do not set that field.
type ModelBudgetEntry struct {
	Provider         string `json:"provider"`
	Model            string `json:"model"`
	ContextWindow    int    `json:"context_window"`
	MaxOutputTokens  int    `json:"max_output_tokens"`
	ReserveTokens    int    `json:"reserve_tokens"`
	KeepRecentTokens int    `json:"keep_recent_tokens"`
}

// ModelBudgetFile is the JSON schema for --model-config / LOOM_MODEL_CONFIG.
type ModelBudgetFile struct {
	Models []ModelBudgetEntry `json:"models"`
}

// LoadModelBudgetFile reads and parses a per-model budget JSON file.
func LoadModelBudgetFile(path string) (*ModelBudgetFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read model budget file %q: %w", path, err)
	}
	var f ModelBudgetFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("invalid model budget JSON %q: %w", path, err)
	}
	return &f, nil
}

func canonicalProviderName(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "gemini-api":
		return "gemini"
	case "anthropic-api":
		return "anthropic"
	case "vertex":
		return "google-agent-platform"
	case "gap-openai":
		return "google-agent-platform-openai"
	case "jev":
		return "typesafe"
	default:
		return strings.ToLower(strings.TrimSpace(p))
	}
}

// Lookup finds the entry matching provider and model (case-insensitive provider with
// alias normalization; exact model id).
func (f *ModelBudgetFile) Lookup(provider, model string) (ModelBudgetEntry, bool) {
	if f == nil || strings.TrimSpace(model) == "" {
		return ModelBudgetEntry{}, false
	}
	cp := canonicalProviderName(provider)
	for _, e := range f.Models {
		if e.Model != model {
			continue
		}
		if cp == "" || strings.EqualFold(e.Provider, provider) || canonicalProviderName(e.Provider) == cp {
			return e, true
		}
	}
	return ModelBudgetEntry{}, false
}

// BudgetOverrides carries explicit CLI flag values so precedence distinguishes flag > spec.
type BudgetOverrides struct {
	MaxContextTokens *int
	MaxOutputTokens  *int
	ReserveTokens    *int
}

// ResolvedBudgets holds the effective budget parameters and per-field provenance.
type ResolvedBudgets struct {
	ContextWindow    int               `json:"context_window"`
	MaxOutputTokens  int               `json:"max_output_tokens"`
	ReserveTokens    int               `json:"reserve_tokens"`
	CompactionAt     int               `json:"compaction_at"`
	KeepRecent       int               `json:"keep_recent"`
	KeepRecentTokens int               `json:"-"`
	Source           map[string]string `json:"source"`
}

// TraceMap renders the `budgets` object emitted on `run_start`.
func (b ResolvedBudgets) TraceMap() map[string]any {
	return map[string]any{
		"context_window":    b.ContextWindow,
		"max_output_tokens": b.MaxOutputTokens,
		"reserve_tokens":    b.ReserveTokens,
		"compaction_at":     b.CompactionAt,
		"keep_recent":       b.KeepRecent,
		"source":            b.Source,
	}
}

func resolveEnvPositiveInt(name string) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name))); err == nil && v > 0 {
		return v
	}
	return 0
}

// ResolveBudgets applies precedence (flag > spec > file > env > default) and validates
// reserve_tokens >= max_output_tokens and context_window - reserve_tokens > 0.
func ResolveBudgets(spec TaskSpec, opts RunOptions, prov providers.Provider) (ResolvedBudgets, error) {
	providerName := strings.TrimSpace(opts.ProviderName)
	modelName := strings.TrimSpace(opts.ModelName)
	if id, ok := prov.(providers.Identity); ok {
		if providerName == "" {
			providerName = id.ProviderName()
		}
		if modelName == "" {
			modelName = id.ModelName()
		}
	}

	cfgPath := strings.TrimSpace(opts.ModelConfigPath)
	if cfgPath == "" {
		cfgPath = strings.TrimSpace(os.Getenv("LOOM_MODEL_CONFIG"))
	}
	var entry ModelBudgetEntry
	var hasEntry bool
	if cfgPath != "" {
		bf, err := LoadModelBudgetFile(cfgPath)
		if err != nil {
			return ResolvedBudgets{}, err
		}
		entry, hasEntry = bf.Lookup(providerName, modelName)
	}

	src := map[string]string{}

	// 1. max_output_tokens: flag > spec > file > LOOM_MAX_OUTPUT_TOKENS > 8192 (ollama: num_ctx, 32768)
	maxOutput := providers.DefaultMaxOutputTokens
	src["max_output_tokens"] = "default"
	if envOut := resolveEnvPositiveInt("LOOM_MAX_OUTPUT_TOKENS"); envOut > 0 {
		maxOutput = envOut
		src["max_output_tokens"] = "env"
	}
	if hasEntry && entry.MaxOutputTokens > 0 {
		maxOutput = entry.MaxOutputTokens
		src["max_output_tokens"] = "file"
	}
	if spec.Constraints.MaxOutputTokens > 0 {
		maxOutput = spec.Constraints.MaxOutputTokens
		src["max_output_tokens"] = "spec"
	}
	if opts.BudgetOverrides.MaxOutputTokens != nil && *opts.BudgetOverrides.MaxOutputTokens > 0 {
		maxOutput = *opts.BudgetOverrides.MaxOutputTokens
		src["max_output_tokens"] = "flag"
	}

	// Ollama counts thinking tokens against num_predict, so the 8192 default starves the
	// answer of a thinking model: with nothing configured, use the context size. Any explicit
	// source above still wins.
	if src["max_output_tokens"] == "default" && canonicalProviderName(providerName) == "ollama" {
		maxOutput = providers.OllamaNumCtx
	}

	// 2. reserve_tokens: flag > spec > file > 0 (unset)
	reserve := 0
	src["reserve_tokens"] = "default"
	if hasEntry && entry.ReserveTokens > 0 {
		reserve = entry.ReserveTokens
		src["reserve_tokens"] = "file"
	}
	specReserve := spec.ReserveTokens
	if spec.Constraints.ReserveTokens > 0 {
		specReserve = spec.Constraints.ReserveTokens
	}
	if specReserve > 0 {
		reserve = specReserve
		src["reserve_tokens"] = "spec"
	}
	if opts.BudgetOverrides.ReserveTokens != nil && *opts.BudgetOverrides.ReserveTokens > 0 {
		reserve = *opts.BudgetOverrides.ReserveTokens
		src["reserve_tokens"] = "flag"
	}

	// 3. context_window: file > 0 (unset)
	contextWindow := 0
	src["context_window"] = "default"
	if hasEntry && entry.ContextWindow > 0 {
		contextWindow = entry.ContextWindow
		src["context_window"] = "file"
	}

	// 4. compaction_at: flag (--max-context-tokens) > spec > file (context_window - reserve_tokens) > LOOM_MAX_CONTEXT_TOKENS > 28000
	compactionAt := DefaultMaxContextTokens
	src["compaction_at"] = "default"
	if envCtx := resolveEnvPositiveInt("LOOM_MAX_CONTEXT_TOKENS"); envCtx > 0 {
		compactionAt = envCtx
		src["compaction_at"] = "env"
	}
	if contextWindow > 0 {
		compactionAt = contextWindow - reserve
		src["compaction_at"] = "file"
	}
	if spec.MaxContextTokens > 0 {
		compactionAt = spec.MaxContextTokens
		src["compaction_at"] = "spec"
	}
	if opts.BudgetOverrides.MaxContextTokens != nil && *opts.BudgetOverrides.MaxContextTokens > 0 {
		compactionAt = *opts.BudgetOverrides.MaxContextTokens
		src["compaction_at"] = "flag"
	}

	// 5. keep_recent: file keep_recent_tokens > 0 else 4 messages
	keepRecent := 4
	keepRecentTokens := 0
	src["keep_recent"] = "default"
	if hasEntry && entry.KeepRecentTokens > 0 {
		keepRecentTokens = entry.KeepRecentTokens
		keepRecent = keepRecentTokens
		src["keep_recent"] = "file"
	}

	modelLabel := modelName
	if modelLabel == "" {
		modelLabel = "<default>"
	}
	if reserve > 0 && reserve < maxOutput {
		return ResolvedBudgets{}, fmt.Errorf("invalid budget for model %q: reserve_tokens (%d) < max_output_tokens (%d)", modelLabel, reserve, maxOutput)
	}
	if contextWindow > 0 && contextWindow-reserve <= 0 {
		return ResolvedBudgets{}, fmt.Errorf("invalid budget for model %q: context_window (%d) - reserve_tokens (%d) <= 0", modelLabel, contextWindow, reserve)
	}

	return ResolvedBudgets{
		ContextWindow:    contextWindow,
		MaxOutputTokens:  maxOutput,
		ReserveTokens:    reserve,
		CompactionAt:     compactionAt,
		KeepRecent:       keepRecent,
		KeepRecentTokens: keepRecentTokens,
		Source:           src,
	}, nil
}

// clampBudgetsOnSwitch re-resolves the budgets for the provider a Fallback switched to and returns the
// smaller max_output_tokens and compaction_at of the current and the fallback values. Budgets only
// tighten: a switch never raises a cap. The result (or the resolve error) is added to ev for the trace.
func clampBudgetsOnSwitch(spec TaskSpec, opts RunOptions, prov providers.Provider, e providers.SwitchEvent,
	maxOutput, compactionAt int, ev map[string]any) (int, int) {
	o := opts
	o.ProviderName, o.ModelName = e.ToProvider, e.ToModel
	nb, err := ResolveBudgets(spec, o, prov)
	if err != nil {
		ev["budgets_error"] = err.Error()
		return maxOutput, compactionAt
	}
	if nb.MaxOutputTokens > 0 && (maxOutput <= 0 || nb.MaxOutputTokens < maxOutput) {
		maxOutput = nb.MaxOutputTokens
	}
	if nb.CompactionAt > 0 && (compactionAt <= 0 || nb.CompactionAt < compactionAt) {
		compactionAt = nb.CompactionAt
	}
	ev["max_output_tokens"] = maxOutput
	ev["compaction_at"] = compactionAt
	return maxOutput, compactionAt
}
