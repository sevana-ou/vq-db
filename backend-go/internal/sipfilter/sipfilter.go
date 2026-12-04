// Package sipfilter is the call filter shared by the transcription filter and
// the webhook subscriptions. It works like vq-core's track list
// (source/vq_core/vq_core_track_list.cpp), the filter that decides which calls
// are decoded: patterns are trimmed and lower-cased, and a call matches when a
// pattern is a substring of its caller AOR, callee AOR or Call-ID (empty fields
// never match). An empty list matches nothing. One addition: the pattern "*"
// matches every call, with or without SIP. Keep it in step with
// vq_core_track_list.cpp.
package sipfilter

import "strings"

// AllCalls is the pattern that matches every call.
const AllCalls = "*"

// NormalizePattern trims ASCII whitespace and lower-cases, as vq-core does.
func NormalizePattern(p string) string {
	return strings.ToLower(strings.Trim(p, " \t\n\v\f\r"))
}

// Match reports whether a call matches one of the (normalized) patterns.
func Match(patterns []string, caller, callee, callID string) bool {
	for _, p := range patterns {
		if p == AllCalls {
			return true
		}
	}
	for _, field := range []string{caller, callee, callID} {
		if field == "" {
			continue
		}
		hay := NormalizePattern(field)
		for _, p := range patterns {
			if p != "" && strings.Contains(hay, p) {
				return true
			}
		}
	}
	return false
}

// Normalize returns the non-empty normalized patterns of list, without
// duplicates, in their first order.
func Normalize(list []string) []string {
	out := []string{}
	for _, p := range list {
		p = NormalizePattern(p)
		if p == "" {
			continue
		}
		dup := false
		for _, q := range out {
			dup = dup || q == p
		}
		if !dup {
			out = append(out, p)
		}
	}
	return out
}
