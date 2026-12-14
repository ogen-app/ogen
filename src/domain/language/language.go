// Package language is the catalog of languages Ogen writes campaign content
// in. A campaign stores one ISO 639-1 code from it; every writing flow renders
// that code into its prompt through PromptName.
package language

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Default is the language Ogen writes in when a campaign has none.
const Default = "en"

// Language is one entry of the catalog.
type Language struct {
	Code       string `json:"code"`
	Name       string `json:"name"`
	NativeName string `json:"native_name"`
}

// catalog holds the 24 official EU languages plus eight more European ones.
var catalog = []Language{
	{"bg", "Bulgarian", "Български"},
	{"bs", "Bosnian", "Bosanski"},
	{"ca", "Catalan", "Català"},
	{"cs", "Czech", "Čeština"},
	{"da", "Danish", "Dansk"},
	{"de", "German", "Deutsch"},
	{"el", "Greek", "Ελληνικά"},
	{"en", "English", "English"},
	{"es", "Spanish", "Español"},
	{"et", "Estonian", "Eesti"},
	{"fi", "Finnish", "Suomi"},
	{"fr", "French", "Français"},
	{"ga", "Irish", "Gaeilge"},
	{"hr", "Croatian", "Hrvatski"},
	{"hu", "Hungarian", "Magyar"},
	{"is", "Icelandic", "Íslenska"},
	{"it", "Italian", "Italiano"},
	{"lt", "Lithuanian", "Lietuvių"},
	{"lv", "Latvian", "Latviešu"},
	{"mk", "Macedonian", "Македонски"},
	{"mt", "Maltese", "Malti"},
	{"nl", "Dutch", "Nederlands"},
	{"no", "Norwegian", "Norsk"},
	{"pl", "Polish", "Polski"},
	{"pt", "Portuguese", "Português"},
	{"ro", "Romanian", "Română"},
	{"sk", "Slovak", "Slovenčina"},
	{"sl", "Slovenian", "Slovenščina"},
	{"sq", "Albanian", "Shqip"},
	{"sr", "Serbian", "Српски"},
	{"sv", "Swedish", "Svenska"},
	{"uk", "Ukrainian", "Українська"},
}

var (
	byCode = func() map[string]Language {
		m := make(map[string]Language, len(catalog))
		for _, l := range catalog {
			m[l.Code] = l
		}
		return m
	}()
	// byName maps every folded English and native name to its code.
	byName = func() map[string]string {
		m := make(map[string]string, 2*len(catalog))
		for _, l := range catalog {
			m[Fold(l.Name)] = l.Code
			m[Fold(l.NativeName)] = l.Code
		}
		return m
	}()
)

// All returns the catalog ordered by English name.
func All() []Language {
	out := slices.Clone(catalog)
	slices.SortFunc(out, func(a, b Language) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// Lookup returns the catalog entry for an exact, lower-case code.
func Lookup(code string) (Language, bool) {
	l, ok := byCode[code]
	return l, ok
}

// Normalize maps what someone typed to a catalog code: a code in any case, a
// code with a region ("de-DE", "pt_BR"), or the English or native name with or
// without accents. Blank input returns "" and true, meaning "not picked".
func Normalize(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", true
	}
	lower := strings.ToLower(s)
	if _, ok := byCode[lower]; ok {
		return lower, true
	}
	if base, _, found := strings.Cut(strings.ReplaceAll(lower, "_", "-"), "-"); found {
		if _, ok := byCode[base]; ok {
			return base, true
		}
	}
	if code, ok := byName[Fold(s)]; ok {
		return code, true
	}
	return "", false
}

// PromptName renders a code for a prompt, e.g. "German (de)". An empty or
// unknown code renders the default language.
func PromptName(code string) string {
	l, ok := byCode[code]
	if !ok {
		l = byCode[Default]
	}
	return l.Name + " (" + l.Code + ")"
}

// Fold lower-cases s and strips combining marks, so "Español" and "espanol"
// compare equal.
func Fold(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(strings.ToLower(strings.TrimSpace(s))) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
