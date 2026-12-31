package broadcast

import (
	"bytes"
	"cmp"
	"html/template"
	"strconv"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/infra/email/templates"
)

// layout is the Maizzle-built broadcast layout with one partial per block.
var layout = template.Must(template.New("broadcast").
	Delims(templates.LeftDelim, templates.RightDelim).
	Parse(templates.BroadcastLayout))

// Image widths in the 486 px column of the card.
const (
	widthFull   = 486
	widthMedium = 320
	widthSmall  = 200
)

// Recipient is what the personal fields are filled from.
type Recipient struct {
	// Name is the contact's full name; first_name is its first word.
	Name          string
	WorkspaceName string
	Plan          string
	SignupDate    time.Time
}

// Field is one personal field's value, empty when the recipient has none.
func (r Recipient) Field(name string) string {
	switch name {
	case FieldFirstName:
		if f := strings.Fields(r.Name); len(f) > 0 {
			return f[0]
		}
	case FieldWorkspaceName:
		return r.WorkspaceName
	case FieldPlan:
		return r.Plan
	case FieldSignupDate:
		if !r.SignupDate.IsZero() {
			return r.SignupDate.Format("2 Jan 2006")
		}
	}
	return ""
}

// Footer is what the layout's footer says: the topic the email is sent as,
// and the links that change it.
type Footer struct {
	TopicName      string
	PreferencesURL string
	UnsubscribeURL string
	PostalAddress  string
}

// Options is everything a render needs besides the document.
type Options struct {
	PreviewText string
	// Campaign is the utm_campaign links are tagged with (see Slug).
	Campaign  string
	Recipient Recipient
	Footer    Footer
	// Now decides whether a promo code has expired; zero is now.
	Now time.Time
}

// Rendered is an email's HTML and plain text, the HTML's size in bytes, and
// the links it carries.
type Rendered struct {
	HTML  string
	Text  string
	Size  int
	Links []Link
}

// GmailClipBytes is the HTML size above which Gmail clips an email; the
// review warns from WarnBytes.
const (
	GmailClipBytes = 102 * 1024
	WarnBytes      = 90 * 1024
)

