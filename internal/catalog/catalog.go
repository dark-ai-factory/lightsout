// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

//go:embed templates
var templatesFS embed.FS

// Template format.
const (
	// APIVersion is the only supported apiVersion of a template.
	APIVersion = "factory/v1alpha1"
	// Kind is the only supported kind of a template.
	Kind = "AgentTemplate"

	maxInstructionsBytes = 256 << 10
	maxTemplateFileBytes = 64 << 10
	maxTemplates         = 64
)

// Stages of a template.
const (
	StageIntake     = "intake"
	StageVerify     = "verify"
	StageUnion      = "union"
	StageOnboarding = "onboarding"
)

// Classes of a template.
const (
	ClassAgent              = "agent"
	ClassCoreReviewer       = "core-reviewer"
	ClassSpecialistReviewer = "specialist-reviewer"
)

// Names of the templates the launcher's rules refer to.
const (
	NamePRReviewer         = "pr-reviewer"
	NameSecurityReviewer   = "security-reviewer"
	NameSpecialistReviewer = "specialist-reviewer"
)

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// Template is one agent template. The zero value is not a template. Every accessor returns a copy, and a Template is
// cheap to pass around: it is a handle to immutable data.
type Template struct{ d *templateData }

type templateData struct {
	name, version, stage, class string
	canBlock                    bool
	permissions                 []string // sorted
	instructions                string
	blob                        []byte
	digest                      string
}

// Name returns the template's name.
func (t Template) Name() string {
	if t.d == nil {
		return ""
	}
	return t.d.name
}

// Version returns the template's version.
func (t Template) Version() string {
	if t.d == nil {
		return ""
	}
	return t.d.version
}

// Stage returns the pipeline stage the role works in.
func (t Template) Stage() string {
	if t.d == nil {
		return ""
	}
	return t.d.stage
}

// CanBlock reports whether a role on this template may block a change.
func (t Template) CanBlock() bool { return t.d != nil && t.d.canBlock }

// Class returns the class: agent, core-reviewer or specialist-reviewer.
func (t Template) Class() string {
	if t.d == nil {
		return ""
	}
	return t.d.class
}

// Permissions returns the most a role on this template may hold, sorted.
func (t Template) Permissions() []string {
	if t.d == nil {
		return nil
	}
	return slices.Clone(t.d.permissions)
}

// Instructions returns the instructions text the launcher gives every session on this template.
func (t Template) Instructions() []byte {
	if t.d == nil {
		return nil
	}
	return []byte(t.d.instructions)
}

// Blob returns the canonical blob the digest covers.
func (t Template) Blob() []byte {
	if t.d == nil {
		return nil
	}
	return slices.Clone(t.d.blob)
}

// Digest returns "sha256:" and the hex SHA-256 of the blob: the value an install config pins.
func (t Template) Digest() string {
	if t.d == nil {
		return ""
	}
	return t.d.digest
}

// Catalog is a set of templates. It is immutable and safe for concurrent use.
type Catalog struct {
	sorted   []Template
	byDigest map[string]Template
}

// Source finds a template by digest. Implementations must return only a template whose Digest equals the argument:
// callers verify it anyway and treat a different template as untrusted (NFR-2, SEC-9).
type Source interface {
	Template(digest string) (Template, bool)
}

// New returns the catalog of the embedded templates.
func New() (*Catalog, error) {
	sub, err := fs.Sub(templatesFS, "templates")
	if err != nil {
		return nil, fmt.Errorf("open embedded templates: %w", err)
	}
	return load(sub)
}

// load parses every *.yaml file of fsys as a template.
func load(fsys fs.FS) (*Catalog, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("read templates: %w", err)
	}
	c := &Catalog{byDigest: map[string]Template{}}
	names := map[string]bool{}
	for _, e := range entries {
		file := e.Name()
		if e.IsDir() || !strings.HasSuffix(file, ".yaml") {
			continue
		}
		if len(names) >= maxTemplates {
			return nil, fmt.Errorf("catalog has more than %d templates", maxTemplates)
		}
		t, perr := parseTemplate(fsys, file)
		if perr != nil {
			return nil, fmt.Errorf("template %s: %w", yamlsafe.Quote(file), perr)
		}
		if file != t.Name()+".yaml" {
			return nil, fmt.Errorf("template %s: the file must be named %s.yaml", yamlsafe.Quote(file), t.Name())
		}
		if names[t.Name()] {
			return nil, fmt.Errorf("template name %s is used twice", yamlsafe.Quote(t.Name()))
		}
		names[t.Name()] = true
		c.sorted = append(c.sorted, t)
		c.byDigest[t.Digest()] = t
	}
	slices.SortFunc(c.sorted, func(a, b Template) int { return strings.Compare(a.Name(), b.Name()) })
	return c, nil
}

// templateDoc is a template file as decoded.
type templateDoc struct {
	APIVersion   string   `json:"apiVersion"`
	Kind         string   `json:"kind"`
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Stage        string   `json:"stage"`
	CanBlock     *bool    `json:"canBlock"`
	Class        string   `json:"class"`
	Permissions  []string `json:"permissions"`
	Instructions string   `json:"instructions"`
}

