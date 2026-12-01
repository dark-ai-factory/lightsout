// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

// switchConfigDomain separates the digest of a switch configuration from every other hash. The version is in the
// domain and in the document, so a v1 digest can never equal a v2 one.
const switchConfigDomain = "lightsout/acceptance/switch-config/v2\n"

// SwitchConfigVersion is the version of the format [SwitchConfig] encodes. It is the document's own "v".
const SwitchConfigVersion = 2

// maxSwitchText bounds a feature key, an override key and a variant. It equals the holdout store's maxFieldBytes, so
// a configuration the picker builds is never one the store rejects.
const maxSwitchText = 256

// ErrInvalidSwitchConfig says a switch configuration is malformed, not canonical, or out of bounds. Errors from this
// package's switch-configuration functions wrap it.
var ErrInvalidSwitchConfig = errors.New("acceptance: invalid switch configuration")

// Override sets one flag to a variant.
type Override struct {
	Key     string `json:"key"`
	Variant string `json:"variant"`
}

// SwitchConfig is the configuration Acceptance runs a candidate with (PIP-3). Each override is served ENABLED with
// defaultVariant set to Variant and no targeting, for every evaluation; every other flag is served as the tree at SHA
// defines it.
//
// In v2 Overrides is exactly one entry, the feature switch (Feature, its on variant). The list shape leaves room for
// the prerequisite closure, which arrives as v3 (WI-26a). Overrides are sorted by Key and distinct.
//
// FlagSet is the digest of the tree's detected switch set, so the configuration pins what "every other flag" means.
// It is public data only. The canonical JSON is persisted with each run (holdout_runs.switch_config), so an auditor
// reads what ran.
type SwitchConfig struct {
	V         int        `json:"v"`
	SHA       string     `json:"sha"`
	FlagSet   string     `json:"flag_set"`
	Feature   string     `json:"feature"`
	Overrides []Override `json:"overrides"`
}

// ValidSwitchText reports whether s may be a feature key, an override key or a variant: 1 to 256 bytes (the holdout
// store's field bound), valid UTF-8, no control character, no 0x7f and no U+2028 or U+2029.
//
// The set is stricter than the holdout store's validText on purpose. U+2028 and U+2029 are the runes encoding/json
// escapes in a way other encoders do not, so excluding them, with invalid UTF-8 and control characters, keeps the
// canonical bytes stable under encoding/json; everything it accepts also passes validText, so a persisted
// configuration is never refused by the store.
func ValidSwitchText(s string) bool {
	if s == "" || len(s) > maxSwitchText || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029' {
			return false
		}
	}
	return true
}

func (c SwitchConfig) validate() error {
	switch {
	case c.V != SwitchConfigVersion:
		return fmt.Errorf("%w: unsupported version", ErrInvalidSwitchConfig)
	case !validSHA(c.SHA):
		return fmt.Errorf("%w: the commit is not a full SHA", ErrInvalidSwitchConfig)
	case !validDigest(c.FlagSet):
		return fmt.Errorf("%w: the flag set is not a sha256 digest", ErrInvalidSwitchConfig)
	case !ValidSwitchText(c.Feature):
		return fmt.Errorf("%w: the feature key is not valid text", ErrInvalidSwitchConfig)
	case len(c.Overrides) == 0:
		return fmt.Errorf("%w: no overrides", ErrInvalidSwitchConfig)
	}
	for i, o := range c.Overrides {
		switch {
		case !ValidSwitchText(o.Key) || !ValidSwitchText(o.Variant):
			return fmt.Errorf("%w: an override key or variant is not valid text", ErrInvalidSwitchConfig)
		case i > 0 && o.Key <= c.Overrides[i-1].Key:
			return fmt.Errorf("%w: overrides are not sorted and distinct", ErrInvalidSwitchConfig)
		}
	}
	// v2 serves only the feature switch.
	if len(c.Overrides) != 1 || c.Overrides[0].Key != c.Feature {
		return fmt.Errorf("%w: the overrides are not the feature switch alone", ErrInvalidSwitchConfig)
	}
	return nil
}

// Canonical is the one JSON encoding of the configuration: fields in struct order, no whitespace, no HTML escaping and
// no trailing newline. It is what is hashed, persisted and compared. An invalid configuration, or one over
// [holdout.MaxSwitchConfigBytes], has none.
func (c SwitchConfig) Canonical() (string, error) {
	if err := c.validate(); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(c); err != nil {
		return "", fmt.Errorf("%w: encode failed", ErrInvalidSwitchConfig)
	}
	text := string(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
	if len(text) > holdout.MaxSwitchConfigBytes {
		return "", fmt.Errorf("%w: the canonical text is over the size bound", ErrInvalidSwitchConfig)
	}
	return text, nil
}

// SwitchConfigDigest is "sha256:" and the lowercase hex SHA-256 of the domain-separated canonical text.
func SwitchConfigDigest(text string) string {
	h := sha256.New()
	h.Write([]byte(switchConfigDomain))
	h.Write([]byte(text))
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Digest is [SwitchConfigDigest] of the canonical text. An invalid configuration has no digest.
func (c SwitchConfig) Digest() (string, error) {
	text, err := c.Canonical()
	if err != nil {
		return "", err
	}
	return SwitchConfigDigest(text), nil
}

// ParseSwitchConfig decodes canonical text strictly: no unknown field, nothing after the document, a valid
// configuration, and exactly the bytes [SwitchConfig.Canonical] produces. The last check also rejects duplicate keys,
// reordered fields and whitespace, so one configuration has one text and one digest.
func ParseSwitchConfig(text string) (SwitchConfig, error) {
	var c SwitchConfig
	if len(text) > holdout.MaxSwitchConfigBytes {
		return c, fmt.Errorf("%w: the text is over the size bound", ErrInvalidSwitchConfig)
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(text)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return SwitchConfig{}, fmt.Errorf("%w: the text is not a switch configuration", ErrInvalidSwitchConfig)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return SwitchConfig{}, fmt.Errorf("%w: data follows the configuration", ErrInvalidSwitchConfig)
	}
	canon, err := c.Canonical()
	if err != nil {
		return SwitchConfig{}, err
	}
	if canon != text {
		return SwitchConfig{}, fmt.Errorf("%w: the text is not canonical", ErrInvalidSwitchConfig)
	}
	return c, nil
}
