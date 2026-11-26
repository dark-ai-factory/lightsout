// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

const schemaURL = "urn:lightsout:deployment:v1alpha1"

// MaxFileSize is the largest accepted deployment manifest, in bytes. The size cap is checked before decoding.
const MaxFileSize = 2 << 20

func yamlLimits() yamlsafe.Limits {
	return yamlsafe.Limits{MaxBytes: MaxFileSize, MaxDepth: 8, MaxNodes: 100_000, Name: "deployment manifest"}
}

//go:embed schema/v1alpha1.json
var schemaJSON []byte

// SchemaJSON returns a copy of the embedded v1alpha1 JSON Schema.
func SchemaJSON() []byte { return slices.Clone(schemaJSON) }

// noLoader refuses every external reference, so validation never reads files or the network.
type noLoader struct{}

func (noLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema reference %q is not allowed", url)
}

func compileSchema() (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		return nil, fmt.Errorf("decode embedded deployment schema: %w", err)
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(noLoader{})
	if err = c.AddResource(schemaURL, doc); err != nil {
		return nil, fmt.Errorf("add deployment schema: %w", err)
	}
	sch, err := c.Compile(schemaURL)
	if err != nil {
		return nil, fmt.Errorf("compile deployment schema: %w", err)
	}
	return sch, nil
}

// document is the manifest file as decoded.
type document struct {
	APIVersion    string `json:"apiVersion"`
	Kind          string `json:"kind"`
	Mode          string `json:"mode"`
	Prerequisites struct {
		Kubernetes struct {
			MinVersion string `json:"minVersion"`
			MaxVersion string `json:"maxVersion"`
		} `json:"kubernetes"`
		APIs []API `json:"apis"`
	} `json:"prerequisites"`
	Sandbox struct {
		Classes []struct {
			Name             string `json:"name"`
			RuntimeClassName string `json:"runtimeClassName"`
			Handler          string `json:"handler"`
			RequiresKVM      *bool  `json:"requiresKVM"`
		} `json:"classes"`
		WorkerPools []string `json:"workerPools"`
	} `json:"sandbox"`
	Components []componentDoc `json:"components"`
}

// componentDoc is one entry of components as decoded.
type componentDoc struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version"`
	File    string `json:"file"`
	Service string `json:"service"`
	Digest  string `json:"digest"`
	Size    int64  `json:"size"`
}

// Parse parses and validates a deployment manifest. Untrusted bytes go through yamlsafe, then the schema, then a
// strict decode, then the semantic rules. Any problem returns a [*ValidationError] and no Manifest.
func Parse(data []byte) (*Manifest, error) {
	sch, err := compileSchema()
	if err != nil {
		return nil, fmt.Errorf("parse deployment manifest: %w", err)
	}
	value, yerr := yamlsafe.Decode(data, yamlLimits())
	if yerr != nil {
		return nil, newValidationError([]Problem{{Field: yerr.Path, Code: Code(yerr.Code), Message: yerr.Message}})
	}
	if verr := sch.Validate(value); verr != nil {
		var ve *jsonschema.ValidationError
		if !errors.As(verr, &ve) {
			return nil, newValidationError([]Problem{{Code: CodeSchema, Message: yamlsafe.Sanitize(verr.Error())}})
		}
		return nil, newValidationError(schemaProblems(ve))
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, newValidationError([]Problem{{Code: CodeSchema, Message: yamlsafe.Sanitize("re-encode deployment manifest: " + err.Error())}})
	}
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.DisallowUnknownFields()
	var doc document
	if derr := dec.Decode(&doc); derr != nil {
		return nil, newValidationError([]Problem{{Code: CodeSchema, Message: yamlsafe.Sanitize("decode deployment manifest: " + derr.Error())}})
	}
	m, problems := build(&doc)
	if len(problems) > 0 {
		return nil, newValidationError(problems)
	}
	sum := sha256.Sum256(data)
	m.digest = "sha256:" + hex.EncodeToString(sum[:])
	return m, nil
}

// schemaProblems flattens the leaves of a schema error into Problems.
func schemaProblems(verr *jsonschema.ValidationError) []Problem {
	printer := message.NewPrinter(language.English)
	var out []Problem
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) > 0 {
			for _, c := range e.Causes {
				walk(c)
			}
			return
		}
		if ap, ok := e.ErrorKind.(*kind.AdditionalProperties); ok {
			for _, prop := range ap.Properties {
				out = append(out, Problem{
					Field:   yamlsafe.Pointer(append(slices.Clone(e.InstanceLocation), prop)),
					Code:    CodeUnknownField,
					Message: "unknown field " + yamlsafe.Quote(prop),
				})
			}
			return
		}
		out = append(out, Problem{
			Field:   yamlsafe.Pointer(e.InstanceLocation),
			Code:    CodeSchema,
			Message: yamlsafe.Sanitize(e.ErrorKind.LocalizedString(printer)),
		})
	}
	walk(verr)
	return out
}

