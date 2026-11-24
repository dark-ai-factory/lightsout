// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switchesk8s

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"
	"time"
)

// HelperInfo describes the option (a) helper binary, which ships in the bill of materials.
type HelperInfo struct {
	Path    string
	Size    int64
	Modules int
	Pinned  map[string]string // module path -> version, for the tools that matter
}

var pinnedModules = []string{
	"k8s.io/apimachinery",
	"sigs.k8s.io/kustomize/api",
	"sigs.k8s.io/kustomize/kyaml",
	"sigs.k8s.io/yaml",
	"go.yaml.in/yaml/v2",
	"go.yaml.in/yaml/v3",
}

// InspectHelper reads the helper's size and its module list from go version -m.
func InspectHelper(path string) (HelperInfo, error) {
	st, err := os.Stat(path)
	if err != nil {
		return HelperInfo{}, err
	}
	out, err := exec.Command("go", "version", "-m", path).Output()
	if err != nil {
		return HelperInfo{}, fmt.Errorf("go version -m: %w", err)
	}
	info := HelperInfo{Path: path, Size: st.Size(), Pinned: map[string]string{}}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[0] == "dep" {
			info.Modules++
			for _, m := range pinnedModules {
				if f[1] == m {
					info.Pinned[m] = f[2]
				}
			}
		}
	}
	return info, nil
}

func short(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}

// Print writes the table, then the summary. Output is plain text with aligned columns.
func Print(w io.Writer, rows []Row, sum Summary, helper HelperInfo, caps Caps, verbose bool) {
	names := OptionNames()
	fmt.Fprintf(w, "Switch detection on Kubernetes manifests: three ways, side by side\n")
	fmt.Fprintf(w, "caps per child process: wall %s, cpu %s, rss %s (watchdog), GOMEMLIMIT %s, output %s, GOMAXPROCS=%d\n\n",
		caps.Wall, caps.CPU, Human(caps.MaxRSS), Human(caps.GoMem), Human(caps.MaxOut), caps.MaxProc)
	var cat Category
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	flush := func() { _ = tw.Flush() }
	for _, r := range rows {
		if r.Sample.Category != cat {
			flush()
			cat = r.Sample.Category
			fmt.Fprintf(w, "\n== %s ==\n", cat)
			tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			fmt.Fprintf(tw, "FILE\tMAIN TODAY\t(a) REAL TOOLS\t(b) STRICT SUBSET\n")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", short(Esc(r.Sample.Name), 34), short(r.Main.Cell(), 40), short(r.Real.Cell(), 52), short(r.Strict.Cell(), 70))
		if verbose || r.Sample.Category == DoS {
			flush()
			if r.Sample.Category == DoS {
				fmt.Fprintf(w, "    cost  main: %s  (a): %s  (b): %s\n", cost(r.Main), cost(r.Real), cost(r.Strict))
			}
			if verbose {
				for i, v := range r.Verdicts() {
					fmt.Fprintf(w, "    %s\n", names[i])
					for _, d := range v.Detail {
						fmt.Fprintf(w, "      %s\n", short(d, 200))
					}
					if len(v.Detail) == 0 {
						fmt.Fprintf(w, "      %s\n", v.Cell())
					}
				}
				fmt.Fprintln(w)
			}
		}
	}
	flush()
	printSummary(w, sum, helper, names)
}

func cost(v Verdict) string {
	s := fmt.Sprintf("%s / %s", v.Elapsed.Round(time.Millisecond), Human(v.PeakRSS))
	if v.CapHit != "" {
		s += " [" + v.CapHit + "]"
	}
	return s
}

func printSummary(w io.Writer, sum Summary, h HelperInfo, names [3]string) {
	fmt.Fprintf(w, "\n== summary ==\n")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "\t%s\t%s\t%s\n", names[0], names[1], names[2])
	row := func(label string, f func(Tally) string) {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", label, f(sum.Opts[0]), f(sum.Opts[1]), f(sum.Opts[2]))
	}
	row(fmt.Sprintf("realistic files refused (of %d): friction", sum.Realistic), func(t Tally) string { return fmt.Sprint(t.Friction) })
	row("realistic files blocked though clean", func(t Tally) string { return fmt.Sprint(t.CleanBlocked) })
	row(fmt.Sprintf("bypasses caught (of %d with a switch ON)", sum.LiveBypass), func(t Tally) string { return fmt.Sprint(t.Caught) })
	row("bypasses missed", func(t Tally) string { return fmt.Sprint(t.Missed) })
	row(fmt.Sprintf("DoS (%d files): slowest", sum.DoSFiles), func(t Tally) string { return fmt.Sprintf("%.2fs", t.DoSTime) })
	row("DoS: largest peak RSS", func(t Tally) string { return Human(t.DoSRSS) })
	row("DoS: cap hits (of which crashes)", func(t Tally) string { return fmt.Sprintf("%d (%d)", t.CapHits, t.Crashes) })
	_ = tw.Flush()
	fmt.Fprintf(w, "\nbypass files where no real tool delivers a switch ON (controls, or the tools refuse): %d\n", sum.InertBypass)
	fmt.Fprintln(w, "Scoring: the real tools define the truth, so (a) is its own oracle; the table tests main and (b) against it.")
	fmt.Fprintln(w, "DoS cost for (a) is the sum of its three readers' time and the largest reader's peak RSS; for (b) it includes the product's Detect cross-check when no rule fires first.")
	for i, t := range sum.Opts {
		if len(t.FrictionFiles) > 0 {
			fmt.Fprintf(w, "\n%s refused these realistic files:\n", names[i])
			for _, f := range t.FrictionFiles {
				fmt.Fprintf(w, "  %s\n", Esc(f))
			}
		}
		if len(t.MissedFiles) > 0 {
			fmt.Fprintf(w, "\n%s missed these bypasses:\n", names[i])
			for _, f := range t.MissedFiles {
				fmt.Fprintf(w, "  %s\n", Esc(f))
			}
		}
	}
	if len(sum.StrictVsReal) > 0 {
		fmt.Fprintf(w, "\n(b) accepted these files but its switches differ from what the real tools deliver:\n")
		for _, f := range sum.StrictVsReal {
			fmt.Fprintf(w, "  %s\n", Esc(f))
		}
	}
	fmt.Fprintf(w, "\noption (a) helper: %s, %d modules in its build (go version -m)\n", Human(h.Size), h.Modules)
	for _, m := range pinnedModules {
		if v := h.Pinned[m]; v != "" {
			fmt.Fprintf(w, "  %-32s %s\n", m, v)
		}
	}
}
