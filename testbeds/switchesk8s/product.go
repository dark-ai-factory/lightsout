// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switchesk8s

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing/fstest"
	"time"

	"github.com/elliott-davis/lightsout/internal/switches"
)

// ProductView runs the product's current detector as the factory would on a pull request that adds the file to an
// empty repository: Detect on the head tree, Detect on an empty base, then Compare. It is the "main today" column.
// Run it in a capped child process (see [Run]): a hostile file can make the product's Detect allocate gigabytes.
func ProductView(ctx context.Context, s Sample) Verdict {
	name := s.Name
	if !strings.HasSuffix(strings.ToLower(name), ".json") && !strings.HasSuffix(strings.ToLower(name), ".yml") && !strings.HasSuffix(strings.ToLower(name), ".yaml") {
		name += ".yaml"
	}
	head := fstest.MapFS{"deploy/" + name: &fstest.MapFile{Data: s.Data}}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	lim := switches.DefaultLimits()
	set, err := switches.Detect(ctx, head, lim)
	if err != nil {
		return Verdict{Kind: Refused, Label: "detect error: " + Esc(err.Error())}
	}
	base, err := switches.Detect(ctx, fstest.MapFS{}, lim)
	if err != nil {
		return Verdict{Kind: Refused, Label: "base detect error: " + Esc(err.Error())}
	}
	cmp := switches.Compare(base, set)
	v := Verdict{}
	for _, key := range set.Keys() {
		sw := set.Switches[key]
		f := Flag{Name: key}
		switch sw.Status() {
		case switches.StatusDefaultOn:
			f.Eff = On
		case switches.StatusDefaultOff:
			f.Eff = Off
		default:
			f.Eff = Unproven
			f.Reason = string(sw.Status())
		}
		v.Flags = append(v.Flags, f)
		for _, d := range sw.Definitions {
			v.Detail = append(v.Detail, fmt.Sprintf("switch %s: status %s, source %s (%s)", Esc(key), sw.Status(), Esc(d.Path), d.Kind))
		}
	}
	for _, p := range set.Problems {
		v.Detail = append(v.Detail, fmt.Sprintf("problem %s at %s: %s", p.Code, p.Path, p.Message))
	}
	for _, o := range set.Opaque {
		v.Detail = append(v.Detail, "opaque entry "+o.Path+" ("+o.Kind+")")
	}
	switch cmp.Verdict {
	case switches.VerdictError:
		v.Kind = Refused
		codes := map[string]bool{}
		for _, p := range set.Problems {
			codes[string(p.Code)] = true
		}
		var cs []string
		for c := range codes {
			cs = append(cs, c)
		}
		slices.Sort(cs)
		v.Label = "problem " + strings.Join(cs, ",")
	case switches.VerdictBlocked:
		v.Kind = Blocked
	default:
		v.Kind = Pass
	}
	return v
}
