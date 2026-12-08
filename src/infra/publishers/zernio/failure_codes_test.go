package zernio

import "testing"

func TestFailureCode(t *testing.T) {
	for msg, want := range map[string]string{
		"Unable to reach the URL https://ogen.app/x":                          FailureLinkUnreachable,
		"Invalid URL or request data.":                                        FailureLinkInvalid,
		"Pinterest requires a boardId. Provide platformSpecificData.boardId.": FailureBoardMissing,
		"Pinterest rate limit reached.":                                       FailureDailyLimit,
		"zernio: HTTP 409: duplicate_content":                                 FailureDuplicateContent,
		"Something else broke":                                                "",
	} {
		if got := FailureCode(msg); got != want {
			t.Errorf("FailureCode(%q) = %q, want %q", msg, got, want)
		}
	}
}

func TestJobFailureReason(t *testing.T) {
	j := &Job{Platforms: []PlatformOutcome{
		{Platform: "pinterest", ErrorMessage: "boom"},
		{Platform: "pinterest", ErrorMessage: "Unable to reach the URL"},
	}}
	if got, want := j.FailureReason(), "link_unreachable: Unable to reach the URL"; got != want {
		t.Errorf("FailureReason = %q, want %q", got, want)
	}
	if got := (&Job{}).FailureReason(); got != "" {
		t.Errorf("no platforms: %q", got)
	}
}
