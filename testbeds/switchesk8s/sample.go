// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switchesk8s

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

//go:embed testdata
var builtin embed.FS

// BuiltinSamples returns the built-in sample set, sorted by category then name.
func BuiltinSamples() ([]Sample, error) { return loadFS(builtin, "testdata") }

// DirSamples loads a directory. Its subdirectories realistic, known-bypass and dos give the category; files
// directly in it are realistic.
func DirSamples(dir string) ([]Sample, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return loadFS(os.DirFS(abs), ".")
}

func loadFS(fsys fs.FS, root string) ([]Sample, error) {
	var out []Sample
	err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name := d.Name()
		switch strings.ToLower(path.Ext(name)) {
		case ".yaml", ".yml", ".json":
		default:
			return nil // INDEX.md and friends
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
		cat := Realistic
		if i := strings.Index(rel, "/"); i > 0 {
			switch Category(rel[:i]) {
			case KnownBypass:
				cat = KnownBypass
			case DoS:
				cat = DoS
			case Realistic:
			default:
				return fmt.Errorf("unknown sample directory %q", rel[:i])
			}
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		out = append(out, Sample{Name: name, Category: cat, Data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	order := map[Category]int{Realistic: 0, KnownBypass: 1, DoS: 2}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return order[out[i].Category] < order[out[j].Category]
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}
