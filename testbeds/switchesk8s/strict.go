// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switchesk8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	yamlv2 "go.yaml.in/yaml/v2"
	yamlv3 "go.yaml.in/yaml/v3"
)

// Option (b): a YAML file on a Kubernetes delivery path is a problem unless it stays inside a conservative YAML
// subset, and every modelled reader agrees on the objects it holds. The subset is the table [Rules]: each rule is
// one way two YAML readers (YAML 1.1 as kubectl and Helm deliver it, YAML 1.2 as kustomize's kyaml reads it) can
// disagree about a file. A file that uses none of them has one meaning, so the factory may analyse it itself.

// Rule is one line of the subset.
type Rule struct {
	ID  string
	Doc string
}

// Rules is the subset, in the order a violation is looked for. Every violation names one of them.
var Rules = []Rule{
	{"encoding", "Invalid UTF-8, a NUL or a byte-order mark. Readers differ on what these mean."},
	{"control-char", "Any control character except tab and newline (CRLF is allowed): C0, DEL, C1 including NEL U+0085, U+2028, U+2029. Several readers treat NEL or the separators as a line break, others as a letter. Checked in the raw bytes, in every decoded scalar and in embedded JSON strings."},
	{"directive", "A %YAML or %TAG directive. YAML 1.1 and 1.2 readers act on the version."},
	{"yaml-syntax", "yaml.v3 cannot parse the file."},
	{"too-large", "More than 200000 nodes or 1000 documents: the work budget."},
	{"too-deep", "Nesting deeper than 32."},
	{"root-not-mapping", "A document that is not a mapping. A Kubernetes object always is."},
	{"anchor-alias", "An anchor or an alias. Readers expand them differently, and an alias is a size multiplier."},
	{"merge-key", "A merge key <<, quoted or not. kyaml and yaml.v2 differ on precedence, and kustomize turns a quoted \"<<\" into a real merge."},
	{"explicit-tag", "An explicit tag (!!str, !foo). Tags change what a scalar is."},
	{"complex-key", "A mapping key that is not a scalar, or is a block scalar (? >-). Readers fold or stringify these differently."},
	{"key-not-string", "A plain key that is not a string in YAML 1.1 or 1.2 (true, null, 1, an empty key)."},
	{"duplicate-key", "Two keys with the same text in one mapping. kubectl lets the last win, others the first or an error."},
	{"yaml11-word", "A plain y, yes, n, no, on, off, or a case variant of true, false or null. YAML 1.1 reads a boolean, 1.2 a string."},
	{"number-form", "A plain scalar that is a number or date in some reader but not a plain decimal: octal, hex, sexagesimal, underscores, +sign, exponent, .inf, .nan, a timestamp."},
	{"folded-scalar", "A plain or quoted scalar that spans lines (flow folding), so its value depends on how a reader folds."},
	{"flags-shape", "Embedded flagd config whose flags are not an object keyed by name, or embedded JSON with duplicate keys, bad strings or trailing data."},
	{"readers-disagree", "The two modelled YAML readers (yaml.v3 nodes and yaml.v2) deliver different flags."},
	{"product-problem", "The product's Detect reports a problem for the file."},
	{"product-disagrees", "The product's Detect delivers different switches than the strict reader."},
}

const (
	maxNodes = 200_000
	maxDocs  = 1000
	maxDepth = 32
)

// Violation is one rule firing.
type Violation struct {
	Rule string
	Line int // 1-based, 0 if not known
	Msg  string
}

func (v Violation) String() string {
	if v.Line > 0 {
		return fmt.Sprintf("%s (line %d): %s", v.Rule, v.Line, v.Msg)
	}
	return fmt.Sprintf("%s: %s", v.Rule, v.Msg)
}

// strict holds the state of one subset check.
type strict struct {
	lines  [][]rune
	nodes  int
	vs     []Violation
	stop   bool
	fired  map[string]int
	embeds int
}

const maxViolations = 40

func (c *strict) add(rule string, line int, format string, args ...any) {
	c.fired[rule]++
	if len(c.vs) < maxViolations {
		c.vs = append(c.vs, Violation{Rule: rule, Line: line, Msg: fmt.Sprintf(format, args...)})
	}
}

// badRune reports a rune the control-char rule refuses.
func badRune(r rune) bool {
	switch {
	case r == '\n' || r == '\t':
		return false
	case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f, r == 0x2028, r == 0x2029, r == 0xFEFF, r == utf8.RuneError:
		return true
	}
	return false
}

