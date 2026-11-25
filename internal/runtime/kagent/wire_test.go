// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package kagent

import (
	"bufio"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

var (
	update    = flag.Bool("update", false, "regenerate testdata/kagent-v1-fields.golden from -kagent-src")
	kagentSrc = flag.String("kagent-src", "", "with -update: the api/gen/kagent/api/v1 directory of the pinned kagent module")
)

const (
	goldenPath = "testdata/kagent-v1-fields.golden"
	pinned     = "github.com/kagent-dev/kagent/go@v0.0.0-20261120214327-dedcef228d06"
)

// sourceFiles are the generated files the adapter's mirror is taken from.
var sourceFiles = []string{"sessions.pb.go", "agent_identity.pb.go", "agents.pb.go", "harnesses.pb.go", "system.pb.go", "common.pb.go"}

// extractFields returns the sorted "Message.field_name" lines of the struct tags of the generated files in dir.
func extractFields(dir string) ([]string, error) {
	var out []string
	fset := token.NewFileSet()
	for _, name := range sourceFiles {
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			return nil, err
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					out = append(out, structFields(ts)...)
				}
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// structFields returns the "Message.field_name" lines of one struct type, from its protobuf tags.
func structFields(ts *ast.TypeSpec) []string {
	st, ok := ts.Type.(*ast.StructType)
	if !ok {
		return nil
	}
	var out []string
	for _, field := range st.Fields.List {
		if field.Tag == nil {
			continue
		}
		tag := reflect.StructTag(strings.Trim(field.Tag.Value, "`")).Get("protobuf")
		for _, part := range strings.Split(tag, ",") {
			if n, ok := strings.CutPrefix(part, "name="); ok {
				out = append(out, ts.Name.Name+"."+n)
			}
		}
	}
	return out
}

func readGolden(t *testing.T) map[string]bool {
	t.Helper()
	f, err := os.Open(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := sc.Text(); line != "" && !strings.HasPrefix(line, "#") {
			got[line] = true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// mirrored is every proto field api.go mirrors, by message. Add a field to api.go and its line here: a field that is
// not in the pinned wire fails the test.
var mirrored = map[string][]string{
	"ResourceReference":            {"namespace", "name"},
	"StructuredObject":             {"api_version", "kind", "value"},
	"AgentProvenance":              {"ref", "uid"},
	"Session":                      {"id", "agent", "prepared_revision", "state"},
	"CreateSessionRequest":         {"agent", "request_id", "name"},
	"CreateSessionResponse":        {"session"},
	"DeleteSessionRequest":         {"session_id", "force"},
	"AgentIdentity":                {"namespace", "name", "uid"},
	"ResolveAgentIdentityResponse": {"agent", "session_id", "runtime_revision"},
	"Agent":                        {"ref", "resource"},
	"GetAgentRequest":              {"ref"},
	"GetAgentResponse":             {"agent"},
	"Harness":                      {"ref", "resource", "runtime", "workload_image"},
	"ListHarnessesRequest":         {"namespace"},
	"ListHarnessesResponse":        {"harnesses"},
	"SubstrateWorkerPool":          {"ref", "resource"},
	"ListWorkerPoolsRequest":       {"namespace"},
	"ListWorkerPoolsResponse":      {"worker_pools"},
}

func TestAPIMirror_MatchesPinnedKagentWire(t *testing.T) { // RUN-8
	if *update {
		if *kagentSrc == "" {
			t.Fatal("-update needs -kagent-src=<dir of the pinned module's api/gen/kagent/api/v1>")
		}
		fields, err := extractFields(*kagentSrc)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "# Fields of the kagent.api.v1 messages the adapter mirrors, from the protobuf struct tags of %s\n", strings.Join(sourceFiles, ", "))
		fmt.Fprintf(&b, "# in %s.\n", pinned)
		b.WriteString("# Generated: go test ./internal/runtime/kagent -run APIMirror -update -kagent-src=<module>/api/gen/kagent/api/v1\n")
		for _, f := range fields {
			b.WriteString(f + "\n")
		}
		if err := os.WriteFile(goldenPath, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	golden := readGolden(t)
	if len(golden) == 0 {
		t.Fatal("the golden file is empty")
	}
	for _, f := range missingFields(mirrored, golden) {
		t.Errorf("api.go mirrors %s, which the pinned kagent wire does not have", f)
	}
}

// missingFields returns the "Message.field" of table that golden lacks, sorted.
func missingFields(table map[string][]string, golden map[string]bool) []string {
	var out []string
	for msg, fields := range table {
		for _, f := range fields {
			if !golden[msg+"."+f] {
				out = append(out, msg+"."+f)
			}
		}
	}
	slices.Sort(out)
	return out
}
