// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/store"
)

func TestDecode_StrictPayload(t *testing.T) { // SEC-6
	t.Parallel()
	epoch := strings.Repeat("ab", 32)
	rev, err := Revision("inst-a", epoch, 0)
	if err != nil {
		t.Fatal(err)
	}
	row := func(payload string) store.Row {
		return store.Row{Kind: store.KindHalt, ID: "inst-a", Repo: "inst-a", CurrentRevision: rev, SchemaVersion: 1, Payload: json.RawMessage(payload)}
	}
	good := `{"v":1,"epoch":"` + epoch + `","generation":0,"halted":false,"by":"","decision":"","at":"2026-11-25T12:00:00Z","installRevision":"","notice":{"revision":"","comment":""}}`
	if _, err := decode("inst-a", row(good)); err != nil {
		t.Fatalf("good payload: %v", err)
	}
	for name, p := range map[string]string{
		"duplicate key":   strings.Replace(good, `"v":1,`, `"v":1,"v":1,`, 1),
		"unknown key":     strings.Replace(good, `"v":1,`, `"v":1,"extra":true,`, 1),
		"unknown notice":  strings.Replace(good, `"comment":""`, `"comment":"","extra":1`, 1),
		"trailing data":   good + ` {}`,
		"negative number": strings.Replace(good, `"generation":0`, `"generation":-2`, 1),
	} {
		if _, err := decode("inst-a", row(p)); !errors.Is(err, ErrState) {
			t.Errorf("%s: decode = %v, want ErrState", name, err)
		}
	}
	r := row(good)
	r.Repo = "other"
	if _, err := decode("inst-a", r); !errors.Is(err, ErrState) {
		t.Errorf("row repo != install ID: decode = %v, want ErrState", err)
	}
}