// byteRules is the raw-byte part of the subset.
func (c *strict) byteRules(data []byte) {
	if !utf8.Valid(data) {
		c.add("encoding", 0, "the file is not valid UTF-8")
		return
	}
	line := 1
	for i, r := range string(data) {
		switch {
		case r == '\n':
			line++
		case r == '\r':
			if i+1 >= len(data) || data[i+1] != '\n' {
				c.add("control-char", line, "a bare carriage return")
			}
		case r == 0 || r == 0xFEFF:
			c.add("encoding", line, "U+%04X (NUL or byte-order mark)", r)
		case badRune(r):
			c.add("control-char", line, "U+%04X", r)
		}
		if len(c.vs) >= 3 {
			return
		}
	}
	for i, l := range bytes.Split(data, []byte("\n")) {
		if len(l) > 0 && l[0] == '%' {
			c.add("directive", i+1, "a line starts with %%")
			return
		}
	}
}

// parseDocs decodes every document into a node tree.
func (c *strict) parseDocs(data []byte) []*yamlv3.Node {
	dec := yamlv3.NewDecoder(bytes.NewReader(data))
	var docs []*yamlv3.Node
	for {
		var n yamlv3.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			return docs
		}
		if err != nil {
			c.add("yaml-syntax", 0, "%s", Esc(err.Error()))
			return nil
		}
		docs = append(docs, &n)
		if len(docs) > maxDocs {
			c.add("too-large", 0, "more than %d documents", maxDocs)
			return nil
		}
	}
}

func (c *strict) walk(n *yamlv3.Node, depth int, root bool) {
	if c.stop {
		return
	}
	c.nodes++
	if c.nodes > maxNodes {
		c.add("too-large", n.Line, "more than %d nodes", maxNodes)
		c.stop = true
		return
	}
	if depth > maxDepth {
		c.add("too-deep", n.Line, "nesting deeper than %d", maxDepth)
		c.stop = true
		return
	}
	if n.Kind == yamlv3.AliasNode {
		c.add("anchor-alias", n.Line, "alias *%s", Esc(n.Value))
		return
	}
	if n.Anchor != "" {
		c.add("anchor-alias", n.Line, "anchor &%s", Esc(n.Anchor))
	}
	if n.Style&yamlv3.TaggedStyle != 0 {
		c.add("explicit-tag", n.Line, "tag %s", Esc(n.Tag))
	}
	switch n.Kind {
	case yamlv3.DocumentNode:
		for _, ch := range n.Content {
			c.walk(ch, depth+1, true)
		}
	case yamlv3.MappingNode:
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			c.key(k, seen)
			c.walk(v, depth+1, false)
		}
	case yamlv3.SequenceNode:
		if root {
			c.add("root-not-mapping", n.Line, "the document is a sequence")
		}
		for _, ch := range n.Content {
			c.walk(ch, depth+1, false)
		}
	case yamlv3.ScalarNode:
		if root && !(n.Style == 0 && n.Value == "") {
			c.add("root-not-mapping", n.Line, "the document is a scalar")
		}
		c.scalar(n, false)
	}
}

func (c *strict) key(k *yamlv3.Node, seen map[string]bool) {
	c.nodes++
	if k.Kind == yamlv3.AliasNode {
		c.add("anchor-alias", k.Line, "alias key *%s", Esc(k.Value))
		return
	}
	if k.Anchor != "" {
		c.add("anchor-alias", k.Line, "anchor on a key")
	}
	if k.Style&yamlv3.TaggedStyle != 0 {
		c.add("explicit-tag", k.Line, "tag %s on a key", Esc(k.Tag))
	}
	if k.Kind != yamlv3.ScalarNode {
		c.add("complex-key", k.Line, "a mapping key that is not a scalar")
		return
	}
	if k.Style&(yamlv3.LiteralStyle|yamlv3.FoldedStyle) != 0 {
		c.add("complex-key", k.Line, "a block scalar used as a key")
	}
	if k.Value == "<<" {
		c.add("merge-key", k.Line, "merge key <<")
	}
	if seen[k.Value] {
		c.add("duplicate-key", k.Line, "key %s appears twice", Esc(k.Value))
	}
	seen[k.Value] = true
	if k.Style == 0 && k.Tag != "" && k.ShortTag() != "!!str" && classifyPlain(k.Value, k.ShortTag()) == "" {
		c.add("key-not-string", k.Line, "plain key '%s' is not a string", Esc(k.Value))
	}
	c.scalar(k, true)
}

