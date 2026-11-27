// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package secregress_test

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/elliott-davis/lightsout/internal/install"
)

const (
	installID   = "sec11-inst"
	hintInstall = "gh-inst-9" // the installation the webhook hints name
	installRev1 = "1111111111111111111111111111111111111111"
	installRev2 = "2222222222222222222222222222222222222222"
	fixturePath = "../install/testdata/valid.yaml"
)

// installConfig is the install fixture with its own install ID, forge "fake", the given admins and a halt control issue.
// Each replacement must match exactly once, so a change to the fixture fails loudly instead of silently.
func installConfig(t *testing.T, revision string, admins []string, ctlRepo string, ctlNumber int) *install.Config {
	t.Helper()
	data, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	var list strings.Builder
	for _, a := range admins {
		list.WriteString("  - { forge: fake, id: \"" + a + "\" }\n")
	}
	section := "halt: { controlIssue: { repo: \"" + ctlRepo + "\", number: " + strconv.Itoa(ctlNumber) + " } }\ncontractDefaults:"
	for _, r := range [][2]string{
		{"installation: { id: \"inst-1\", forge: github }", "installation: { id: \"" + installID + "\", forge: fake }"},
		{"members: [{ forge: github, id: \"111\" }, { forge: github, id: \"222\" }]", "members: [{ forge: fake, id: \"111\" }, { forge: fake, id: \"222\" }]"},
		{"admins:\n  - { forge: github, id: \"12345\" }\n", "admins:\n" + list.String()},
		{"github:team:9876", "fake:team:9876"},
		{"contractDefaults:", section},
	} {
		if strings.Count(doc, r[0]) != 1 {
			t.Fatalf("the install fixture changed: %q occurs %d times", r[0], strings.Count(doc, r[0]))
		}
		doc = strings.Replace(doc, r[0], r[1], 1)
	}
	cfg, err := install.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse install fixture: %v", err)
	}
	cfg, err = cfg.WithRevision(revision)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// installSource is a switchable install source: what halt and the owner verb read at every execution.
type installSource struct {
	mu  sync.Mutex
	cfg *install.Config
	err error
}

func (s *installSource) Current(context.Context) (*install.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, s.err
}

func (s *installSource) set(cfg *install.Config, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg, s.err = cfg, err
}