// Render validates doc and renders it for one recipient.
func Render(doc Document, opts Options) (Rendered, error) {
	if err := Validate(doc); err != nil {
		return Rendered{}, err
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	r := &renderer{opts: opts}
	view := layoutView{PreviewText: opts.PreviewText, Footer: opts.Footer}
	var text []string
	for _, group := range groupLists(trimTrailingEmpty(doc)) {
		bv, txt := r.block(group)
		if bv == nil {
			continue
		}
		view.Blocks = append(view.Blocks, *bv)
		if txt != "" {
			text = append(text, txt)
		}
	}
	var buf bytes.Buffer
	if err := layout.Execute(&buf, view); err != nil {
		return Rendered{}, err
	}
	text = append(text, footerText(opts.Footer))
	out := Rendered{HTML: buf.String(), Text: strings.Join(text, "\n\n") + "\n", Links: r.links}
	out.Size = len(out.HTML)
	return out, nil
}

// renderer carries one render's options and the links it has tagged.
type renderer struct {
	opts  Options
	links []Link
}

type layoutView struct {
	PreviewText string
	Blocks      []blockView
	Footer      Footer
}

// blockView is one block for the layout: exactly one field is set, and it
// picks the partial.
type blockView struct {
	Paragraph   *textView
	Heading     *textView
	Quote       *textView
	List        *listView
	Image       *imageView
	Button      *buttonView
	ReleaseItem *releaseView
	Feature     *featureView
	Columns     *columnsView
	Promo       *promoView
	Event       *eventView
	Divider     *dividerView
	Spacer      *spacerView
}

type textView struct {
	HTML       template.HTML
	Align      string
	H1, H2, H3 bool
}

type listView struct {
	Ordered bool
	Items   []listItemView
}

type listItemView struct {
	HTML     template.HTML
	Children []*listView
}

type imageView struct {
	URL, Alt, Href, Caption string
	Width                   int
}

type buttonView struct {
	Label, Href, Align                       string
	Filled, FilledWide, Outline, OutlineWide bool
	Link                                     bool
}

type releaseView struct {
	Label, Title, Text, Href, LinkLabel, ImageURL, ImageAlt string
}

type featureView struct {
	ImageURL, ImageAlt, Title, Text, ButtonLabel, ButtonHref string
	ImageLeft, ImageRight, ImageTop                          bool
}

type columnView struct {
	Title, Text, Href, LinkLabel, ImageURL, ImageAlt string
}

type columnsView struct {
	Left, Right columnView
}

type promoView struct {
	Intro, Code, Expires string
}

type eventView struct {
	Month, Day, Title, When, Href, ButtonLabel string
}

type dividerView struct {
	Ink bool
}

type spacerView struct {
	Small, Medium, Large bool
}

// block renders one block, or one run of list items, as its view and its
// plain text. A nil view leaves the block out.
func (r *renderer) block(group []Block) (*blockView, string) {
	b := &group[0]
	p := b.Props
	switch b.Type {
	case "paragraph", "quote", "heading":
		return r.textBlock(b)
	case "bulletListItem", "numberedListItem":
		lv, txt := r.list(group, "")
		return &blockView{List: lv}, txt
	case "image":
		return r.image(b)
	case "button":
		return r.button(b)
	case "releaseItem":
		return r.releaseItem(b)
	case "featureHighlight":
		return r.feature(b)
	case "twoColumns":
		left, lt := r.column(p, "left")
		right, rt := r.column(p, "right")
		return &blockView{Columns: &columnsView{Left: left, Right: right}}, lt + "\n\n" + rt
	case "promoCode":
		return r.promo(b)
	case "event":
		return r.event(b)
	case "divider":
		return &blockView{Divider: &dividerView{Ink: str(p, "color") == "ink"}}, "---"
	case "spacer":
		size := intProp(p, "size", 32)
		return &blockView{Spacer: &spacerView{Small: size == 16, Medium: size == 32, Large: size == 48}}, ""
	}
	return nil, ""
}

func (r *renderer) textBlock(b *Block) (*blockView, string) {
	items, _ := inlineOf(b)
	tv := &textView{HTML: r.inlineHTML(items, str(b.Props, "textColor")), Align: align(b.Props)}
	txt := r.inlineText(items)
	if strings.TrimSpace(txt) == "" {
		tv.HTML = "&nbsp;"
	}
	switch b.Type {
	case "quote":
		return &blockView{Quote: tv}, "> " + txt
	case "heading":
		lvl := intProp(b.Props, "level", 1)
		tv.H1, tv.H2, tv.H3 = lvl == 1, lvl == 2, lvl == 3
		return &blockView{Heading: tv}, txt
	}
	return &blockView{Paragraph: tv}, txt
}

// list renders a run of list items of one kind, with their nested lists.
func (r *renderer) list(items []Block, indent string) (*listView, string) {
	lv := &listView{Ordered: items[0].Type == "numberedListItem"}
	var lines []string
	for i := range items {
		b := &items[i]
		inline, _ := inlineOf(b)
		iv := listItemView{HTML: r.inlineHTML(inline, str(b.Props, "textColor"))}
		marker := "- "
		if lv.Ordered {
			marker = strconv.Itoa(i+1) + ". "
		}
		lines = append(lines, indent+marker+r.inlineText(inline))
		if len(b.Children) > 0 {
			for _, sub := range groupLists(b.Children) {
				child, txt := r.list(sub, indent+"  ")
				iv.Children = append(iv.Children, child)
				lines = append(lines, txt)
			}
		}
		lv.Items = append(lv.Items, iv)
	}
	return lv, strings.Join(lines, "\n")
}

func (r *renderer) image(b *Block) (*blockView, string) {
	p := b.Props
	iv := &imageView{URL: str(p, "url"), Alt: str(p, "alt"), Caption: str(p, "caption"), Width: widthFull}
	switch str(p, "width") {
	case "small":
		iv.Width = widthSmall
	case "medium":
		iv.Width = widthMedium
	}
	txt := ""
	if href := str(p, "href"); href != "" {
		iv.Href = r.track(href, joinLabel("Image", iv.Alt))
		txt = joinLabel(iv.Alt, "") + ": " + iv.Href
	}
	if iv.Caption != "" {
		txt = strings.TrimSpace(txt + "\n" + iv.Caption)
	}
	return &blockView{Image: iv}, txt
}

func (r *renderer) button(b *Block) (*blockView, string) {
	p := b.Props
	label := str(p, "label")
	bv := &buttonView{Label: label, Href: r.track(str(p, "href"), label), Align: "left"}
	if str(p, "align") == "center" {
		bv.Align = "center"
	}
	wide := boolProp(p, "fullWidthOnPhones")
	switch str(p, "variant") {
	case "outline":
		bv.Outline, bv.OutlineWide = !wide, wide
	case "link":
		bv.Link = true
	default:
		bv.Filled, bv.FilledWide = !wide, wide
	}
	return &blockView{Button: bv}, label + ": " + bv.Href
}

func (r *renderer) releaseItem(b *Block) (*blockView, string) {
	p := b.Props
	rv := &releaseView{
		Label: str(p, "label"), Title: str(p, "title"), Text: str(p, "text"),
		LinkLabel: cmp.Or(str(p, "linkLabel"), "Read more"),
		ImageURL:  str(p, "imageUrl"), ImageAlt: str(p, "imageAlt"),
	}
	lines := []string{joinLabel(strings.ToUpper(rv.Label), rv.Title)}
	if rv.Label == "" {
		lines[0] = rv.Title
	}
	if rv.Text != "" {
		lines = append(lines, rv.Text)
	}
	if href := str(p, "href"); href != "" {
		rv.Href = r.track(href, joinLabel(rv.LinkLabel, rv.Title))
		lines = append(lines, rv.LinkLabel+": "+rv.Href)
	}
	return &blockView{ReleaseItem: rv}, strings.Join(lines, "\n")
}

func (r *renderer) feature(b *Block) (*blockView, string) {
	p := b.Props
	fv := &featureView{
		ImageURL: str(p, "imageUrl"), ImageAlt: str(p, "imageAlt"),
		Title: str(p, "title"), Text: str(p, "text"), ButtonLabel: cmp.Or(str(p, "buttonLabel"), "Learn more"),
	}
	switch pos := str(p, "imagePosition"); {
	case fv.ImageURL == "" || pos == "top":
		fv.ImageTop = true
	case pos == "right":
		fv.ImageRight = true
	default:
		fv.ImageLeft = true
	}
	lines := []string{fv.Title}
	if fv.Text != "" {
		lines = append(lines, fv.Text)
	}
	if href := str(p, "buttonHref"); href != "" {
		fv.ButtonHref = r.track(href, joinLabel(fv.ButtonLabel, fv.Title))
		lines = append(lines, fv.ButtonLabel+": "+fv.ButtonHref)
	}
	return &blockView{Feature: fv}, strings.Join(lines, "\n")
}

func (r *renderer) column(p map[string]any, side string) (columnView, string) {
	cv := columnView{
		Title: str(p, side+"Title"), Text: str(p, side+"Text"),
		LinkLabel: cmp.Or(str(p, side+"LinkLabel"), "Read more"),
		ImageURL:  str(p, side+"ImageUrl"), ImageAlt: str(p, side+"ImageAlt"),
	}
	lines := []string{cv.Title}
	if cv.Text != "" {
		lines = append(lines, cv.Text)
	}
	if href := str(p, side+"Href"); href != "" {
		cv.Href = r.track(href, joinLabel(cv.LinkLabel, cv.Title))
		lines = append(lines, cv.LinkLabel+": "+cv.Href)
	}
	return cv, strings.Join(lines, "\n")
}

func (r *renderer) promo(b *Block) (*blockView, string) {
	p := b.Props
	pv := &promoView{Intro: str(p, "intro"), Code: str(p, "code")}
	if d := str(p, "expiresOn"); d != "" {
		until, _ := time.Parse(time.DateOnly, d)
		if r.opts.Now.UTC().Format(time.DateOnly) > d {
			return nil, ""
		}
		pv.Expires = "Use it by " + until.Format("2 Jan 2006")
	}
	lines := []string{}
	if pv.Intro != "" {
		lines = append(lines, pv.Intro)
	}
	lines = append(lines, "Code: "+pv.Code)
	if pv.Expires != "" {
		lines = append(lines, pv.Expires)
	}
	return &blockView{Promo: pv}, strings.Join(lines, "\n")
}

func (r *renderer) event(b *Block) (*blockView, string) {
	p := b.Props
	start, _ := eventStart(p)
	when := start.Format("Mon 2 Jan · 15:04 MST")
	if place := str(p, "place"); place != "" {
		when += " · " + place
	}
	ev := &eventView{
		Month: strings.ToUpper(start.Format("Jan")), Day: start.Format("2"),
		Title: str(p, "title"), When: when, ButtonLabel: cmp.Or(str(p, "buttonLabel"), "Save a seat"),
	}
	lines := []string{ev.Title, when}
	if href := str(p, "href"); href != "" {
		ev.Href = r.track(href, joinLabel(ev.ButtonLabel, ev.Title))
		lines = append(lines, ev.ButtonLabel+": "+ev.Href)
	}
	return &blockView{Event: ev}, strings.Join(lines, "\n")
}

func footerText(f Footer) string {
	lines := []string{
		"—",
		"You get this because you're subscribed to " + f.TopicName + ".",
		"Manage email preferences: " + f.PreferencesURL,
		"Unsubscribe from " + f.TopicName + ": " + f.UnsubscribeURL,
	}
	addr := "Ogen"
	if f.PostalAddress != "" {
		addr += " · " + f.PostalAddress
	}
	return strings.Join(append(lines, addr), "\n")
}

// groupLists splits blocks into runs: consecutive list items of one kind
// form one list, every other block stands alone.
func groupLists(blocks []Block) [][]Block {
	var out [][]Block
	for i := 0; i < len(blocks); {
		j := i + 1
		if isListItem(blocks[i].Type) {
			for j < len(blocks) && blocks[j].Type == blocks[i].Type {
				j++
			}
		}
		out = append(out, blocks[i:j])
		i = j
	}
	return out
}

func isListItem(t string) bool { return t == "bulletListItem" || t == "numberedListItem" }

// trimTrailingEmpty drops the empty paragraphs an editor leaves at the end.
func trimTrailingEmpty(doc Document) Document {
	for len(doc) > 0 {
		last := &doc[len(doc)-1]
		if last.Type != "paragraph" {
			break
		}
		items, _ := inlineOf(last)
		if len(items) > 0 {
			break
		}
		doc = doc[:len(doc)-1]
	}
	return doc
}

func align(props map[string]any) string {
	switch a := str(props, "textAlignment"); a {
	case "center", "right", "justify":
		return a
	}
	return "left"
}
