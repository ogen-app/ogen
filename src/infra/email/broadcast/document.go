// Package broadcast renders a marketing broadcast: the BlockNote document
// Harbor's editor saves, as email HTML and plain text. Each block type maps
// to a partial of the Maizzle-built broadcast layout, and personal fields are
// filled per contact. Preview, test send and the real send all render here.
package broadcast

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Block is one BlockNote block. Content is inline content for the text
// blocks and absent for the others.
type Block struct {
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Props    map[string]any  `json:"props"`
	Content  json.RawMessage `json:"content,omitempty"`
	Children []Block         `json:"children,omitempty"`
}

// Inline is one piece of inline content: text with styles, a link around
// text, or a personal field.
type Inline struct {
	Type    string         `json:"type"`
	Text    string         `json:"text,omitempty"`
	Styles  map[string]any `json:"styles,omitempty"`
	Href    string         `json:"href,omitempty"`
	Content []Inline       `json:"content,omitempty"`
	Props   map[string]any `json:"props,omitempty"`
}

// Document is a broadcast's blocks in order.
type Document []Block

// Error is a document the renderer refuses, naming the block it is about.
type Error struct {
	BlockID   string
	BlockType string
	Reason    string
}

func (e *Error) Error() string {
	if e.BlockType == "" {
		return "content: " + e.Reason
	}
	if e.BlockID == "" {
		return fmt.Sprintf("block %s: %s", e.BlockType, e.Reason)
	}
	return fmt.Sprintf("block %s (%s): %s", e.BlockType, e.BlockID, e.Reason)
}

// IsInvalid reports whether err is a document the renderer refuses.
func IsInvalid(err error) bool {
	_, ok := errors.AsType[*Error](err)
	return ok
}

func invalid(b *Block, format string, args ...any) error {
	return &Error{BlockID: b.ID, BlockType: b.Type, Reason: fmt.Sprintf(format, args...)}
}

// Parse reads a document. Empty input is an empty document.
func Parse(raw []byte) (Document, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return Document{}, nil
	}
	var doc Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, &Error{Reason: "not a JSON array of blocks: " + err.Error()}
	}
	return doc, nil
}

// Personal fields a document can hold.
const (
	FieldFirstName     = "first_name"
	FieldWorkspaceName = "workspace_name"
	FieldPlan          = "plan"
	FieldSignupDate    = "signup_date"
)

var fieldNames = map[string]bool{FieldFirstName: true, FieldWorkspaceName: true, FieldPlan: true, FieldSignupDate: true}

// palette is the brand colours text can take, by name. default is the
// block's own colour.
var palette = map[string]string{"default": "", "ink": "#151515", "body": "#57534d", "muted": "#8b857c"}

// blockSpec is what a block type allows: inline content, nested children
// (only lists nest), and its props' checks.
type blockSpec struct {
	inline   bool
	children bool
	check    func(b *Block) error
}

var specs = map[string]blockSpec{
	"paragraph":        {inline: true, check: checkText},
	"quote":            {inline: true, check: checkText},
	"heading":          {inline: true, check: checkHeading},
	"bulletListItem":   {inline: true, children: true, check: checkText},
	"numberedListItem": {inline: true, children: true, check: checkText},
	"image":            {check: checkImage},
	"button":           {check: checkButton},
	"releaseItem":      {check: checkReleaseItem},
	"featureHighlight": {check: checkFeature},
	"twoColumns":       {check: checkColumns},
	"promoCode":        {check: checkPromo},
	"event":            {check: checkEvent},
	"divider":          {check: oneOf("color", "rule", "ink")},
	"spacer":           {check: checkSpacer},
}

// Validate checks every block against its type's schema. An unknown block
// type, a missing required prop, a bad link or an unknown field is an
// *Error naming the block.
func Validate(doc Document) error {
	for i := range doc {
		if err := validateBlock(&doc[i], false); err != nil {
			return err
		}
	}
	return nil
}

