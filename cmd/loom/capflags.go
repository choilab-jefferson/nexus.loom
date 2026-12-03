package main

import (
	"flag"
	"fmt"
	"strconv"
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/engine"
)

// capabilityFlags registers the capability-restriction flags shared by run and prompt mode.
type capabilityFlags struct {
	tools         *multiStringFlag
	readGlobs     *multiStringFlag
	writeGlobs    *multiStringFlag
	maxDisallowed *optionalIntFlag
	openWrappers  *multiStringFlag
	fallback      *multiStringFlag
	allowFetch    *multiStringFlag
}

func addCapabilityFlags(fs *flag.FlagSet) capabilityFlags {
	var tools multiStringFlag
	fs.Var(&tools, "tools", "expose only these built-in tools: NAME[,NAME] (repeatable; overrides task.json constraints.tools; default all)")
	var readGlobs, writeGlobs multiStringFlag
	fs.Var(&readGlobs, "read-glob", "file tools may read only matching workspace paths (repeatable; overrides constraints.read_globs; default **; does not confine run_command)")
	fs.Var(&writeGlobs, "write-glob", "file tools may write only matching workspace paths (repeatable; overrides constraints.write_globs; default **; does not confine run_command)")
	maxDisallowed := &optionalIntFlag{}
	fs.Var(maxDisallowed, "max-disallowed-tool-requests", "end with constraint_failure (exit 1) once one tool is refused more than N times (not exposed or not allowlisted); unset = no limit")
	var openWrappers multiStringFlag
	fs.Var(&openWrappers, "open-wrapper", "open one wrapper executable by exact name: make|npm|npx|uvx (repeatable; unioned with constraints.open_wrappers; still needs a matching --allow-cmd prefix; shells, eval, exec, sudo, su never open)")
	var fallback multiStringFlag
	fs.Var(&fallback, "fallback-model", "PROVIDER:MODEL to switch to when the primary provider is down or does not serve the model (repeatable, ordered; overrides constraints.fallback_models; under --phi every entry must be local)")
	var allowFetch multiStringFlag
	fs.Var(&allowFetch, "allow-fetch", "enable the fetch_url tool for these exact hosts: DOMAIN[,DOMAIN] (repeatable; host or host:port, port 443 unless given; unioned with constraints.fetch_domains; https GET only; refused under --phi; default off)")
	return capabilityFlags{tools: &tools, readGlobs: &readGlobs, writeGlobs: &writeGlobs, maxDisallowed: maxDisallowed, openWrappers: &openWrappers, fallback: &fallback, allowFetch: &allowFetch}
}

// apply overlays explicitly-set capability flags onto the task constraints.
func (c capabilityFlags) apply(spec *engine.TaskSpec) {
	if names := splitList(*c.tools); len(names) > 0 {
		spec.Constraints.Tools = names
	}
	if len(*c.readGlobs) > 0 {
		spec.Constraints.ReadGlobs = append([]string(nil), *c.readGlobs...)
	}
	if len(*c.writeGlobs) > 0 {
		spec.Constraints.WriteGlobs = append([]string(nil), *c.writeGlobs...)
	}
	for _, n := range splitList(*c.openWrappers) {
		if !containsStr(spec.Constraints.OpenWrappers, n) {
			spec.Constraints.OpenWrappers = append(spec.Constraints.OpenWrappers, n)
		}
	}
	if fb := splitList(*c.fallback); len(fb) > 0 {
		spec.Constraints.FallbackModels = fb
	}
	for _, n := range splitList(*c.allowFetch) {
		if !containsStr(spec.Constraints.FetchDomains, n) {
			spec.Constraints.FetchDomains = append(spec.Constraints.FetchDomains, n)
		}
	}
	if c.maxDisallowed.v != nil {
		spec.Constraints.MaxDisallowedToolRequests = c.maxDisallowed.v
	}
}

// phiFetchConflict refuses --allow-fetch (or constraints.fetch_domains) under --phi at startup: fetch_url
// always refuses in PHI mode, so offering it would only waste turns.
func phiFetchConflict(phi bool, domains []string) error {
	if phi && len(domains) > 0 {
		return fmt.Errorf("--allow-fetch / constraints.fetch_domains cannot be used with --phi (PHI mode confines the run to local resources; fetch_url would refuse every call)")
	}
	return nil
}

// splitList flattens repeated comma-separated flag values, trimming blanks and duplicates.
func splitList(raw []string) []string {
	var out []string
	for _, r := range raw {
		for _, v := range strings.Split(r, ",") {
			v = strings.TrimSpace(v)
			if v != "" && !containsStr(out, v) {
				out = append(out, v)
			}
		}
	}
	return out
}

// optionalIntFlag is a non-negative integer flag that remembers whether it was set.
type optionalIntFlag struct{ v *int }

func (o *optionalIntFlag) String() string {
	if o == nil || o.v == nil {
		return ""
	}
	return strconv.Itoa(*o.v)
}

func (o *optionalIntFlag) Set(s string) error {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return fmt.Errorf("want an integer >= 0")
	}
	o.v = &n
	return nil
}
