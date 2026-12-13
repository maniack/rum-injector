// Package config holds the injection policy: which hosts are instrumented and
// with which per-host settings.
package config

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// HostOverride tweaks the defaults for one hostname. Nil fields inherit.
type HostOverride struct {
	FullFaro      *bool    `json:"fullFaro,omitempty"`
	SamplePercent *int     `json:"samplePercent,omitempty"`
	ExcludePaths  []string `json:"excludePaths,omitempty"`
}

// File is the optional YAML config file.
type File struct {
	// Hosts overrides per hostname (lowercase, no port).
	Hosts map[string]HostOverride `json:"hosts,omitempty"`
}

// Policy is the resolved, immutable injection policy.
type Policy struct {
	all       bool
	enabled   map[string]bool
	defaults  Host
	overrides map[string]HostOverride
}

// Host is the effective config for one hostname.
type Host struct {
	FullFaro      bool
	SamplePercent int
	ExcludePaths  []string
}

// LoadFile reads the YAML config; an empty path yields an empty config.
func LoadFile(path string) (File, error) {
	var f File
	if path == "" {
		return f, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	if err := yaml.UnmarshalStrict(b, &f); err != nil {
		return f, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// NewPolicy validates and resolves the policy. hosts is the comma-separated
// canary list, or "*" for every host.
func NewPolicy(hosts string, fullFaro bool, samplePercent int, f File) (*Policy, error) {
	if samplePercent < 0 || samplePercent > 100 {
		return nil, fmt.Errorf("sample percent %d out of 0..100", samplePercent)
	}
	p := &Policy{
		enabled:   map[string]bool{},
		defaults:  Host{FullFaro: fullFaro, SamplePercent: samplePercent},
		overrides: map[string]HostOverride{},
	}
	for _, h := range strings.Split(hosts, ",") {
		h = strings.ToLower(strings.TrimSpace(h))
		switch {
		case h == "":
		case h == "*":
			p.all = true
		default:
			p.enabled[h] = true
		}
	}
	if !p.all && len(p.enabled) == 0 {
		return nil, fmt.Errorf("no hosts enabled: set --hosts to a list or \"*\"")
	}
	for name, o := range f.Hosts {
		if o.SamplePercent != nil && (*o.SamplePercent < 0 || *o.SamplePercent > 100) {
			return nil, fmt.Errorf("hosts.%s.samplePercent %d out of 0..100", name, *o.SamplePercent)
		}
		for _, e := range o.ExcludePaths {
			if !strings.HasPrefix(e, "/") {
				return nil, fmt.Errorf("hosts.%s.excludePaths: %q must start with /", name, e)
			}
		}
		p.overrides[strings.ToLower(name)] = o
	}
	return p, nil
}

// Enabled reports whether host is instrumented at all.
func (p *Policy) Enabled(host string) bool { return p.all || p.enabled[host] }

// For returns the effective settings for host.
func (p *Policy) For(host string) Host {
	h := p.defaults
	if o, ok := p.overrides[host]; ok {
		if o.FullFaro != nil {
			h.FullFaro = *o.FullFaro
		}
		if o.SamplePercent != nil {
			h.SamplePercent = *o.SamplePercent
		}
		h.ExcludePaths = slices.Clone(o.ExcludePaths)
	}
	return h
}

// Excluded reports whether path is under one of the host's excluded prefixes.
func (h Host) Excluded(path string) bool {
	for _, e := range h.ExcludePaths {
		if strings.HasPrefix(path, e) {
			return true
		}
	}
	return false
}
