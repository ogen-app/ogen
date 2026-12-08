package models

import "reflect"

// PlatformOptions are a post's network-specific switches: Telegram's flat
// fields, and Pinterest's under Pinterest. The platform's ZernioID decides
// which ones a post may set.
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

	// Pinterest is a pin's own settings.
	Pinterest *PinterestOptions `json:"pinterest,omitempty"`
}

// PinterestOptions are a pin's own settings.
type PinterestOptions struct {
	// BoardID is the board the pin goes to; empty uses the campaign's default
	// board for the account, then the account's. BoardName is kept for display
	// when the board list isn't loaded.
	BoardID   string `json:"board_id,omitempty"`
	BoardName string `json:"board_name,omitempty"`
	// IsAIGenerated adds Pinterest's AI-modified label to the pin.
	IsAIGenerated bool `json:"is_ai_generated,omitzero"`
	// A video pin's cover: a frame of the video (milliseconds in) or an image
	// URL. CoverURL wins when both are set.
	CoverKeyFrameMS *int   `json:"cover_key_frame_ms,omitempty"`
	CoverURL        string `json:"cover_url,omitempty"`
}

// IsZero reports whether the options set nothing.
func (o *PlatformOptions) IsZero() bool {
	return o == nil || (!o.HasTelegram() && o.Pinterest == nil)
}

// HasTelegram reports whether any of Telegram's switches is set.
func (o *PlatformOptions) HasTelegram() bool {
	return o != nil && (o.DisableNotification || o.LinkPreview != nil || o.ProtectContent ||
		o.MessageThreadID != 0 || o.MessageThreadName != "")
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
		o.MessageThreadName == other.MessageThreadName &&
		reflect.DeepEqual(o.Pinterest, other.Pinterest)
}

// WithoutTopic returns a copy that posts to the chat's General topic, as a
// post moved to another account must. Nil when nothing else is left.
func (o *PlatformOptions) WithoutTopic() *PlatformOptions {
	if o == nil {
		return nil
	}
	c := o.clone()
	c.MessageThreadID = 0
	c.MessageThreadName = ""
	if c.IsZero() {
		return nil
	}
	return c
}

// ForAnotherAccount returns the options a post keeps when it moves to another
// account: no forum topic and no Pinterest board, which both belong to the
// old account. Nil when nothing else is left.
func (o *PlatformOptions) ForAnotherAccount() *PlatformOptions {
	c := o.WithoutTopic()
	if c == nil || c.Pinterest == nil {
		return c
	}
	c.Pinterest.BoardID, c.Pinterest.BoardName = "", ""
	return c
}

// PinterestOptions returns the pin's settings, or nil.
func (o *PlatformOptions) PinterestOptions() *PinterestOptions {
	if o == nil {
		return nil
	}
	return o.Pinterest
}

// PinterestBoardID is the board the post names, or "".
func (o *PlatformOptions) PinterestBoardID() string {
	if p := o.PinterestOptions(); p != nil {
		return p.BoardID
	}
	return ""
}

// clone deep-copies the options, so a copy never shares the original's
// pointers.
func (o *PlatformOptions) clone() *PlatformOptions {
	c := *o
	if o.LinkPreview != nil {
		c.LinkPreview = new(*o.LinkPreview)
	}
	if o.Pinterest != nil {
		pin := *o.Pinterest
		if pin.CoverKeyFrameMS != nil {
			pin.CoverKeyFrameMS = new(*pin.CoverKeyFrameMS)
		}
		c.Pinterest = &pin
	}
	return &c
}

// Clone returns a deep copy, or nil.
func (o *PlatformOptions) Clone() *PlatformOptions {
	if o == nil {
		return nil
	}
	return o.clone()
}