var (
	k8sVersionPattern = regexp.MustCompile(`^([1-9]\d*)\.(\d+)$`)
	commitPattern     = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

func parseK8sVersion(s string) Version {
	m := k8sVersionPattern.FindStringSubmatch(s)
	major, _ := strconv.Atoi(m[1]) // the schema bounded the digits
	minor, _ := strconv.Atoi(m[2])
	return Version{Major: major, Minor: minor}
}

// versionRequired are the kinds whose pins need a version.
func versionRequired() []string {
	return []string{KindHarness, KindTool, KindModelWeights, KindChart, KindAction, KindGitDependency}
}

// build applies the semantic rules to a decoded document.
func build(doc *document) (*Manifest, []Problem) {
	var c collector
	m := &Manifest{mode: Mode(doc.Mode)}

	m.kube.Min = parseK8sVersion(doc.Prerequisites.Kubernetes.MinVersion)
	if mx := doc.Prerequisites.Kubernetes.MaxVersion; mx != "" {
		v := parseK8sVersion(mx)
		m.kube.Max = &v
		if m.kube.Min.Compare(v) > 0 {
			c.addf(CodeInvalid, at("prerequisites", "kubernetes"), "minVersion %s is above maxVersion %s", m.kube.Min, v)
		}
	}

	seenAPI := map[API]bool{}
	for i, a := range doc.Prerequisites.APIs {
		if a.Group == "core" {
			c.addf(CodeInvalid, at("prerequisites", "apis", strconv.Itoa(i), "group"), `the core group is written as "", not "core"`)
		}
		if seenAPI[a] {
			c.addf(CodeDuplicate, at("prerequisites", "apis", strconv.Itoa(i)), "api %s/%s %s is listed twice", q(a.Group), q(a.Version), q(a.Resource))
		}
		seenAPI[a] = true
		m.apis = append(m.apis, a)
	}

	seenClass := map[string]bool{}
	seenRuntimeClass := map[string]bool{}
	for i, cl := range doc.Sandbox.Classes {
		base := at("sandbox", "classes", strconv.Itoa(i))
		if seenClass[cl.Name] {
			c.addf(CodeDuplicate, append(slices.Clone(base), "name"), "sandbox class %s is listed twice", q(cl.Name))
		}
		seenClass[cl.Name] = true
		// One RuntimeClass names one handler: two classes on it could not both be the sandbox their name claims (RUN-2).
		if seenRuntimeClass[cl.RuntimeClassName] {
			c.addf(CodeDuplicate, append(slices.Clone(base), "runtimeClassName"), "runtimeClassName %s is used by an earlier sandbox class", q(cl.RuntimeClassName))
		}
		seenRuntimeClass[cl.RuntimeClassName] = true
		switch {
		case cl.RequiresKVM == nil:
			c.addf(CodeMissing, append(slices.Clone(base), "requiresKVM"), "requiresKVM is required")
		case cl.Name == ClassMicroVM && !*cl.RequiresKVM:
			c.addf(CodeInvalid, append(slices.Clone(base), "requiresKVM"), "the microvm class needs /dev/kvm: requiresKVM must be true (RUN-2)")
		}
		if !SandboxHandler(cl.Name, cl.Handler) {
			c.addf(CodeUnsafeSandbox, append(slices.Clone(base), "handler"),
				"handler %s is not a sandbox handler of class %s: only runsc or gvisor (gvisor) and kata, kata-fc, kata-qemu, kata-clh, kata-dragonball, kata-qemu-tdx, kata-qemu-snp, kata-qemu-sev or kata-qemu-se (microvm) are accepted (RUN-2)", q(cl.Handler), q(cl.Name))
		}
		m.classes = append(m.classes, SandboxClass{Name: cl.Name, RuntimeClassName: cl.RuntimeClassName, Handler: cl.Handler, RequiresKVM: cl.RequiresKVM != nil && *cl.RequiresKVM})
	}

	seenPool := map[string]bool{}
	for i, p := range doc.Sandbox.WorkerPools {
		if seenPool[p] {
			c.addf(CodeDuplicate, at("sandbox", "workerPools", strconv.Itoa(i)), "worker pool %s is listed twice", q(p))
		}
		seenPool[p] = true
	}
	m.pools = slices.Clone(doc.Sandbox.WorkerPools)

	m.components = buildComponents(doc, &c)
	return m, c.problems
}

type componentKey struct{ kind, name, version, file, digest string }

// uniqueness tracks the components seen so far, for the duplicate rules.
type uniqueness struct {
	exact  map[componentKey]bool
	byKNV  map[[3]string]bool
	shards map[[2]string]*shardSet
}

// shardSet is the model-weights entries that share a name and version: how many there are and the files seen.
type shardSet struct {
	files map[string]bool
	n     int
}

func newUniqueness(docs []componentDoc) *uniqueness {
	u := &uniqueness{exact: map[componentKey]bool{}, byKNV: map[[3]string]bool{}, shards: map[[2]string]*shardSet{}}
	for _, d := range docs {
		if d.Kind != KindModelWeights {
			continue
		}
		k := [2]string{d.Name, d.Version}
		if u.shards[k] == nil {
			u.shards[k] = &shardSet{files: map[string]bool{}}
		}
		u.shards[k].n++
	}
	return u
}

// repeats reports whether d repeats an earlier entry, and records it.
func (u *uniqueness) repeats(d componentDoc) bool {
	key := componentKey{d.Kind, d.Name, d.Version, d.File, d.Digest}
	knv := [3]string{d.Kind, d.Name, d.Version}
	dup := false
	switch {
	case u.exact[key]:
		dup = true
	case d.Kind != KindImage && d.Kind != KindModelWeights && u.byKNV[knv]:
		dup = true
	case d.Kind == KindModelWeights:
		w := u.shards[[2]string{d.Name, d.Version}]
		if w.n > 1 && (d.File == "" || w.files[d.File]) {
			dup = true
		} else if d.File != "" {
			w.files[d.File] = true
		}
	}
	u.exact[key] = true
	u.byKNV[knv] = true
	return dup
}

// checkVersion applies the version rules of one component.
func checkVersion(c *collector, field func(string) []string, d componentDoc) {
	if d.Version == "" {
		if slices.Contains(versionRequired(), d.Kind) {
			c.addf(CodeMissing, field("version"), "a %s component needs a version", q(d.Kind))
		}
		return
	}
	switch {
	case d.Kind == KindAction || d.Kind == KindGitDependency:
		if !commitPattern.MatchString(d.Version) {
			c.addf(CodeInvalid, field("version"), "a %s version must be a full commit ID (40 or 64 lowercase hex digits), not %s", q(d.Kind), q(d.Version))
		}
	case install.Floating(d.Version, d.Kind != KindModelWeights):
		c.addf(CodeFloating, field("version"), "%s is a floating version, pin an exact one (RUN-6)", q(d.Version))
	}
}

// checkFileAndService applies the rules of the kind-specific fields.
func checkFileAndService(c *collector, field func(string) []string, d componentDoc) {
	if d.File != "" {
		if d.Kind != KindModelWeights {
			c.addf(CodeInvalid, field("file"), "file is allowed only on model-weights components")
		}
		for seg := range strings.SplitSeq(d.File, "/") {
			if seg == "" || seg == "." || seg == ".." {
				c.addf(CodeInvalid, field("file"), "file %s must not have an empty, . or .. path segment", q(d.File))
				break
			}
		}
	}
	if d.Service != "" && d.Kind != KindImage {
		c.addf(CodeInvalid, field("service"), "service is allowed only on image components")
	}
}

func buildComponents(doc *document, c *collector) []Component {
	out := make([]Component, 0, len(doc.Components))
	uniq := newUniqueness(doc.Components)
	for i, d := range doc.Components {
		idx := strconv.Itoa(i)
		field := func(name string) []string { return at("components", idx, name) }
		out = append(out, Component{Kind: d.Kind, Name: d.Name, Version: d.Version, File: d.File, Service: d.Service, Digest: d.Digest, Size: d.Size, Index: i})
		checkVersion(c, field, d)
		checkFileAndService(c, field, d)
		if uniq.repeats(d) {
			c.addf(CodeDuplicate, at("components", idx), "component %s %s %s repeats an earlier entry: each pin must be listed once (model-weights shards need distinct files)", q(d.Kind), q(d.Name), q(d.Version))
		}
	}
	slices.SortFunc(out, func(a, b Component) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version),
			cmp.Compare(a.File, b.File), cmp.Compare(a.Digest, b.Digest), cmp.Compare(a.Index, b.Index))
	})
	return out
}
