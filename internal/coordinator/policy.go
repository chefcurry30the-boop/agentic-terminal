package coordinator

import (
	"regexp"
	"strings"
)

// policy.go implements the MG protected-path policy (#8, FR8): a deny list of
// regexes matched against the repo-relative lease path BEFORE the lease gate
// runs. A write to a protected path (e.g. .git internals, .env secrets, VCS
// lockfiles) is refused outright regardless of who holds the lease — no agent may
// ever clobber these. This is operator policy, not a lease: it can't be waited
// out or released, only changed via the --protected flag.

// defaultProtectedPatterns are applied when the operator passes no --protected
// flags. Conservative: block VCS internals, env/secrets, and lockfiles. The
// operator can override (and widen) via repeatable --protected flags, which
// REPLACE the defaults (passing any --protected opts out of the safe default).
var defaultProtectedPatterns = []string{
	`^\.git(/|$)`, // .git internals (HEAD, index, refs, …) — never let an agent rewrite VCS state
	`(^|/)\.env$`, // dot-env files (secrets) anywhere in the tree
	`\.lock$`,     // lockfiles (npm/yarn/cargo/pnpm, editor swap locks)
}

// compileProtected compiles the raw patterns into matchers. If patterns is empty
// the defaults are used. A bad regex is dropped (and returned in `dropped` so the
// caller can log it) rather than being fatal — a typo'd --protected flag must not
// brick the coordinator, but the operator MUST see that their rule was ignored,
// otherwise they believe a path is protected when it isn't.
func compileProtected(patterns []string) (compiled []*regexp.Regexp, used, dropped []string) {
	if len(patterns) == 0 {
		patterns = defaultProtectedPatterns
	}
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			dropped = append(dropped, p)
			continue
		}
		compiled = append(compiled, re)
		used = append(used, p)
	}
	return compiled, used, dropped
}

// isProtected reports whether the repo-relative path matches any protected
// pattern, returning the matched pattern (for the deny reason shown to the
// agent). rel is the canonical lease key (already trimmed/cleaned by the gate).
func (c *Coordinator) isProtected(rel string) (bool, string) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return false, ""
	}
	for i, re := range c.protected {
		if re.MatchString(rel) {
			return true, c.protectedPatterns[i]
		}
	}
	return false, ""
}

// ProtectedPatterns returns the effective protected-path patterns (for the TUI /
// /agents display). Reflects defaults when the operator set none.
func (c *Coordinator) ProtectedPatterns() []string {
	return append([]string{}, c.protectedPatterns...)
}
