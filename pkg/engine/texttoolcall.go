package engine

import (
	"bytes"
	"encoding/json"
	"strings"
)

// DefaultTextToolCallNudges is how many times a response whose content is a tool call written
// as text (no native tool calls) is bounced back to the model before the text is accepted as the
// final answer (constraints.max_text_tool_call_nudges overrides; 0 = never nudge).
const DefaultTextToolCallNudges = 2

const textToolCallNotice = "[loom: your last reply was a tool call written as text, so it was NOT executed. " +
	"Call the tool through the tool-calling interface instead. If you meant to give your final answer, " +
	"reply with the answer itself and no tool-call JSON.]"

// textToolCallWrappers are the wrapper tags a text-formatted call may sit in. A wrapper is
// optional; the body between them must be the JSON call and nothing else.
var textToolCallWrappers = [][2]string{
	{"<tool_call>", "</tool_call>"},
	{"<function_call>", "</function_call>"},
	{"<tool_use>", "</tool_use>"},
	{"<|tool_call|>", "<|/tool_call|>"},
	{"<|call|>", "<|/call|>"},
}

// harmonyCallEnd closes a gpt-oss harmony call whose opener is an unparsed header.
const harmonyCallEnd = "<|call|>"

// detectTextToolCall reports the tool names when content, as a whole, is an attempted tool call
// written as text for a tool in offered. Detection is deliberately strict: the content (trimmed,
// one code fence unwrapped) must be a JSON object, a JSON array of objects, or one or more
// <tool_call>-style wrappers around such objects, and every object must name an offered tool
// (name, tool, function, or function.name) with an arguments/parameters/input value that is an
// object or a JSON string encoding one. Prose with embedded JSON never matches.
func detectTextToolCall(content string, offered map[string]bool) []string {
	s := strings.TrimSpace(content)
	if s == "" || len(offered) == 0 {
		return nil
	}
	s = unwrapOneFence(s)

	var bodies []string
	wrapped := false
	for rest := s; rest != ""; {
		matched := false
		for _, w := range textToolCallWrappers {
			if !strings.HasPrefix(rest, w[0]) {
				continue
			}
			end := strings.Index(rest, w[1])
			if end < 0 {
				return nil
			}
			bodies = append(bodies, rest[len(w[0]):end])
			rest = strings.TrimSpace(rest[end+len(w[1]):])
			matched, wrapped = true, true
			break
		}
		if !matched {
			if wrapped {
				return nil // trailing junk after a wrapper
			}
			break
		}
	}
	if !wrapped {
		body := s
		if strings.HasSuffix(body, harmonyCallEnd) {
			body = strings.TrimSpace(strings.TrimSuffix(body, harmonyCallEnd))
		}
		bodies = []string{body}
	}

	var names []string
	for _, b := range bodies {
		ns := textCallNames(strings.TrimSpace(b), offered)
		if ns == nil {
			return nil
		}
		names = append(names, ns...)
	}
	return names
}

// unwrapOneFence strips a single ```lang ... ``` fence that spans the whole string.
func unwrapOneFence(s string) string {
	if !strings.HasPrefix(s, "```") || !strings.HasSuffix(s, "```") || len(s) < 6 {
		return s
	}
	inner := s[3 : len(s)-3]
	nl := strings.IndexByte(inner, '\n')
	if nl < 0 {
		return s
	}
	if strings.Contains(inner[nl+1:], "```") {
		return s
	}
	lang := strings.TrimSpace(inner[:nl])
	if strings.ContainsAny(lang, " \t{[\"") {
		return s
	}
	return strings.TrimSpace(inner[nl+1:])
}

// textCallNames parses body as one JSON object or an array of objects and returns the called
// tool names, or nil if anything is not a well-formed call to an offered tool.
func textCallNames(body string, offered map[string]bool) []string {
	if body == "" || (body[0] != '{' && body[0] != '[') {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(body))
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return nil
	}
	var items []any
	switch t := v.(type) {
	case map[string]any:
		items = []any{t}
	case []any:
		items = t
	}
	if len(items) == 0 {
		return nil
	}
	names := make([]string, 0, len(items))
	for _, it := range items {
		obj, ok := it.(map[string]any)
		if !ok {
			return nil
		}
		name, ok := textCallName(obj)
		if !ok || !offered[name] {
			return nil
		}
		names = append(names, name)
	}
	return names
}

// textCallName extracts (name, ok) from one call object, requiring an arguments object.
func textCallName(obj map[string]any) (string, bool) {
	name, _ := obj["name"].(string)
	if name == "" {
		name, _ = obj["tool"].(string)
	}
	scope := obj
	switch f := obj["function"].(type) {
	case string:
		if name == "" {
			name = f
		}
	case map[string]any: // OpenAI shape: {"type":"function","function":{"name":..,"arguments":..}}
		if n, _ := f["name"].(string); n != "" && name == "" {
			name = n
		}
		scope = f
	}
	if name == "" {
		return "", false
	}
	for _, k := range []string{"arguments", "parameters", "input"} {
		for _, o := range []map[string]any{obj, scope} {
			if argsAreObject(o[k]) {
				return name, true
			}
		}
	}
	return "", false
}

// argsAreObject reports whether v is a JSON object or a string holding one.
func argsAreObject(v any) bool {
	switch a := v.(type) {
	case map[string]any:
		return true
	case string:
		t := bytes.TrimSpace([]byte(a))
		if len(t) == 0 || t[0] != '{' {
			return false
		}
		var m map[string]any
		return json.Unmarshal(t, &m) == nil
	}
	return false
}

// textToolCallEvent builds the trace event for one nudge.
func textToolCallEvent(turn int, names []string, nudge, limit int) map[string]any {
	return map[string]any{"t": "text_tool_call", "turn": turn, "name": names[0], "nudge": nudge, "limit": limit}
}
