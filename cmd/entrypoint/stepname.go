package main

import (
	"fmt"
	"sort"
	"strings"

	"github.com/myers/drawbar/pkg/types"
)

// minNameMaskLen is the shortest secret hidden in a step name, as in the
// reporter's masker: shorter values are everywhere in ordinary text.
const minNameMaskLen = 4

// nameMask hides the job's secrets in evaluated step names while a job runs;
// nil otherwise (tests), when it hides nothing.
var nameMask *secretMask

// secretMask replaces the job's secret values with *** (#14). The names it
// masks go to state.jsonl, which the controller logs, and to the job log;
// the controller masks both again with every encoded form and the job's
// ::add-mask:: values, which the pod doesn't know.
type secretMask struct{ r *strings.Replacer }

// newSecretMask masks the secrets in ctx and github.token: each value, and
// each line of a multi-line one.
func newSecretMask(ctx *types.EvalContext) *secretMask {
	seen := map[string]bool{}
	var values []string
	add := func(v string) {
		for _, s := range append([]string{v}, strings.Split(v, "\n")...) {
			s = strings.TrimRight(s, "\r")
			if len(s) >= minNameMaskLen && strings.TrimSpace(s) != "" && !seen[s] {
				seen[s] = true
				values = append(values, s)
			}
		}
	}
	if ctx != nil {
		for _, v := range ctx.Secrets {
			add(v)
		}
		if ctx.GitHub != nil {
			add(ctx.GitHub.Token)
		}
	}
	if len(values) == 0 {
		return nil
	}
	// The replacer tries its patterns in order at each position: longest
	// first, so a secret containing another is hidden whole.
	sort.Slice(values, func(i, j int) bool {
		if len(values[i]) != len(values[j]) {
			return len(values[i]) > len(values[j])
		}
		return values[i] < values[j]
	})
	pairs := make([]string, 0, 2*len(values))
	for _, v := range values {
		pairs = append(pairs, v, "***")
	}
	return &secretMask{r: strings.NewReplacer(pairs...)}
}

func (m *secretMask) mask(s string) string {
	if m == nil {
		return s
	}
	return m.r.Replace(s)
}

// displayName returns the name a step is shown under: a name: with ${{ }}
// expressions evaluated by eval, the job's secrets masked (#35). One that
// doesn't evaluate is shown unevaluated, with a warning in the job log
// naming it by label, rather than failing the step, as on GitHub.
func displayName(name string, isExpr bool, label string, eval func(string) (string, error)) string {
	if !isExpr {
		return name
	}
	v, err := eval(name)
	if err != nil {
		fmt.Fprintln(stderr(), nameMask.mask(fmt.Sprintf("warning: %s: evaluating its name: %v; showing it unevaluated", label, err)))
		return name
	}
	return nameMask.mask(strings.TrimSpace(v))
}
