package zernio

import "strings"

// Reason codes for a publish Zernio or the network refused. They prefix
// posts.failure_reason ("<code>: <message>") so the UI can say what went wrong
// and offer the fix.
const (
	FailureLinkUnreachable   = "link_unreachable"
	FailureLinkInvalid       = "link_invalid"
	FailureBoardMissing      = "board_missing"
	FailureDailyLimit        = "daily_limit"
	FailureDuplicateContent  = "duplicate_content"
	FailureReconnectRequired = "reconnect_required"
)

// failurePatterns maps fragments of Zernio's per-platform error text (lower
// case) to a reason code, first match wins.
var failurePatterns = []struct{ fragment, code string }{
	{"unable to reach the url", FailureLinkUnreachable},
	{"invalid url", FailureLinkInvalid},
	{"requires a boardid", FailureBoardMissing},
	{"board not found", FailureBoardMissing},
	{"rate limit", FailureDailyLimit},
	{"daily limit", FailureDailyLimit},
	{"duplicate", FailureDuplicateContent},
	{"reconnect", FailureReconnectRequired},
	{"token expired", FailureReconnectRequired},
}

// FailureCode classifies an error message from Zernio; "" when it matches no
// known cause.
func FailureCode(message string) string {
	m := strings.ToLower(message)
	for _, p := range failurePatterns {
		if strings.Contains(m, p.fragment) {
			return p.code
		}
	}
	return ""
}

// FailureReason is the failure_reason for a failed job: the first platform
// error with a known cause as "<code>: <message>", else "".
func (j *Job) FailureReason() string {
	for _, o := range j.Platforms {
		if code := FailureCode(o.ErrorMessage); code != "" {
			return code + ": " + o.ErrorMessage
		}
	}
	return ""
}
