package transcribe

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/sevana-ou/vq-db/internal/sipfilter"
)

// The transcription filter: which calls are transcribed (internal/sipfilter,
// shared with the webhook subscriptions). It works like
// vq-core's track list (source/vq_core/vq_core_track_list.cpp), the filter
// that decides which calls are decoded: patterns are trimmed and lower-cased,
// and a call matches when a pattern is a substring of its caller AOR, callee
// AOR or Call-ID (empty fields never match). An empty list matches nothing.
// One addition: the pattern "*" matches every call, with or without SIP.

// AllCalls is the pattern that matches every call.
const AllCalls = sipfilter.AllCalls

// NormalizePattern trims ASCII whitespace and lower-cases, as vq-core does.
func NormalizePattern(p string) string { return sipfilter.NormalizePattern(p) }

// MatchPatterns reports whether a call matches one of the (normalized)
// patterns.
func MatchPatterns(patterns []string, caller, callee, callID string) bool {
	return sipfilter.Match(patterns, caller, callee, callID)
}

// patternsProperty is the rtpmon_property row holding the filter.
const patternsProperty = "transcriber.patterns"

// Covered reports whether every call matching pattern p also matches the
// track list: some track pattern is a substring of p. When not, the pattern
// selects calls vq-core may not decode, which then have no audio.
func Covered(p string, track []string) bool {
	p = NormalizePattern(p)
	if p == AllCalls {
		return false
	}
	for _, t := range track {
		if t = NormalizePattern(t); t != "" && strings.Contains(p, t) {
			return true
		}
	}
	return false
}

func loadPatterns(db *sql.DB) ([]string, error) {
	if db == nil {
		return []string{}, nil
	}
	var value string
	err := db.QueryRow("SELECT value FROM rtpmon_property WHERE name = ?", patternsProperty).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var raw []string
	if err := json.Unmarshal([]byte(value), &raw); err != nil {
		return nil, err
	}
	return addPatterns(nil, raw), nil
}

func savePatterns(db *sql.DB, patterns []string) error {
	js, err := json.Marshal(patterns)
	if err != nil {
		return err
	}
	_, err = db.Exec("INSERT OR REPLACE INTO rtpmon_property (name, value) VALUES (?, ?)", patternsProperty, string(js))
	return err
}

// addPatterns appends the new, non-empty normalized patterns to list.
func addPatterns(list []string, add []string) []string {
	out := append([]string{}, list...)
	for _, p := range add {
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
