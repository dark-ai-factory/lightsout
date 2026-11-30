// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"strings"
	"testing"
	"testing/fstest"
)

const goodYAML = `apiVersion: factory/v1alpha1
kind: AgentTemplate
name: demo
version: 1.0.0
stage: intake
canBlock: false
class: agent
permissions: ["repo:read"]
instructions: demo.md
`

func mapFS(yaml, md string) fstest.MapFS {
	return fstest.MapFS{"demo.yaml": {Data: []byte(yaml)}, "demo.md": {Data: []byte(md)}}
}

func TestCatalog_StrictTemplateParsing(t *testing.T) { // SEC-1
	t.Parallel()
	if _, err := load(mapFS(goodYAML, "Be a demo.\n")); err != nil {
		t.Fatalf("the baseline template is rejected: %v", err)
	}
	tests := map[string]struct {
		yaml, md string
		want     string
	}{
		"unknown field":        {goodYAML + "extra: 1\n", "x\n", "decode fields"},
		"floating version":     {strings.Replace(goodYAML, "version: 1.0.0", `version: latest`, 1), "x\n", "floating"},
		"empty version":        {strings.Replace(goodYAML, "version: 1.0.0", `version: ""`, 1), "x\n", "floating"},
		"unknown permission":   {strings.Replace(goodYAML, `"repo:read"`, `"repo:admin"`, 1), "x\n", "vocabulary"},
		"duplicate permission": {strings.Replace(goodYAML, `["repo:read"]`, `["repo:read", "repo:read"]`, 1), "x\n", "twice"},
		"no permissions":       {strings.Replace(goodYAML, `["repo:read"]`, `[]`, 1), "x\n", "permissions"},
		"bad name":             {strings.Replace(goodYAML, "name: demo", "name: Demo", 1), "x\n", "name must match"},
		"wrong apiVersion":     {strings.Replace(goodYAML, "factory/v1alpha1", "factory/v2", 1), "x\n", "apiVersion"},
		"wrong kind":           {strings.Replace(goodYAML, "AgentTemplate", "Install", 1), "x\n", "kind"},
		"unknown stage":        {strings.Replace(goodYAML, "stage: intake", "stage: lunch", 1), "x\n", "stage"},
		"unknown class":        {strings.Replace(goodYAML, "class: agent", "class: boss", 1), "x\n", "class"},
		"missing canBlock":     {strings.Replace(goodYAML, "canBlock: false\n", "", 1), "x\n", "canBlock"},
		"path in instructions": {strings.Replace(goodYAML, "demo.md", "../demo.md", 1), "x\n", "instructions"},
		"carriage return":      {goodYAML, "line one\r\nline two\r\n", "carriage return"},
		"nul byte":             {goodYAML, "a\x00b\n", "NUL"},
		"invalid utf-8":        {goodYAML, "a\xffb\n", "UTF-8"},
		"empty instructions":   {goodYAML, " \n\n", "empty"},
		"oversize":             {goodYAML, strings.Repeat("x", maxInstructionsBytes+1), "limit"},
		"file name mismatch":   {strings.Replace(goodYAML, "name: demo", "name: other", 1), "x\n", "must be named"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fsys := mapFS(tt.yaml, tt.md)
			if name == "path in instructions" {
				fsys["../demo.md"] = &fstest.MapFile{Data: []byte("x\n")}
			}
			_, err := load(fsys)
			if err == nil {
				t.Fatal("load accepted the template")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}

func TestCatalog_DuplicateNameRefused(t *testing.T) { // SEC-1
	t.Parallel()
	fsys := mapFS(goodYAML, "x\n")
	fsys["demo2.yaml"] = &fstest.MapFile{Data: []byte(goodYAML)}
	if _, err := load(fsys); err == nil {
		t.Error("load accepted two files for one template name")
	}
}

func TestCatalog_BlobDependsOnEveryField(t *testing.T) { // NFR-2
	t.Parallel()
	base, err := load(mapFS(goodYAML, "x\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := base.Templates()[0].Digest()
	for name, fsys := range map[string]fstest.MapFS{
		"instructions": mapFS(goodYAML, "y\n"),
		"version":      mapFS(strings.Replace(goodYAML, "1.0.0", "1.0.1", 1), "x\n"),
		"canBlock":     mapFS(strings.Replace(goodYAML, "canBlock: false", "canBlock: true", 1), "x\n"),
		"permissions":  mapFS(strings.Replace(goodYAML, `["repo:read"]`, `["repo:read", "issues:read"]`, 1), "x\n"),
		"stage":        mapFS(strings.Replace(goodYAML, "intake", "verify", 1), "x\n"),
		"class":        mapFS(strings.Replace(goodYAML, "class: agent", "class: core-reviewer", 1), "x\n"),
	} {
		c, err := load(fsys)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := c.Templates()[0].Digest(); got == want {
			t.Errorf("changing %s left the digest unchanged", name)
		}
	}
}

func TestCatalog_PermissionOrderDoesNotChangeDigest(t *testing.T) { // NFR-2
	t.Parallel()
	a, _ := load(mapFS(strings.Replace(goodYAML, `["repo:read"]`, `["repo:read", "issues:read"]`, 1), "x\n"))
	b, _ := load(mapFS(strings.Replace(goodYAML, `["repo:read"]`, `["issues:read", "repo:read"]`, 1), "x\n"))
	if a == nil || b == nil || a.Templates()[0].Digest() != b.Templates()[0].Digest() {
		t.Error("the digest depends on the order the permissions are listed in")
	}
}
