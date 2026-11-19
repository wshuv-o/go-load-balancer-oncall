// Package bugs holds deliberately injectable bugs. Each one disables a
// protection; a test or a game day must catch every one of them. They can be
// switched on only by tests, or by the -inject-bug flag when
// EDGELB_ALLOW_BUGS=1 is set, so a production config can't enable one.
package bugs

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync/atomic"
)

// Bug names.
const (
	NoRetryBudget    = "no-retry-budget"    // retries ignore the budget: retry storms
	NeverReadmit     = "never-readmit"      // ejected endpoints never come back
	DropOnReload     = "drop-on-reload"     // reload closes listeners and connections instead of draining
	NoHealthGate     = "no-health-gate"     // reload accepts a config whose upstreams are all down
	P2CIgnoresLoad   = "p2c-ignores-load"   // least-request picks at random
	ProxyWrongSource = "proxy-wrong-source" // PROXY v2 header carries the LB's address, not the client's
	NoPerIPLimit     = "no-per-ip-limit"    // per-client-IP connection cap not enforced
)

// Descriptions for -inject-bug help and the README.
var Descriptions = map[string]string{
	NoRetryBudget:    "retries ignore the retry budget",
	NeverReadmit:     "outlier-ejected endpoints are never re-admitted",
	DropOnReload:     "reload closes listeners and in-flight connections instead of draining",
	NoHealthGate:     "reload swaps in a config whose upstreams are all unreachable",
	P2CIgnoresLoad:   "least-request (P2C) ignores in-flight counts and picks at random",
	ProxyWrongSource: "PROXY v2 header carries the LB's own address instead of the client's",
	NoPerIPLimit:     "max_conns_per_ip is not enforced",
}

var enabled [7]atomic.Bool

func index(name string) int {
	switch name {
	case NoRetryBudget:
		return 0
	case NeverReadmit:
		return 1
	case DropOnReload:
		return 2
	case NoHealthGate:
		return 3
	case P2CIgnoresLoad:
		return 4
	case ProxyWrongSource:
		return 5
	case NoPerIPLimit:
		return 6
	}
	return -1
}

// On reports whether the named bug is injected.
func On(name string) bool {
	i := index(name)
	return i >= 0 && enabled[i].Load()
}

// Set switches a bug on or off. Tests use this directly.
func Set(name string, on bool) {
	i := index(name)
	if i < 0 {
		panic("bugs: unknown bug " + name)
	}
	enabled[i].Store(on)
}

// Names returns every bug name, sorted.
func Names() []string {
	var n []string
	for k := range Descriptions {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

// Enable parses a comma-separated list from the -inject-bug flag. It refuses
// unless EDGELB_ALLOW_BUGS=1.
func Enable(list string) error {
	if list == "" {
		return nil
	}
	if os.Getenv("EDGELB_ALLOW_BUGS") != "1" {
		return fmt.Errorf("-inject-bug needs EDGELB_ALLOW_BUGS=1 (test-only)")
	}
	for _, n := range strings.Split(list, ",") {
		n = strings.TrimSpace(n)
		if index(n) < 0 {
			return fmt.Errorf("unknown bug %q (known: %s)", n, strings.Join(Names(), ", "))
		}
		Set(n, true)
	}
	return nil
}
