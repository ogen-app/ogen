package assistantkit

import "github.com/ogen-app/ogen/src/kernel/textdiff"

// Card is what an offer's card shows beyond its summary: the button that
// confirms it, what it draws on and what it will make. Every field is
// optional; a card without one shows the summary and a plain confirm.
//
// The prose fields (Verb, Meta, Footnote, a row's Value, Widen's Note and
// Label) are English. Each comes with the facts it is worded from, so a
// client words the card in its own language and keeps the prose only for a
// slug it doesn't know. The prose stays for one release, then goes.
type Card struct {
	// Verb names the confirm button, e.g. "Create campaign", "Draft 5 posts".
	Verb string `json:"verb,omitempty"`
	// Action is what the button does, one of the CardAction slugs, and Count
	// how many things it does it to; Verb is the two in words.
	Action string `json:"action,omitempty"`
	Count  int    `json:"count,omitzero"`
	// Item is what Count counts when Action doesn't say, one of the CardItem
	// slugs, e.g. fact for "Remove 6 facts".
	Item string `json:"item,omitempty"`
	// Meta follows the headline, e.g. "from this brochure", "from 4 assets".
	Meta string `json:"meta,omitempty"`
	// DrawsOn is what Meta names, one of the CardDrawsOn slugs. Empty when
	// the card has no Meta.
	DrawsOn string `json:"drawsOn,omitempty"`
	// Rows are the offer's details, in order.
	Rows []CardRow `json:"rows,omitempty"`
	// Sources are the assets the work draws on.
	Sources []CardSource `json:"sources,omitempty"`
	// Footnote closes the card, e.g. what happens after the yes.
	Footnote string `json:"footnote,omitempty"`
	// FootnoteKey is which footnote, one of the CardFootnote slugs, and
	// FootnoteCount the number it is worded with.
	FootnoteKey   string `json:"footnoteKey,omitempty"`
	FootnoteCount int    `json:"footnoteCount,omitzero"`
	// Widen offers the same work over more sources than the narrow default
	// it was offered on, e.g. the campaign's assets instead of the open one.
	Widen *CardWiden `json:"widen,omitempty"`
	// Trail is how each example the work learns from came to be, shown
	// before the yes; the tool's result carries the same trail after it.
	Trail []TrailStep `json:"trail,omitempty"`
}

// The card actions: what the confirm button does.
const (
	// CardActionDraftPosts drafts Count finished posts.
	CardActionDraftPosts = "draft_posts"
	// CardActionPlanIdeas plans Count ideas.
	CardActionPlanIdeas = "plan_ideas"
	// CardActionGeneratePlan regenerates the campaign's content plan.
	CardActionGeneratePlan = "generate_plan"
	// CardActionCreateCampaign creates a campaign.
	CardActionCreateCampaign = "create_campaign"
	// CardActionTag adds tags to Count assets, and may remove some too.
	CardActionTag = "tag"
	// CardActionUntag only removes tags from Count assets.
	CardActionUntag = "untag"
	// CardActionReadBrand reads the brand off a website and assets.
	CardActionReadBrand = "read_brand"
	// CardActionAnswerQuestions answers Count of a brand reading's questions.
	CardActionAnswerQuestions = "answer_questions"
	// CardActionAdd, CardActionUpdate and CardActionRemove add, update or
	// remove Count of the card's Item.
	CardActionAdd    = "add"
	CardActionUpdate = "update"
	CardActionRemove = "remove"
	// CardActionEditBrand makes Count brand changes of more than one kind;
	// its change rows say which.
	CardActionEditBrand = "edit_brand"
	// CardActionMove moves Count posts to new dates; its move rows say
	// which days.
	CardActionMove = "move"
	// CardActionAdapt creates Count drafts adapted from a post; its
	// adaptation rows say which.
	CardActionAdapt = "adapt"
	// CardActionCarryOver saves an original's change into Count of its
	// adaptations; its carry rows say which.
	CardActionCarryOver = "carry_over"
)

// The things a card or a row counts.
const (
	CardItemFact     = "fact"
	CardItemVoice    = "voice"
	CardItemAudience = "audience"
)

