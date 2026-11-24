// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Command switches-k8s-helper is option (a) of the WI-23b decision testbed: it reads one file on stdin and decodes it
// with the real delivery tools, pinned in testbeds/go.mod, exactly as each delivery path would. It then extracts the
// flagd flag configs from the objects those tools produce (ConfigMap data values holding flagd JSON or YAML, and the
// spec.flagSpec.flags of an OpenFeature FeatureFlag) and writes one JSON Result to stdout.
//
// One invocation runs one reader (-reader), so a reader that crashes the process (kyaml recurses without end on an
// alias cycle) takes nothing else down, and the caller can apply its caps to each reader separately.
//
//	kubectl    kubectl apply -f: k8s.io/apimachinery NewYAMLOrJSONDecoder (sigs.k8s.io/yaml over go.yaml.in/yaml/v2) per document
//	kio        kustomize's kio.FromBytes (kyaml, yaml.v3) written back with kio.StringAll, then decoded as kubectl does
//	kustomize  kustomize build (krusty) of an in-memory kustomization that lists the file as a resource, AsYaml, decoded as kubectl does
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/kustomize/kyaml/kio"
	sigyaml "sigs.k8s.io/yaml"
)

const (
	maxInput    = 16 << 20
	maxFlags    = 200
	maxText     = 120
	maxItemsRec = 8
)

// Flag is one flagd flag as a reader delivers it.
type Flag struct {
	Name              string `json:"name"`
	State             string `json:"state"`
	DefaultVariant    string `json:"defaultVariant"`
	HasDefaultVariant bool   `json:"hasDefaultVariant"`
	// DefaultValue is the value of the default variant, as JSON, or null when there is none.
	DefaultValue json.RawMessage `json:"defaultValue"`
	Targeting    bool            `json:"targeting"`
	Source       string          `json:"source"`
}

// Result is what one reader delivers for the file.
type Result struct {
	Reader  string `json:"reader"`
	Objects int    `json:"objects"`
	Flags   []Flag `json:"flags"`
	// Error is the reader's refusal. Flags found before it are still listed: kubectl applies the objects it
	// decoded before the failing document.
	Error     string `json:"error,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

func main() {
	reader := flag.String("reader", "kubectl", "kubectl | kio | kustomize")
	flag.Parse()
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxInput+1))
	if err != nil || len(data) > maxInput {
		fmt.Fprintln(os.Stderr, "switches-k8s-helper: input unreadable or over 16 MiB")
		os.Exit(2)
	}
	res := Result{Reader: *reader, Flags: []Flag{}}
	var objs []map[string]any
	switch *reader {
	case "kubectl":
		objs, err = decode(data)
	case "kio":
		objs, err = viaKio(data)
	case "kustomize":
		objs, err = viaKrusty(data)
	default:
		fmt.Fprintln(os.Stderr, "switches-k8s-helper: unknown reader")
		os.Exit(2)
	}
	if err != nil {
		res.Error = clip(err.Error())
	}
	res.Objects = len(objs)
	for _, o := range objs {
		extract(o, 0, &res)
	}
	enc := json.NewEncoder(os.Stdout)
	if err := enc.Encode(res); err != nil {
		os.Exit(2)
	}
}

func clip(s string) string {
	if len(s) > 4*maxText {
		return s[:4*maxText] + "..."
	}
	return s
}

// decode runs kubectl's StreamVisitor decode loop (k8s.io/cli-runtime pkg/resource/visitor.go): one object per
// document, each converted by sigs.k8s.io/yaml. The objects before a failing document are returned with its error.
func decode(data []byte) ([]map[string]any, error) {
	var out []map[string]any
	d := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return out, err
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			continue // a non-object document: kubectl rejects it later, and it holds no flag
		}
		out = append(out, m)
	}
}

func viaKio(data []byte) ([]map[string]any, error) {
	nodes, err := kio.FromBytes(data)
	if err != nil {
		return nil, err
	}
	s, err := kio.StringAll(nodes)
	if err != nil {
		return nil, err
	}
	return decode([]byte(s))
}

func viaKrusty(data []byte) ([]map[string]any, error) {
	fs := filesys.MakeFsInMemory()
	_ = fs.WriteFile("/app/res.yaml", data)
	_ = fs.WriteFile("/app/kustomization.yaml", []byte("resources:\n- res.yaml\n"))
	m, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(fs, "/app")
	if err != nil {
		return nil, err
	}
	out, err := m.AsYaml()
	if err != nil {
		return nil, err
	}
	return decode(bytes.Clone(out))
}

// extract finds flagd flags in one object: ConfigMap data values, FeatureFlag spec.flagSpec.flags, and the same in the
// items of any list, which kubectl flattens.
func extract(o map[string]any, depth int, res *Result) {
	if depth > maxItemsRec {
		return
	}
	if items, ok := o["items"].([]any); ok {
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				extract(m, depth+1, res)
			}
		}
	}
	kind, _ := o["kind"].(string)
	switch kind {
	case "ConfigMap":
		data, _ := o["data"].(map[string]any)
		for k, v := range data {
			s, ok := v.(string)
			if !ok {
				continue
			}
			var doc map[string]any
			if json.Unmarshal([]byte(s), &doc) != nil {
				if !strings.HasSuffix(k, ".yaml") && !strings.HasSuffix(k, ".yml") {
					continue
				}
				if sigyaml.Unmarshal([]byte(s), &doc) != nil {
					continue
				}
			}
			addFlags(flagsOf(doc), "ConfigMap data["+k+"]", res)
		}
	case "FeatureFlag":
		spec, _ := o["spec"].(map[string]any)
		fs, _ := spec["flagSpec"].(map[string]any)
		addFlags(flagsOf(fs), "FeatureFlag spec.flagSpec", res)
	}
}

// flagsOf returns the "flags" object of a flagd document, matched case-insensitively as encoding/json does.
func flagsOf(doc map[string]any) map[string]any {
	for k, v := range doc {
		if strings.EqualFold(k, "flags") {
			m, _ := v.(map[string]any)
			return m
		}
	}
	return nil
}

func addFlags(flags map[string]any, src string, res *Result) {
	for name, v := range flags {
		if len(res.Flags) >= maxFlags {
			res.Truncated = true
			return
		}
		f, _ := v.(map[string]any)
		fl := Flag{Name: clip(name), Source: src, DefaultValue: json.RawMessage("null")}
		if s, ok := f["state"]; ok {
			fl.State = fmt.Sprint(s)
		}
		_, hasTargeting := f["targeting"]
		fl.Targeting = hasTargeting
		if dv, ok := f["defaultVariant"]; ok && dv != nil {
			// A YAML 1.1 reader turns an unquoted on into the boolean true, so a non-string is shown as its JSON text.
			fl.HasDefaultVariant = true
			fl.DefaultVariant = clip(fmt.Sprint(dv))
			variants, _ := f["variants"].(map[string]any)
			if val, ok := variants[fl.DefaultVariant]; ok {
				if b, err := json.Marshal(val); err == nil {
					fl.DefaultValue = clipJSON(b)
				}
			}
		}
		res.Flags = append(res.Flags, fl)
	}
}

func clipJSON(b []byte) json.RawMessage {
	if len(b) > 4*maxText {
		return json.RawMessage(`"(large value)"`)
	}
	return b
}
