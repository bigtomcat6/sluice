// Ported from magpie's internal/redact/rules.go and the words part of
// internal/redact/redact.go at
// 4a33cf0a986e419b93d1bb10f161291faba4e134 (MIT; see
// THIRD_PARTY_NOTICES.md). Local changes compile through this package's
// immutable Policy, return Candidate spans, and avoid the reference's global
// rule/word caches.
package privacy

import (
	"regexp"
	"strings"
)

const (
	prefixTail   = `[A-Za-z0-9_\-]{8,}`
	minCustomLen = 4
)

// matchCustomRules finds the user's prefix and RE2 rules. Prefixes are the
// reference's: the literal prefix followed by at least eight token
// characters. An RE2 rule's group 1 is the value when it matched, else the
// whole match, as the reference has it.
func matchCustomRules(text string, rules []compiledRule) []Candidate {
	if len(rules) == 0 {
		return nil
	}
	var out []Candidate
	for _, r := range rules {
		re := r.re
		if r.rule.Prefix != "" {
			re = regexp.MustCompile(regexp.QuoteMeta(r.rule.Prefix) + prefixTail)
		}
		if re == nil {
			continue
		}
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			a, b := m[0], m[1]
			for g := 1; 2*g+1 < len(m); g++ {
				if m[2*g] >= 0 {
					a, b = m[2*g], m[2*g+1]
					break
				}
				break
			}
			if b-a < minCustomLen {
				continue
			}
			out = append(out, Candidate{Start: a, End: b, Kind: r.rule.Kind, By: ByYours})
		}
	}
	return out
}

// matchWords finds the user's words as written, or in any case when the
// policy asks for Unicode simple folding.
func matchWords(text string, words []string, anyCase bool) []Candidate {
	var out []Candidate
	for _, word := range words {
		word = strings.TrimSpace(word)
		if len(word) < 2 {
			continue
		}
		if anyCase {
			re := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(word))
			for _, m := range re.FindAllStringIndex(text, -1) {
				out = append(out, Candidate{Start: m[0], End: m[1], Kind: "TERM", By: ByWord})
			}
			continue
		}
		for i := 0; ; {
			j := strings.Index(text[i:], word)
			if j < 0 {
				break
			}
			start := i + j
			out = append(out, Candidate{Start: start, End: start + len(word), Kind: "TERM", By: ByWord})
			i = start + len(word)
		}
	}
	return out
}