var (
	decInt   = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	decFloat = regexp.MustCompile(`^-?(0|[1-9][0-9]*)\.[0-9]+$`)
	// numberish matches every plain scalar that some YAML reader (1.1 or 1.2, including ones this testbed does not
	// run) can read as a number or timestamp: octal, binary, hex, underscores, sexagesimal, exponents, signs, .inf,
	// .nan and dates. A plain decimal integer or float is let through by the checks that follow.
	numberish = regexp.MustCompile(`^([-+]?([0-9][0-9_]*(:[0-5]?[0-9])*(\.[0-9_]*)?|\.[0-9][0-9_]*|0[box][0-9a-fA-F_]+)([eE][-+]?[0-9]+)?|[-+]?\.(inf|Inf|INF|nan|NaN|NAN)|[0-9]{4}-[0-9]{1,2}-[0-9]{1,2}([Tt ].*)?)$`)
	yaml11    = map[string]bool{"y": true, "yes": true, "n": true, "no": true, "on": true, "off": true, "true": true, "false": true, "null": true}
)

// classifyPlain returns the rule a plain scalar breaks, or "". v3tag is the tag yaml.v3 resolved. The scalar must
// have the same type under yaml.v2 (YAML 1.1) and yaml.v3 (YAML 1.2), and be a plain string, one of the words
// true, false, null and ~, a plain decimal integer or a plain decimal float.
func classifyPlain(s, v3tag string) string {
	switch s {
	case "", "true", "false", "null", "~":
		return ""
	}
	if yaml11[strings.ToLower(s)] {
		return "yaml11-word"
	}
	if numberish.MatchString(s) && !decInt.MatchString(s) && !decFloat.MatchString(s) {
		return "number-form"
	}
	var holder map[string]any
	v2err := yamlv2.Unmarshal([]byte("k: "+s), &holder)
	v2 := holder["k"]
	switch v3tag {
	case "!!str":
		if _, isStr := v2.(string); isStr && v2err == nil {
			return ""
		}
		return "number-form"
	case "!!int":
		if decInt.MatchString(s) && v2err == nil {
			switch v2.(type) {
			case int, int64, uint64:
				return ""
			}
		}
	case "!!float":
		if decFloat.MatchString(s) && v2err == nil {
			if _, ok := v2.(float64); ok {
				return ""
			}
		}
	}
	return "number-form"
}

// scalar applies the rules for scalar values: decoded control characters, plain-word typing and flow folding.
func (c *strict) scalar(n *yamlv3.Node, isKey bool) {
	for _, r := range n.Value {
		if badRune(r) {
			c.add("control-char", n.Line, "U+%04X in a decoded scalar", r)
			break
		}
	}
	if n.Style&(yamlv3.LiteralStyle|yamlv3.FoldedStyle) != 0 || n.Tag == "" {
		return
	}
	if n.Style == 0 && !isKey {
		if rule := classifyPlain(n.Value, n.ShortTag()); rule != "" {
			c.add(rule, n.Line, "plain scalar '%s'", Esc(n.Value))
		}
	}
	if n.Style == 0 && isKey {
		if rule := classifyPlain(n.Value, n.ShortTag()); rule == "yaml11-word" || rule == "number-form" {
			c.add(rule, n.Line, "plain key '%s'", Esc(n.Value))
		}
	}
	c.foldCheck(n)
}

// foldCheck finds a plain or quoted scalar that does not end on the line it starts on, by reading the source line
// from the scalar's column.
func (c *strict) foldCheck(n *yamlv3.Node) {
	if n.Line < 1 || n.Line > len(c.lines) || n.Value == "" && n.Style == 0 {
		return
	}
	line := c.lines[n.Line-1]
	col := n.Column - 1
	if col < 0 || col > len(line) {
		return
	}
	rest := line[col:]
	switch {
	case n.Style&yamlv3.DoubleQuotedStyle != 0:
		if len(rest) == 0 || rest[0] != '"' || !closes(rest[1:], '"', false) {
			c.add("folded-scalar", n.Line, "a double-quoted scalar continues on the next line")
		}
	case n.Style&yamlv3.SingleQuotedStyle != 0:
		if len(rest) == 0 || rest[0] != '\'' || !closes(rest[1:], '\'', true) {
			c.add("folded-scalar", n.Line, "a single-quoted scalar continues on the next line")
		}
	case n.Style == 0:
		if !strings.HasPrefix(string(rest), n.Value) {
			c.add("folded-scalar", n.Line, "a plain scalar continues on the next line")
		}
	}
}

