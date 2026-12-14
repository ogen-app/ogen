package flowkit

import "github.com/ogen-app/ogen/src/domain/language"

// LanguageRule is the one instruction every writing flow gives about language:
// write in the campaign's language unless the request explicitly names
// another. Templates render it before any user instruction, so the request can
// still override it. An empty code writes in the default language.
func LanguageRule(code string) string {
	return "Write all content in " + language.PromptName(code) + ". " +
		"If the user's request or instruction explicitly asks for another language, write that request in that language instead. " +
		"The language the request itself is typed in is not such a request."
}
