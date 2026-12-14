package more_like_these

import (
	"strings"
	"testing"
)

func TestSystem_Language(t *testing.T) {
	if got := system(Request{Language: "de"}); !strings.HasSuffix(got, "Write all content in German (de). If the user's request or instruction explicitly asks for another language, write that request in that language instead. The language the request itself is typed in is not such a request.") {
		t.Errorf("a campaign's ideas must follow its language:\n%s", got)
	}
	if got := system(Request{}); !strings.HasSuffix(got, "Write in the language of the examples.") {
		t.Errorf("without a campaign language the ideas follow the examples:\n%s", got)
	}
}