func validateBlock(b *Block, nested bool) error {
	spec, ok := specs[b.Type]
	if !ok {
		return invalid(b, "this block type can't be sent by email")
	}
	if nested && !spec.children {
		return invalid(b, "only list items can be nested")
	}
	if err := spec.check(b); err != nil {
		return err
	}
	if spec.inline {
		items, err := inlineOf(b)
		if err != nil {
			return err
		}
		if err := checkInline(b, items); err != nil {
			return err
		}
	} else if len(b.Content) > 0 && string(b.Content) != "null" && string(b.Content) != "[]" {
		return invalid(b, "this block holds no text")
	}
	if len(b.Children) > 0 && !spec.children {
		return invalid(b, "this block can't have nested blocks")
	}
	for i := range b.Children {
		if err := validateBlock(&b.Children[i], true); err != nil {
			return err
		}
	}
	return nil
}

// inlineOf decodes a block's inline content.
func inlineOf(b *Block) ([]Inline, error) {
	if len(b.Content) == 0 || string(b.Content) == "null" {
		return nil, nil
	}
	var items []Inline
	if err := json.Unmarshal(b.Content, &items); err != nil {
		return nil, invalid(b, "content isn't inline content")
	}
	return items, nil
}

func checkInline(b *Block, items []Inline) error {
	for _, in := range items {
		switch in.Type {
		case "text":
			if err := checkStyles(b, in.Styles); err != nil {
				return err
			}
		case "link":
			if err := checkHref(b, "link", in.Href, true); err != nil {
				return err
			}
			for _, t := range in.Content {
				if t.Type != "text" {
					return invalid(b, "a link holds only text")
				}
				if err := checkStyles(b, t.Styles); err != nil {
					return err
				}
			}
		case "field":
			if name := str(in.Props, "name"); !fieldNames[name] {
				return invalid(b, "unknown personal field %q", name)
			}
		default:
			return invalid(b, "inline %q can't be sent by email", in.Type)
		}
	}
	return nil
}

func checkStyles(b *Block, styles map[string]any) error {
	if c, ok := styles["textColor"].(string); ok {
		if _, known := palette[c]; !known {
			return invalid(b, "text colour %q isn't a brand colour", c)
		}
	}
	return nil
}

func checkText(b *Block) error {
	if err := oneOf("textAlignment", "left", "center", "right", "justify")(b); err != nil {
		return err
	}
	if c := str(b.Props, "textColor"); c != "" {
		if _, ok := palette[c]; !ok {
			return invalid(b, "text colour %q isn't a brand colour", c)
		}
	}
	return nil
}

func checkHeading(b *Block) error {
	if lvl := intProp(b.Props, "level", 1); lvl < 1 || lvl > 3 {
		return invalid(b, "level must be 1, 2 or 3")
	}
	return checkText(b)
}

func checkImage(b *Block) error {
	if err := checkImageURL(b, "url", str(b.Props, "url"), true); err != nil {
		return err
	}
	if err := checkHref(b, "href", str(b.Props, "href"), false); err != nil {
		return err
	}
	return oneOf("width", "small", "medium", "full")(b)
}

func checkButton(b *Block) error {
	if strings.TrimSpace(str(b.Props, "label")) == "" {
		return invalid(b, "label is required")
	}
	if err := checkHref(b, "href", str(b.Props, "href"), true); err != nil {
		return err
	}
	if err := oneOf("variant", "filled", "outline", "link")(b); err != nil {
		return err
	}
	return oneOf("align", "left", "center")(b)
}

func checkReleaseItem(b *Block) error {
	if strings.TrimSpace(str(b.Props, "title")) == "" {
		return invalid(b, "title is required")
	}
	if err := checkHref(b, "href", str(b.Props, "href"), false); err != nil {
		return err
	}
	return checkImageURL(b, "imageUrl", str(b.Props, "imageUrl"), false)
}

func checkFeature(b *Block) error {
	if strings.TrimSpace(str(b.Props, "title")) == "" {
		return invalid(b, "title is required")
	}
	pos := str(b.Props, "imagePosition")
	if err := checkImageURL(b, "imageUrl", str(b.Props, "imageUrl"), pos == "left" || pos == "right"); err != nil {
		return err
	}
	if err := checkHref(b, "buttonHref", str(b.Props, "buttonHref"), false); err != nil {
		return err
	}
	return oneOf("imagePosition", "left", "right", "top")(b)
}

