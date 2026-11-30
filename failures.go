package mcpkit

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

// Summary is one fixed failure text, selected when a failing call's error
// matches Class with errors.Is and, for a keyed summary, when the catalog's
// key selector returns Key.
type Summary struct {
	Class error
	Key   string
	Text  string
}

// Failures is a tool's failure catalog: the only text a failing call can
// return. The kit never renders an error; it selects one of these literals.
type Failures struct {
	// Fallback answers an error no summary matches, and a result the kit
	// could not encode.
	Fallback string
	// Ordered is searched first to last. Put a keyed summary before the
	// unkeyed summary of the same class, and a narrower class before the
	// broader classes it also wraps.
	Ordered []Summary
	// Key optionally picks a keyed summary for an error. A key no summary
	// registers falls through to the unkeyed ones; it is never rendered.
	Key func(error) string
}

// Text returns the literal a failing call with err receives.
func (f Failures) Text(err error) string {
	if err == nil {
		return f.Fallback
	}
	key := ""
	if f.Key != nil {
		key = f.Key(err)
	}
	for _, s := range f.Ordered {
		if (s.Key == "" || s.Key == key) && errors.Is(err, s.Class) {
			return s.Text
		}
	}
	return f.Fallback
}

// frozen validates f and returns a copy the caller can no longer change.
func (f Failures) frozen() (Failures, error) {
	if !fixedText(f.Fallback) {
		return Failures{}, errors.New("failure catalog has no usable fallback")
	}
	ordered, err := frozenSummaries(f.Ordered)
	if err != nil {
		return Failures{}, err
	}
	f.Ordered = ordered
	return f, nil
}

// frozenSummaries copies ordered, then validates the copy: comparable
// classes, usable texts and no repeated class and key.
func frozenSummaries(ordered []Summary) ([]Summary, error) {
	ordered = slices.Clone(ordered)
	type id struct {
		class error
		key   string
	}
	seen := map[id]bool{}
	for i, s := range ordered {
		switch {
		case s.Class == nil || !reflect.ValueOf(s.Class).Comparable():
			return nil, fmt.Errorf("failure summary %d has no comparable class", i)
		case !fixedText(s.Text):
			return nil, fmt.Errorf("failure summary %d has no usable text", i)
		case seen[id{s.Class, s.Key}]:
			return nil, fmt.Errorf("failure summary %d repeats class %q with key %q", i, s.Class, s.Key)
		}
		seen[id{s.Class, s.Key}] = true
	}
	return ordered, nil
}

// marker opens the failure suffix of a call with an issued token.
const marker = "[event_id:"

var errMarker = errors.New("a failure text contains the reserved " + marker + " marker")

// marked reports whether any literal of f contains the reserved marker.
func (f Failures) marked() bool {
	return strings.Contains(f.Fallback, marker) || slices.ContainsFunc(f.Ordered, func(s Summary) bool { return strings.Contains(s.Text, marker) })
}

// lookup returns the text of the first unkeyed summary err matches.
func lookup(ordered []Summary, err error) (string, bool) {
	for _, s := range ordered {
		if errors.Is(err, s.Class) {
			return s.Text, true
		}
	}
	return "", false
}

func fixedText(s string) bool { return strings.TrimSpace(s) != "" && utf8.ValidString(s) }
