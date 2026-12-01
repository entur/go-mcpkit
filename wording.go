package mcpkit

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// ToolWording is a complete wording tuple of a packaged tool. Short is nil
// when there is no short description.
type ToolWording struct {
	Title, Description string
	Short              *string
}

// clone returns w with its own copy of Short.
func (w ToolWording) clone() ToolWording {
	if w.Short != nil {
		w.Short = new(*w.Short)
	}
	return w
}

// Wording is the host's decision for one packaged tool, keyed by tool name in
// HostPolicy.Wording. Only the title, the normal description and the short
// description can change; names, schemas, annotations and effects stay the
// module's (ADR 0004).
type Wording struct {
	// Based is required: the pin of the suggestion the host reviewed, as
	// ToolInfo.Based or catalogtest.Suggestions reports it. A different pin
	// fails the whole AddPackage, so a module's changed suggestion is
	// reviewed again.
	Based string
	// Title and Description: exactly "" inherits the module's text; other
	// text replaces it as given, never trimmed, and must be usable text.
	Title, Description string
	// Short: nil inherits the module's short description, a pointer to ""
	// removes it, other text replaces it. A replacement must be usable text of
	// at most 1,024 Unicode code points on every profile.
	Short *string
}

// pinPrefix starts every wording pin.
const pinPrefix = "wording-v1:sha256:"

// wordingPin returns the wording pin of a suggestion: SHA-256 over a versioned
// domain, the package and tool names and the suggested tuple, each string
// framed by its 64-bit big-endian byte length, and the short's presence. It
// is the kit's one implementation; registration and test support share it.
func wordingPin(pkg, tool string, w ToolWording) string {
	b := []byte("go-mcpkit/wording/v1\x00")
	frame := func(s string) {
		b = binary.BigEndian.AppendUint64(b, uint64(len(s)))
		b = append(b, s...)
	}
	frame(pkg)
	frame(tool)
	frame(w.Title)
	frame(w.Description)
	if w.Short == nil {
		b = append(b, 0)
	} else {
		b = append(b, 1)
		frame(*w.Short)
	}
	sum := sha256.Sum256(b)
	return pinPrefix + hex.EncodeToString(sum[:])
}

// wellFormedPin reports whether s is a pin's syntax: the prefix and 64
// lowercase hex digits.
func wellFormedPin(s string) bool {
	digits, ok := strings.CutPrefix(s, pinPrefix)
	return ok && len(digits) == sha256.Size*2 && !strings.ContainsFunc(digits, func(r rune) bool {
		return !('0' <= r && r <= '9' || 'a' <= r && r <= 'f')
	})
}

// wordings is a package's wording policy, copied for one AddPackage call.
type wordings map[string]Wording

// copyWordings copies m and every string it points to.
func copyWordings(m map[string]Wording) wordings {
	c := maps.Clone(m)
	for k, w := range c {
		if w.Short != nil {
			w.Short = new(*w.Short)
			c[k] = w
		}
	}
	return c
}

// unknown returns, sorted, the keys that name none of tools.
func (ws wordings) unknown(tools []*prepared) []string {
	var keys []string
	for k := range ws {
		if !slices.ContainsFunc(tools, func(t *prepared) bool { return t.desc.Name == k }) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// review is a packaged tool's provenance and wording, frozen with its
// descriptor. It is zero for a direct tool and never handed out without
// cloning.
type review struct {
	info                 PackageInfo
	suggested, effective ToolWording
	based                string
}

// word resolves the wording a packaged tool publishes on a profile from its
// suggested tuple and the host's entry, if any, and returns the published
// description. Without an entry the v0.4.0 rules apply: only the selected
// ProfileM365 description is checked. Errors quote no module prose.
func word(profile Profile, src ToolWording, based string, w Wording, reviewed bool) (eff ToolWording, published string, err error) {
	eff = src.clone()
	if reviewed {
		switch {
		case !utf8.ValidString(src.Title) || !utf8.ValidString(src.Description):
			return eff, "", errors.New("the module's title or description is not valid UTF-8")
		case w.Based == "":
			return eff, "", errors.New("the wording entry has no Based pin")
		case !wellFormedPin(w.Based):
			return eff, "", errors.New("the wording entry's Based is not a wording-v1 pin")
		case w.Based != based:
			return eff, "", fmt.Errorf("the wording entry is based on %s, but the module now suggests %s; review the new suggestion", w.Based, based)
		case w.Title != "" && !fixedText(w.Title):
			return eff, "", errors.New("the host title is not usable text")
		case w.Description != "" && !fixedText(w.Description):
			return eff, "", errors.New("the host description is not usable text")
		case w.Short != nil && *w.Short != "" && !shortText(*w.Short):
			return eff, "", errors.New("the host short description is not usable text of at most 1,024 code points")
		}
		if w.Title != "" {
			eff.Title = w.Title
		}
		if w.Description != "" {
			eff.Description = w.Description
		}
		switch {
		case w.Short == nil:
		case *w.Short == "":
			eff.Short = nil
		default:
			eff.Short = new(*w.Short)
		}
		if !fixedText(eff.Title) || !fixedText(eff.Description) {
			return eff, "", errors.New("the final title and description must be usable text; supply the missing wording")
		}
	}
	published = eff.Description
	if profile == ProfileM365 {
		if eff.Short != nil {
			published = *eff.Short
		}
		if utf8.RuneCountInString(published) > maxDescription {
			return eff, "", errors.New("the description is longer than 1,024 code points; give a short description")
		}
	}
	return eff, published, nil
}

// shortText reports whether s is a usable short description.
func shortText(s string) bool {
	return fixedText(s) && utf8.RuneCountInString(s) <= maxDescription
}
