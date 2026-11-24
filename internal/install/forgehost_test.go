// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install_test

import "testing"

func TestConfig_IsForgeHost(t *testing.T) {
	t.Parallel()
	valid := validYAML(t)
	cfg := mustParse(t, replaceOnce(t, valid, `installation: { id: "inst-1", forge: github }`,
		`installation: { id: "inst-1", forge: github, forgeHosts: ["git.corp.example:443"] }`))
	tests := map[string]struct {
		hostPort string
		want     bool
	}{
		"public GitHub host":             {"api.github.com", true},
		"public GitHub host with a port": {"api.github.com:443", true},
		"listed host without a port":     {"git.corp.example", true},
		"listed host with its port":      {"git.corp.example:443", true},
		"listed host with another port":  {"git.corp.example:8443", true},
		"unlisted host":                  {"elsewhere.example", false},
		"unlisted host with a port":      {"elsewhere.example:443", false},
		"look-alike of a public host":    {"api.github.com.evil.example", false},
		"empty":                          {"", false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := cfg.IsForgeHost(tc.hostPort); got != tc.want {
				t.Errorf("IsForgeHost(%q) = %v, want %v", tc.hostPort, got, tc.want)
			}
		})
	}
	// Without forgeHosts, only the public GitHub hosts are the forge.
	plain := mustParse(t, valid)
	if plain.IsForgeHost("git.corp.example:443") || !plain.IsForgeHost("github.com") {
		t.Error("a config without forgeHosts must accept only public GitHub hosts")
	}
}