func parseTemplate(fsys fs.FS, file string) (Template, error) {
	data, err := fs.ReadFile(fsys, file)
	if err != nil {
		return Template{}, fmt.Errorf("read: %w", err)
	}
	value, yerr := yamlsafe.Decode(data, yamlsafe.Limits{MaxBytes: maxTemplateFileBytes, MaxDepth: 6, MaxNodes: 1000, Name: "template"})
	if yerr != nil {
		return Template{}, fmt.Errorf("decode: %s", yerr.Message)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return Template{}, fmt.Errorf("re-encode: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.DisallowUnknownFields()
	var doc templateDoc
	if err = dec.Decode(&doc); err != nil {
		return Template{}, fmt.Errorf("decode fields: %s", yamlsafe.Sanitize(err.Error()))
	}
	if _, err = dec.Token(); !errors.Is(err, io.EOF) {
		return Template{}, errors.New("unexpected data after the template")
	}
	if cerr := checkDoc(&doc); cerr != nil {
		return Template{}, cerr
	}
	text, err := readInstructions(fsys, doc.Instructions)
	if err != nil {
		return Template{}, err
	}
	d := &templateData{
		name: doc.Name, version: doc.Version, stage: doc.Stage, canBlock: *doc.CanBlock, class: doc.Class,
		permissions: slices.Sorted(slices.Values(doc.Permissions)), instructions: text,
	}
	d.blob = encodeBlob(d)
	sum := sha256.Sum256(d.blob)
	d.digest = "sha256:" + hex.EncodeToString(sum[:])
	return Template{d: d}, nil
}

func checkDoc(doc *templateDoc) error {
	switch {
	case doc.APIVersion != APIVersion:
		return fmt.Errorf("apiVersion must be %s", APIVersion)
	case doc.Kind != Kind:
		return fmt.Errorf("kind must be %s", Kind)
	case !namePattern.MatchString(doc.Name):
		return errors.New("name must match [a-z][a-z0-9-]{0,63}")
	case doc.Version == "" || len(doc.Version) > 64 || install.Floating(doc.Version, true):
		return fmt.Errorf("version %s is empty or floating: pin an exact version", yamlsafe.Quote(doc.Version))
	case !slices.Contains([]string{StageIntake, StageVerify, StageUnion, StageOnboarding}, doc.Stage):
		return fmt.Errorf("stage %s is unknown", yamlsafe.Quote(doc.Stage))
	case doc.CanBlock == nil:
		return errors.New("canBlock is required")
	case !slices.Contains([]string{ClassAgent, ClassCoreReviewer, ClassSpecialistReviewer}, doc.Class):
		return fmt.Errorf("class %s is unknown", yamlsafe.Quote(doc.Class))
	case len(doc.Permissions) == 0 || len(doc.Permissions) > 16:
		return errors.New("permissions must list 1 to 16 entries")
	}
	vocab := install.ToolPermissions()
	seen := map[string]bool{}
	for _, p := range doc.Permissions {
		if !slices.Contains(vocab, p) {
			return fmt.Errorf("permission %s is not in the install vocabulary", yamlsafe.Quote(p))
		}
		if seen[p] {
			return fmt.Errorf("permission %s is listed twice", yamlsafe.Quote(p))
		}
		seen[p] = true
	}
	return nil
}

func readInstructions(fsys fs.FS, name string) (string, error) {
	if name == "" || path.Base(name) != name || !strings.HasSuffix(name, ".md") || name == ".md" {
		return "", fmt.Errorf("instructions %s must be the name of a .md file next to the template", yamlsafe.Quote(name))
	}
	data, err := fs.ReadFile(fsys, name)
	switch {
	case err != nil:
		return "", fmt.Errorf("read instructions %s: %w", yamlsafe.Quote(name), err)
	case len(bytes.TrimSpace(data)) == 0:
		return "", fmt.Errorf("instructions %s are empty", yamlsafe.Quote(name))
	case len(data) > maxInstructionsBytes:
		return "", fmt.Errorf("instructions %s are %d bytes, limit is %d", yamlsafe.Quote(name), len(data), maxInstructionsBytes)
	case !utf8.Valid(data):
		return "", fmt.Errorf("instructions %s are not valid UTF-8", yamlsafe.Quote(name))
	case bytes.IndexByte(data, 0) >= 0:
		return "", fmt.Errorf("instructions %s contain a NUL byte", yamlsafe.Quote(name))
	case bytes.IndexByte(data, '\r') >= 0:
		return "", fmt.Errorf("instructions %s contain a carriage return", yamlsafe.Quote(name))
	}
	return string(data), nil
}

// encodeBlob returns the canonical blob of t: compact JSON with the fields in a fixed order, no HTML escaping and no
// trailing newline.
func encodeBlob(t *templateData) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(struct {
		APIVersion   string   `json:"apiVersion"`
		Kind         string   `json:"kind"`
		Name         string   `json:"name"`
		Version      string   `json:"version"`
		Stage        string   `json:"stage"`
		CanBlock     bool     `json:"canBlock"`
		Class        string   `json:"class"`
		Permissions  []string `json:"permissions"`
		Instructions string   `json:"instructions"`
	}{APIVersion, Kind, t.name, t.version, t.stage, t.canBlock, t.class, t.permissions, t.instructions})
	if err != nil {
		panic("catalog: marshal template blob: " + err.Error()) // cannot happen: only strings and a bool
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// Template returns the template whose digest is digest. It implements [Source].
func (c *Catalog) Template(digest string) (Template, bool) {
	t, ok := c.byDigest[digest]
	return t, ok
}

// ByName returns the template called name.
func (c *Catalog) ByName(name string) (Template, bool) {
	for _, t := range c.sorted {
		if t.Name() == name {
			return t, true
		}
	}
	return Template{}, false
}

// Templates returns every template, sorted by name.
func (c *Catalog) Templates() []Template { return slices.Clone(c.sorted) }