// What a card's Meta names.
const (
	// CardDrawsOnSources is the card's Sources: "from <title>" for one,
	// "from N assets" for more.
	CardDrawsOnSources = "sources"
	// CardDrawsOnResearch is the research in this chat.
	CardDrawsOnResearch = "research"
)

// The card footnotes.
const (
	// CardFootnoteCampaignSources: the FootnoteCount assets become the new
	// campaign's sources; no posts yet, a content plan can follow.
	CardFootnoteCampaignSources = "campaign_sources"
	// CardFootnoteDraftsLand: the FootnoteCount drafts land in the campaign,
	// ready to edit.
	CardFootnoteDraftsLand = "drafts_land"
	// CardFootnoteBrandReading: the reading runs in the background and takes
	// about two minutes.
	CardFootnoteBrandReading = "brand_reading"
)

// The kinds of card row.
const (
	// CardRowDestination is where the work lands: a campaign, platforms.
	CardRowDestination = "destination"
	// CardRowType is the kind of thing made, e.g. a campaign type.
	CardRowType = "type"
	// CardRowDates is when, with Start and End and the reason in Note.
	CardRowDates = "dates"
	// CardRowGrounding is what the work is grounded in.
	CardRowGrounding = "grounding"
	// CardRowTags is the tags added or removed.
	CardRowTags = "tags"
	// CardRowRecipient is someone the work is sent to, with how they're
	// reached in Note.
	CardRowRecipient = "recipient"
	// CardRowPost is a post the work changes: its title, and its status,
	// platform and date in Note.
	CardRowPost = "post"
	// CardRowMedia is what happens to a post's media.
	CardRowMedia = "media"
	// CardRowPlatform is a platform and the post types it will run.
	CardRowPlatform = "platform"
	// CardRowFixes is what else the work puts right.
	CardRowFixes = "fixes"
	// CardRowPosts is posts the work leaves as they are, with what happens
	// to them in Note, e.g. "they stay, flagged".
	CardRowPosts = "posts"
	// CardRowWebsite is a website the work reads: its homepage and up to
	// nine pages.
	CardRowWebsite = "website"
	// CardRowAnswer is an answer, with its question in Label and where it
	// came from in Note; no Note means the user said it.
	CardRowAnswer = "answer"
	// CardRowChange is Count of Item the work will add, update or remove, by
	// Action, naming the first few in Names.
	CardRowChange = "change"
	// CardRowKept is something the work leaves alone on purpose, with why in
	// Note.
	CardRowKept = "kept"
	// CardRowMove is Count posts moving from the day Start to the day End;
	// Start is empty for posts with no date yet.
	CardRowMove = "move"
	// CardRowAdaptation is a draft the work will create, in Adaptation.
	CardRowAdaptation = "adaptation"
	// CardRowCarry is an adaptation the work will change, in Carry.
	CardRowCarry = "carry"
)

// CardRow is one detail of an offer. Kind lets the client label and lay it
// out; Value is the detail as English text, and the fields after Note are
// the facts it is worded from.
type CardRow struct {
	Kind string `json:"kind"`
	// Label is what Value answers, e.g. an answer row's question, as asked.
	Label string `json:"label,omitempty"`
	Value string `json:"value"`
	// Note explains the value, e.g. why those dates. The model writes it,
	// like the reply.
	Note string `json:"note,omitempty"`
	// Start and End are a dates row's days, YYYY-MM-DD, for the client to
	// format.
	Start string `json:"start,omitempty"`
	End   string `json:"end,omitempty"`
	// Spread marks a dates row with no day picked: the work is spread from
	// Start to End.
	Spread bool `json:"spread,omitzero"`
	// Platforms are a destination row's platforms, by their names, and
	// Campaign the campaign's name when the work lands in one.
	Platforms []string `json:"platforms,omitempty"`
	Campaign  string   `json:"campaign,omitempty"`
	// Add and Remove are a tags row's tag names.
	Add    []string `json:"add,omitempty"`
	Remove []string `json:"remove,omitempty"`
	// NotGrounded marks a grounding row for work no asset grounds.
	NotGrounded bool `json:"notGrounded,omitzero"`
	// Item, Action and Count are a change row's: Count of Item, one of the
	// CardItem slugs, to add, update or remove. Names are the first few by
	// their names; Count less them is how many more.
	Item   string   `json:"item,omitempty"`
	Action string   `json:"action,omitempty"`
	Count  int      `json:"count,omitzero"`
	Names  []string `json:"names,omitempty"`
	// Was is the row's Count on the offer this card replaces, on a card
	// made afresh because what that one was made on changed; nil on any
	// other card, and on a row the replaced card didn't have.
	Was *int `json:"was,omitempty"`
	// Adaptation is an adaptation row's draft, Carry a carry row's change
	// and Skip why a kept row is left out.
	Adaptation *CardAdaptation `json:"adaptation,omitempty"`
	Carry      *CardCarry      `json:"carry,omitempty"`
	Skip       *CardSkip       `json:"skip,omitempty"`
}

