package models

// FeedbackEmailView is what a feedback email to a tester shows: the items it
// is about, each already worded. One email lists every item a call changed
// for the same tester.
type FeedbackEmailView struct {
	Items []FeedbackEmailItem `json:"items"`
}

// FeedbackEmailItem is one item in a feedback email.
type FeedbackEmailItem struct {
	DisplayID string `json:"display_id"`
	Title     string `json:"title"`
	// Label is how the tester sees the item's status ("Fixed", "Not planned").
	Label string `json:"label"`
	// Reason words a rejection ("Works as intended"); empty otherwise.
	Reason string `json:"reason,omitempty"`
	// Message is the Ogen team's reply carried with the change, and
	// MessageAuthor how it is signed.
	Message       string `json:"message,omitempty"`
	MessageAuthor string `json:"message_author,omitempty"`
	URL           string `json:"url"`
}