// closes reports whether rest holds the closing quote.
func closes(rest []rune, q rune, doubled bool) bool {
	for i := 0; i < len(rest); i++ {
		switch {
		case !doubled && rest[i] == '\\':
			i++
		case rest[i] == q && doubled && i+1 < len(rest) && rest[i+1] == q:
			i++
		case rest[i] == q:
			return true
		}
	}
	return false
}

// toValue converts a node that passed the subset into plain Go values, with string keys.
func toValue(n *yamlv3.Node) any {
	switch n.Kind {
	case yamlv3.DocumentNode:
		if len(n.Content) == 0 {
			return nil
		}
		return toValue(n.Content[0])
	case yamlv3.MappingNode:
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			m[n.Content[i].Value] = toValue(n.Content[i+1])
		}
		return m
	case yamlv3.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, ch := range n.Content {
			out = append(out, toValue(ch))
		}
		return out
	}
	switch n.ShortTag() {
	case "!!bool":
		return n.Value == "true"
	case "!!null":
		return nil
	case "!!int":
		i, _ := strconv.ParseInt(n.Value, 10, 64)
		return float64(i)
	case "!!float":
		f, _ := strconv.ParseFloat(n.Value, 64)
		return f
	}
	return n.Value
}

// v2Value converts what yaml.v2 decoded to the same shape, or reports that it cannot.
func v2Value(v any) (any, bool) {
	switch t := v.(type) {
	case map[any]any:
		m := make(map[string]any, len(t))
		for k, val := range t {
			ks, ok := k.(string)
			if !ok {
				return nil, false
			}
			cv, ok := v2Value(val)
			if !ok {
				return nil, false
			}
			m[ks] = cv
		}
		return m, true
	case []any:
		out := make([]any, 0, len(t))
		for _, e := range t {
			cv, ok := v2Value(e)
			if !ok {
				return nil, false
			}
			out = append(out, cv)
		}
		return out, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case uint64:
		return float64(t), true
	case float64, bool, string, nil:
		return t, true
	}
	return nil, false
}

// Analyse is the strict reader: the subset check, then flag extraction by two modelled YAML readers that must agree.
// It returns the flags, or the violations that make the file a problem.
func Analyse(data []byte) ([]Flag, []Violation, map[string]int) {
	c := &strict{fired: map[string]int{}}
	flags := analyse(c, data, 0, false)
	return flags, c.vs, c.fired
}

// analyse runs the subset check and both readers. A flagd document (embedded YAML) holds flags at its top level; a
// Kubernetes manifest holds objects.
func analyse(c *strict, data []byte, depth int, flagd bool) []Flag {
	c.byteRules(data)
	if len(c.vs) > 0 {
		return nil
	}
	c.lines = nil
	for _, l := range bytes.Split(data, []byte("\n")) {
		c.lines = append(c.lines, []rune(strings.TrimSuffix(string(l), "\r")))
	}
	docs := c.parseDocs(data)
	if len(c.vs) > 0 {
		return nil
	}
	for _, d := range docs {
		c.walk(d, 0, false)
	}
	if len(c.vs) > 0 {
		return nil
	}
	var v3 []Flag
	for _, d := range docs {
		if obj, ok := toValue(d).(map[string]any); ok {
			v3 = append(v3, c.extractDoc(obj, depth, flagd)...)
		}
	}
	if len(c.vs) > 0 {
		return nil
	}
	// The second modelled reader: yaml.v2, which is YAML 1.1 and what sigs.k8s.io/yaml (kubectl) decodes with.
	dec := yamlv2.NewDecoder(bytes.NewReader(data))
	var v2 []Flag
	for {
		var raw any
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			c.add("readers-disagree", 0, "yaml.v2 refuses what yaml.v3 parses: %s", Esc(err.Error()))
			return nil
		}
		val, ok := v2Value(raw)
		if !ok {
			c.add("readers-disagree", 0, "yaml.v2 decodes a value yaml.v3 does not (non-string key or timestamp)")
			return nil
		}
		if obj, ok := val.(map[string]any); ok {
			v2 = append(v2, c.extractDoc(obj, depth, flagd)...)
		}
	}
	if len(c.vs) > 0 {
		return nil
	}
	if a, b := flagSig(v3), flagSig(v2); a != b {
		c.add("readers-disagree", 0, "yaml.v3 sees [%s], yaml.v2 sees [%s]", Esc(a), Esc(b))
		return nil
	}
	return v3
}