// CardAdaptation is a draft an adapt offer creates: where it goes, what
// kind of post it is, how many thread posts or slides it has (0 for a single
// post), when it is scheduled (RFC 3339, empty when it isn't), the start of
// its copy, and a constraint the user should know of, one of the CardNote
// slugs.
type CardAdaptation struct {
	PlatformID      string `json:"platformId"`
	SocialAccountID string `json:"socialAccountId"`
	AccountName     string `json:"accountName"`
	PostType        string `json:"postType"`
	Parts           int    `json:"parts"`
	ScheduledAt     string `json:"scheduledAt"`
	Preview         string `json:"preview"`
	Note            string `json:"note"`
}

// The constraints on an offered adaptation.
const (
	// CardNoteNeedsImage and CardNoteNeedsVideo: its post type needs media
	// the original doesn't have.
	CardNoteNeedsImage = "needs_image"
	CardNoteNeedsVideo = "needs_video"
	// CardNoteBoardRequired: a Pinterest account with no default board;
	// it matters once the post is scheduled.
	CardNoteBoardRequired = "board_required"
	// CardNoteCaptionLimit: Telegram with media, kept within the caption
	// limit.
	CardNoteCaptionLimit = "caption_limit"
)

// CardCarry is an adaptation a carry-over offer changes: its post, where it
// goes, its thread length (0 for a single post), the 1-based thread posts
// whose text changes, and the runs of lines as they are and as they will be.
type CardCarry struct {
	PostID          string            `json:"postId"`
	PlatformID      string            `json:"platformId"`
	SocialAccountID string            `json:"socialAccountId"`
	AccountName     string            `json:"accountName"`
	ThreadPosts     int               `json:"threadPosts"`
	ChangedPosts    []int             `json:"changedPosts"`
	Lines           []textdiff.Change `json:"lines"`
}

// CardSkip is why a kept row is left out, by its code, and what it is about:
// an account on a platform, or a post.
type CardSkip struct {
	Code            string `json:"code"`
	PlatformID      string `json:"platformId,omitempty"`
	SocialAccountID string `json:"socialAccountId,omitempty"`
	PostID          string `json:"postId,omitempty"`
}

// markWas gives each of c's counted rows its count on old, the card c
// replaces. Rows match by what they are about, not by their words, which
// carry the count.
func (c *Card) markWas(old *Card) {
	if c == nil || old == nil {
		return
	}
	counts := make(map[rowKey]int, len(old.Rows))
	for _, r := range old.Rows {
		counts[r.key()] = r.Count
	}
	for i := range c.Rows {
		if n, ok := counts[c.Rows[i].key()]; ok && (n > 0 || c.Rows[i].Count > 0) {
			c.Rows[i].Was = new(n)
		}
	}
}

// rowKey is what a row is about, the same on a card and its replacement.
type rowKey struct {
	kind, label, start, end, item, action, campaign string
}

func (r CardRow) key() rowKey {
	return rowKey{r.Kind, r.Label, r.Start, r.End, r.Item, r.Action, r.Campaign}
}

// CardSource is one asset an offer draws on. Type is the asset's kind, for
// its badge: PDF, DOC, IMG, AUDIO, URL or MD.
type CardSource struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Type  string `json:"type,omitempty"`
}

// CardWiden is a wider source the card offers. Label is the button, e.g.
// "Use the campaign's 6 assets", and Count the assets it names; Instruction
// is the turn the client sends when it is pressed.
type CardWiden struct {
	Note        string `json:"note"`
	Label       string `json:"label"`
	Count       int    `json:"count"`
	Instruction string `json:"instruction"`
}