func checkColumns(b *Block) error {
	for _, side := range []string{"left", "right"} {
		if strings.TrimSpace(str(b.Props, side+"Title")) == "" {
			return invalid(b, "%sTitle is required", side)
		}
		if err := checkHref(b, side+"Href", str(b.Props, side+"Href"), false); err != nil {
			return err
		}
		if err := checkImageURL(b, side+"ImageUrl", str(b.Props, side+"ImageUrl"), false); err != nil {
			return err
		}
	}
	return nil
}

func checkPromo(b *Block) error {
	if strings.TrimSpace(str(b.Props, "code")) == "" {
		return invalid(b, "code is required")
	}
	if d := str(b.Props, "expiresOn"); d != "" {
		if _, err := time.Parse(time.DateOnly, d); err != nil {
			return invalid(b, "expiresOn must be YYYY-MM-DD")
		}
	}
	return nil
}

func checkEvent(b *Block) error {
	if strings.TrimSpace(str(b.Props, "title")) == "" {
		return invalid(b, "title is required")
	}
	if _, err := eventStart(b.Props); err != nil {
		return invalid(b, "%s", err.Error())
	}
	return checkHref(b, "href", str(b.Props, "href"), false)
}

func checkSpacer(b *Block) error {
	switch intProp(b.Props, "size", 32) {
	case 16, 32, 48:
		return nil
	}
	return invalid(b, "size must be 16, 32 or 48")
}

// eventStart reads an event's start in its time zone.
func eventStart(props map[string]any) (time.Time, error) {
	zone := str(props, "timeZone")
	loc := time.UTC
	if zone != "" {
		l, err := time.LoadLocation(zone)
		if err != nil {
			return time.Time{}, fmt.Errorf("unknown time zone %q", zone)
		}
		loc = l
	}
	start, err := time.ParseInLocation("2006-01-02T15:04", str(props, "start"), loc)
	if err != nil {
		return time.Time{}, errors.New("start must be YYYY-MM-DDTHH:MM")
	}
	return start, nil
}

// oneOf checks that prop, when set, is one of allowed.
func oneOf(prop string, allowed ...string) func(b *Block) error {
	return func(b *Block) error {
		if v := str(b.Props, prop); v == "" || slices.Contains(allowed, v) {
			return nil
		}
		return invalid(b, "%s must be one of %s", prop, strings.Join(allowed, ", "))
	}
}

// checkHref checks a link: https, http or mailto.
func checkHref(b *Block, prop, href string, required bool) error {
	href = strings.TrimSpace(href)
	if href == "" {
		if required {
			return invalid(b, "%s is required", prop)
		}
		return nil
	}
	u, err := url.Parse(href)
	if err != nil {
		return invalid(b, "%s isn't a link", prop)
	}
	switch u.Scheme {
	case "https", "http":
		if u.Host == "" {
			return invalid(b, "%s has no host", prop)
		}
	case "mailto":
	default:
		return invalid(b, "%s must be an https, http or mailto link", prop)
	}
	return nil
}

// checkImageURL checks an image address: https only, since mail clients
// block images on plain http.
func checkImageURL(b *Block, prop, src string, required bool) error {
	if strings.TrimSpace(src) == "" {
		if required {
			return invalid(b, "%s is required", prop)
		}
		return nil
	}
	u, err := url.Parse(src)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return invalid(b, "%s must be an https address", prop)
	}
	return nil
}

func str(props map[string]any, key string) string {
	switch v := props[key].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func boolProp(props map[string]any, key string) bool {
	switch v := props[key].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

func intProp(props map[string]any, key string, def int) int {
	switch v := props[key].(type) {
	case float64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// Walk calls fn for every block, nested ones included.
func (d Document) Walk(fn func(b *Block)) {
	var walk func(bs []Block)
	walk = func(bs []Block) {
		for i := range bs {
			fn(&bs[i])
			walk(bs[i].Children)
		}
	}
	walk(d)
}