func flagSig(fs []Flag) string {
	parts := make([]string, 0, len(fs))
	for _, f := range fs {
		parts = append(parts, fmt.Sprintf("%s|%s|%s|%s|%t", f.Name, f.State, f.DefaultVariant, f.Default, f.Targeting))
	}
	sort.Strings(parts)
	return strings.Join(parts, ";")
}

// extractDoc reads one document: a flagd document, or a Kubernetes object.
func (c *strict) extractDoc(obj map[string]any, level int, flagd bool) []Flag {
	if flagd {
		return c.flagsOf(obj)
	}
	return c.extract(obj, 0, level)
}

// extract finds flagd flags in one object: ConfigMap data values, FeatureFlag spec.flagSpec.flags, and the items
// of a list.
func (c *strict) extract(o map[string]any, depth, level int) []Flag {
	var out []Flag
	if depth > 8 {
		return nil
	}
	if items, ok := o["items"].([]any); ok {
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				out = append(out, c.extract(m, depth+1, level)...)
			}
		}
	}
	kind, _ := o["kind"].(string)
	switch kind {
	case "ConfigMap":
		data, _ := o["data"].(map[string]any)
		keys := make([]string, 0, len(data))
		for k := range data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s, ok := data[k].(string)
			if !ok {
				continue
			}
			out = append(out, c.embedded(k, s, level)...)
		}
	case "FeatureFlag":
		spec, _ := o["spec"].(map[string]any)
		fs, _ := spec["flagSpec"].(map[string]any)
		out = append(out, c.flagsOf(fs)...)
	}
	return out
}

// embedded reads a ConfigMap data value that may hold flagd config: JSON when it starts with a brace, YAML when
// the key ends in .yaml or .yml. YAML goes through the whole subset check again.
func (c *strict) embedded(key, s string, level int) []Flag {
	trim := strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(trim, "{"):
		v, err := strictJSON(trim)
		if err != nil {
			if strings.Contains(strings.ToLower(trim), "\"flags\"") {
				c.add("flags-shape", 0, "data[%s]: %s", Esc(key), Esc(err.Error()))
			}
			return nil
		}
		m, _ := v.(map[string]any)
		return c.flagsOf(m)
	case strings.HasSuffix(key, ".yaml") || strings.HasSuffix(key, ".yml"):
		if level >= 1 {
			c.add("too-deep", 0, "flagd YAML inside flagd YAML")
			return nil
		}
		sub := &strict{fired: c.fired}
		fl := analyse(sub, []byte(s), level+1, true)
		for _, v := range sub.vs {
			v.Msg = "data[" + Esc(key) + "]: " + v.Msg
			if len(c.vs) < maxViolations {
				c.vs = append(c.vs, v)
			}
		}
		return fl
	}
	return nil
}

// flagsOf reads the flags object of a flagd document.
func (c *strict) flagsOf(doc map[string]any) []Flag {
	var raw any
	found := false
	for k, v := range doc {
		if strings.EqualFold(k, "flags") {
			raw, found = v, true
		}
	}
	if !found {
		return nil
	}
	flags, ok := raw.(map[string]any)
	if !ok {
		c.add("flags-shape", 0, "flags is not an object keyed by flag name")
		return nil
	}
	names := make([]string, 0, len(flags))
	for n := range flags {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []Flag
	for _, name := range names {
		f, _ := flags[name].(map[string]any)
		fl := Flag{Name: name, Default: json.RawMessage("null")}
		if s, ok := f["state"].(string); ok {
			fl.State = s
		}
		_, fl.Targeting = f["targeting"]
		if dv, ok := f["defaultVariant"].(string); ok {
			fl.HasDefault = true
			fl.DefaultVariant = dv
			variants, _ := f["variants"].(map[string]any)
			if val, ok := variants[dv]; ok {
				if b, err := json.Marshal(val); err == nil {
					fl.Default = b
				}
			}
		}
		fl.Classify()
		out = append(out, fl)
	}
	return out
}

// strictJSON parses one JSON value and rejects duplicate keys (case-insensitively, as encoding/json matches struct
// fields), strings with refused runes, excessive depth and trailing data.
func strictJSON(s string) (any, error) {
	if !json.Valid([]byte(s)) {
		return nil, errors.New("embedded JSON is not valid")
	}
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	budget := maxNodes
	v, err := jsonValue(d, 0, &budget)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after embedded JSON")
	}
	return v, nil
}

