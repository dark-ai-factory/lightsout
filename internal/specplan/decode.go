// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
)

// MaxDocumentBytes bounds a plan or a scenario list that is decoded.
const MaxDocumentBytes = 512 << 10

// ErrTooLarge means a document is over [MaxDocumentBytes].
var ErrTooLarge = errors.New("specplan: document too large")

func decodeStrict(data []byte, v any) error {
	if len(data) > MaxDocumentBytes {
		return fmt.Errorf("%w: %d bytes", ErrTooLarge, len(data))
	}
	if err := json.Unmarshal(data, v, json.RejectUnknownMembers(true)); err != nil {
		// The json error names members and values of the input, which is untrusted (SEC-1): it is left out.
		return fmt.Errorf("%w: decode: malformed document, or an unknown or duplicate member", ErrInvalid)
	}
	return nil
}

// DecodePlan decodes a plan strictly: an unknown member, a duplicate member name, a value of the wrong type and
// anything after the document are errors (SEC-1). It does not validate the plan: call [Validate].
func DecodePlan(data []byte) (*Plan, error) {
	var p Plan
	if err := decodeStrict(data, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// DecodeScenarios decodes a list of scenarios strictly, as [DecodePlan] does. A "layer" member is unknown (INT-21).
func DecodeScenarios(data []byte) ([]Scenario, error) {
	var sc []Scenario
	if err := decodeStrict(data, &sc); err != nil {
		return nil, err
	}
	return sc, nil
}

// EncodePlan is the canonical encoding of a plan: members in the order of the struct, no insignificant space. It is
// deterministic and DecodePlan(EncodePlan(p)) equals p.
func EncodePlan(p *Plan) ([]byte, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("encode plan: %w", err)
	}
	return bytes.Clone(b), nil
}
