package broadcast

import (
	"html"
	"html/template"
	"strings"
)

// inlineHTML renders inline content as HTML, filling personal fields and
// tagging links. color is the block's own text colour, empty for the
// partial's.
func (r *renderer) inlineHTML(items []Inline, color string) template.HTML {
	var sb strings.Builder
	for _, in := range items {
		switch in.Type {
		case "text":
			sb.WriteString(styled(textHTML(in.Text), in.Styles))
		case "link":
			var inner strings.Builder
			for _, t := range in.Content {
				inner.WriteString(styled(textHTML(t.Text), t.Styles))
			}
			href := r.track(in.Href, plainText(in.Content))
			sb.WriteString(`<a href="` + html.EscapeString(href) + `" style="color:#151515;text-decoration:underline;">` + inner.String() + `</a>`)
		case "field":
			sb.WriteString(textHTML(r.field(in.Props)))
		}
	}
	out := sb.String()
	if c := palette[color]; c != "" {
		out = `<span style="color:` + c + `;">` + out + `</span>`
	}
	//nolint:gosec // every piece is escaped above; the markup is ours.
	return template.HTML(out)
}

// inlineText renders inline content as plain text: a link's address follows
// its words unless they are the address.
func (r *renderer) inlineText(items []Inline) string {
	var sb strings.Builder
	for _, in := range items {
		switch in.Type {
		case "text":
			sb.WriteString(in.Text)
		case "link":
			words := plainText(in.Content)
			href := r.withUTM(in.Href)
			sb.WriteString(words)
			if words != in.Href && words != href {
				sb.WriteString(" (" + href + ")")
			}
		case "field":
			sb.WriteString(r.field(in.Props))
		}
	}
	return sb.String()
}

// field is a personal field's value for the recipient, or its fallback.
func (r *renderer) field(props map[string]any) string {
	if v := r.opts.Recipient.Field(str(props, "name")); v != "" {
		return v
	}
	return str(props, "fallback")
}

func plainText(items []Inline) string {
	var sb strings.Builder
	for _, t := range items {
		sb.WriteString(t.Text)
	}
	return sb.String()
}

// textHTML escapes text and keeps its line breaks.
func textHTML(s string) string {
	return strings.ReplaceAll(html.EscapeString(s), "\n", "<br>")
}

// styled wraps escaped text in the tags its styles ask for.
func styled(s string, styles map[string]any) string {
	if s == "" {
		return s
	}
	if c := palette[str(styles, "textColor")]; c != "" {
		s = `<span style="color:` + c + `;">` + s + `</span>`
	}
	if boolProp(styles, "strike") {
		s = "<s>" + s + "</s>"
	}
	if boolProp(styles, "underline") {
		s = "<u>" + s + "</u>"
	}
	if boolProp(styles, "italic") {
		s = "<em>" + s + "</em>"
	}
	if boolProp(styles, "bold") {
		s = `<strong style="font-weight:600;color:#151515;">` + s + "</strong>"
	}
	return s
}