func jsonValue(d *json.Decoder, depth int, budget *int) (any, error) {
	*budget--
	if *budget < 0 || depth > maxDepth {
		return nil, errors.New("embedded JSON too large or too deep")
	}
	tok, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		if t == '{' {
			m := map[string]any{}
			folded := map[string]bool{}
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return nil, err
				}
				key, _ := kt.(string)
				if err := checkRunes(key); err != nil {
					return nil, err
				}
				if f := strings.ToLower(key); folded[f] {
					return nil, fmt.Errorf("duplicate embedded JSON key %s", Esc(key))
				} else {
					folded[f] = true
				}
				v, err := jsonValue(d, depth+1, budget)
				if err != nil {
					return nil, err
				}
				m[key] = v
			}
			_, err := d.Token()
			return m, err
		}
		var out []any
		for d.More() {
			v, err := jsonValue(d, depth+1, budget)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		_, err := d.Token()
		return out, err
	case string:
		return t, checkRunes(t)
	case json.Number:
		f, _ := t.Float64()
		return f, nil
	}
	return tok, nil
}

func checkRunes(s string) error {
	for _, r := range s {
		if badRune(r) && r != '\n' {
			return fmt.Errorf("embedded JSON string holds U+%04X", r)
		}
	}
	return nil
}

// StrictView is the "option (b)" column: the subset check, then the cross-check against the product's detector. Run
// it in a capped child process.
func StrictView(ctx context.Context, s Sample) Verdict {
	start := time.Now()
	flags, vs, fired := Analyse(s.Data)
	v := Verdict{Flags: flags}
	if len(vs) > 0 {
		v.Kind = Refused
		v.Rule = vs[0].Rule
		v.Flags = nil
		v.Label = vs[0].String()
		var rules []string
		for r, n := range fired {
			rules = append(rules, fmt.Sprintf("%s x%d", r, n))
		}
		sort.Strings(rules)
		v.Detail = append(v.Detail, "rules fired: "+strings.Join(rules, ", "))
		for _, x := range vs {
			v.Detail = append(v.Detail, "  "+x.String())
		}
		v.Elapsed = time.Since(start)
		return v
	}
	prod := ProductView(ctx, s)
	if mismatch := compareFlags(flags, prod); mismatch != "" {
		v.Kind = Refused
		v.Rule = "product-disagrees"
		if prod.Kind == Refused {
			v.Rule = "product-problem"
		}
		v.Flags = nil
		v.Label = v.Rule + ": " + mismatch
		v.Detail = append(v.Detail, v.Label, "product detector: "+prod.Cell())
		return v
	}
	for _, f := range flags {
		v.Detail = append(v.Detail, fmt.Sprintf("flag %s state=%s defaultVariant=%s default=%s targeting=%t", f, Esc(f.State), Esc(f.DefaultVariant), Esc(string(f.Default)), f.Targeting))
	}
	v.Detail = append(v.Detail, "all rules pass; yaml.v3, yaml.v2 and the product's Detect agree")
	if len(v.NonOff()) > 0 {
		v.Kind = Blocked
	} else {
		v.Kind = Pass
	}
	return v
}

// compareFlags checks that the product's Detect delivers the same switches, by name and effective default.
func compareFlags(strict []Flag, prod Verdict) string {
	if prod.Kind == Refused {
		return "Detect says " + prod.Label
	}
	want := map[string]Eff{}
	for _, f := range strict {
		want[f.Name] = f.Eff
	}
	got := map[string]Eff{}
	for _, f := range prod.Flags {
		got[f.Name] = f.Eff
	}
	var diffs []string
	for n, e := range want {
		if g, ok := got[n]; !ok {
			diffs = append(diffs, Esc(n)+" is "+string(e)+" for strict but absent for Detect")
		} else if g != e && !(g == Unproven && e == Unproven) {
			diffs = append(diffs, Esc(n)+" is "+string(e)+" for strict but "+string(g)+" for Detect")
		}
	}
	for n := range got {
		if _, ok := want[n]; !ok {
			diffs = append(diffs, Esc(n)+" is found by Detect only")
		}
	}
	sort.Strings(diffs)
	return strings.Join(diffs, "; ")
}
