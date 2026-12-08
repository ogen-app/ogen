package models

// PlatformOptions are a post's network-specific switches. Every field is
// Telegram's today; the platform's ZernioID decides which keys a post may set.
type PlatformOptions struct {
	// DisableNotification sends the post without a sound.
	DisableNotification bool `json:"disable_notification,omitzero"`
	// LinkPreview shows a card for the first link; nil means on.
	LinkPreview *bool `json:"link_preview,omitempty"`
	// ProtectContent stops subscribers forwarding or saving the post.
	ProtectContent bool `json:"protect_content,omitzero"`
	// MessageThreadID is the forum topic of a supergroup; 0 is General.
	MessageThreadID int `json:"message_thread_id,omitzero"`
	// MessageThreadName is Ogen's label for the topic (Telegram can't list
	// topics, so the name is whatever the author called it).
	MessageThreadName string `json:"message_thread_name,omitempty"`
}

// IsZero reports whether the options set nothing.
func (o *PlatformOptions) IsZero() bool {
	return o == nil || (!o.DisableNotification && o.LinkPreview == nil && !o.ProtectContent &&
		o.MessageThreadID == 0 && o.MessageThreadName == "")
}

// LinkPreviewOn reports whether the first link gets a preview card.
func (o *PlatformOptions) LinkPreviewOn() bool {
	return o == nil || o.LinkPreview == nil || *o.LinkPreview
}

// Equal reports whether two option sets publish the same way. A nil set
// equals an empty one.
func (o *PlatformOptions) Equal(other *PlatformOptions) bool {
	if o.IsZero() || other.IsZero() {
		return o.IsZero() && other.IsZero()
	}
	return o.DisableNotification == other.DisableNotification &&
		o.LinkPreviewOn() == other.LinkPreviewOn() &&
		o.ProtectContent == other.ProtectContent &&
		o.MessageThreadID == other.MessageThreadID &&
		o.MessageThreadName == other.MessageThreadName
}

// WithoutTopic returns a copy that posts to the chat's General topic, as a
// post moved to another account must. Nil when nothing else is left.
func (o *PlatformOptions) WithoutTopic() *PlatformOptions {
	if o == nil {
		return nil
	}
	c := *o
	c.MessageThreadID = 0
	c.MessageThreadName = ""
	if c.IsZero() {
		return nil
	}
	return &c
}
