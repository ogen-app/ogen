package broadcast

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func fixture(t *testing.T) Document {
	t.Helper()
	raw, err := os.ReadFile("testdata/every_block.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func opts() Options {
	return Options{
		PreviewText: "Write once, post everywhere",
		Campaign:    Slug("What’s new in Ogen · December"),
		Recipient:   Recipient{Name: "Anna Petrenko", WorkspaceName: "Brightside Bakery", Plan: "Pro", SignupDate: time.Date(2026, 10, 14, 9, 0, 0, 0, time.UTC)},
		Footer: Footer{
			TopicName: "Product updates", PreferencesURL: "https://api.getogen.com/api/email/preferences?token=p",
			UnsubscribeURL: "https://api.getogen.com/api/email/unsubscribe?token=u&topic=product_updates", PostalAddress: "1 Main St, Kyiv",
		},
		Now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC),
	}
}

// TestRenderBlocksGolden renders each block of the fixture on its own and
// compares its partial's HTML and its plain text with the golden files.
// Run with -update to rewrite them after a deliberate change.
func TestRenderBlocksGolden(t *testing.T) {
	doc := fixture(t)
	for _, group := range groupLists(doc) {
		b := group[0]
		t.Run(b.Type+"-"+b.ID, func(t *testing.T) {
			r := &renderer{opts: opts()}
			view, text := r.block(group)
			var html bytes.Buffer
			if view != nil {
				if err := layout.ExecuteTemplate(&html, "block", view); err != nil {
					t.Fatal(err)
				}
			}
			golden(t, b.Type+"-"+b.ID+".html", strings.TrimSpace(html.String()))
			golden(t, b.Type+"-"+b.ID+".txt", text)
		})
	}
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if got+"\n" != string(want) {
		t.Errorf("%s differs from the golden file:\n got: %s\nwant: %s", name, got, want)
	}
}

func TestRenderDocument(t *testing.T) {
	out, err := Render(fixture(t), opts())
	if err != nil {
		t.Fatal(err)
	}
	if out.Size != len(out.HTML) || out.Size == 0 {
		t.Errorf("size = %d, html is %d bytes", out.Size, len(out.HTML))
	}
	for _, want := range []string{
		"Write once, post everywhere", // preheader
		"Hi Anna, here’s what shipped for Brightside Bakery",
		"&lt;b&gt;&amp;&lt;/b&gt;", // text is escaped
		"Product updates",
		"https://api.getogen.com/api/email/unsubscribe?token=u&amp;topic=product_updates",
		"Ogen &middot; 1 Main St, Kyiv",
		"PRO3FREE",
		"Use it by 31 Jan 2027",
		"Thu 14 Jan · 15:00 CET · online",
		"max-sm-block", // phone styles survive
	} {
		if !strings.Contains(out.HTML, want) {
			t.Errorf("html lacks %q", want)
		}
	}
	if strings.Contains(out.HTML, "GONE") {
		t.Error("an expired promo code was rendered")
	}
	if strings.Contains(out.HTML, "[[") || strings.Contains(out.HTML, "define") {
		t.Error("template syntax leaked into the html")
	}
	for _, want := range []string{
		"Hi Anna, here’s what shipped for Brightside Bakery. The biggest one is content sets (https://getogen.com/sets?utm_campaign=what-s-new-in-ogen-december",
		"- Scheduled threads keep their order.\n  - Even after a reschedule.\n- The calendar shows the right day.",
		"1. Open Ogen\n2. Make a set",
		"Unsubscribe from Product updates: https://api.getogen.com/api/email/unsubscribe?token=u&topic=product_updates",
	} {
		if !strings.Contains(out.Text, want) {
			t.Errorf("text lacks %q\n%s", want, out.Text)
		}
	}
}

func TestRenderLinks(t *testing.T) {
	out, err := Render(fixture(t), opts())
	if err != nil {
		t.Fatal(err)
	}
	byLabel := map[string]string{}
	for _, l := range out.Links {
		byLabel[l.Label] = l.URL
	}
	cases := map[string]string{
		"content sets":             "https://getogen.com/sets?utm_campaign=what-s-new-in-ogen-december&utm_medium=broadcast&utm_source=email",
		"Read more · Content sets": "https://getogen.com/en/changelog/ogen-9?utm_campaign=what-s-new-in-ogen-december&utm_medium=broadcast&utm_source=email#content-sets",
		"Try threads · Threads":    "https://app.getogen.com/posts?utm_source=x", // its own utm_ is kept
		"Read the release":         "https://getogen.com/en/changelog/ogen-9?utm_campaign=what-s-new-in-ogen-december&utm_medium=broadcast&utm_source=email",
		"Reply":                    "mailto:hello@getogen.com",
		"Save a seat · Webinar: planning Q1 content": "https://getogen.com/webinar?utm_campaign=what-s-new-in-ogen-december&utm_medium=broadcast&utm_source=email",
	}
	for label, want := range cases {
		if got := byLabel[label]; got != want {
			t.Errorf("link %q = %q, want %q", label, got, want)
		}
	}
}

// TestRenderKeepsAlignment renders each alignment validation accepts as
// itself.
func TestRenderKeepsAlignment(t *testing.T) {
	for _, a := range []string{"left", "center", "right", "justify"} {
		doc, err := Parse([]byte(`[{"id":"p","type":"paragraph","props":{"textAlignment":"` + a + `"},"content":[{"type":"text","text":"x"}]}]`))
		if err != nil {
			t.Fatal(err)
		}
		out, err := Render(doc, opts())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.HTML, `align="`+a+`"`) {
			t.Errorf("%s alignment wasn't kept", a)
		}
	}
}

func TestRenderFallbacks(t *testing.T) {
	o := opts()
	o.Recipient = Recipient{}
	out, err := Render(fixture(t), o)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Text, "Hi there, here’s what shipped for your workspace.") {
		t.Errorf("fallbacks not used:\n%s", out.Text)
	}
}

func TestRecipientFields(t *testing.T) {
	r := Recipient{Name: "  Anna  Maria Petrenko", Plan: "Free", SignupDate: time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC)}
	for name, want := range map[string]string{
		FieldFirstName: "Anna", FieldPlan: "Free", FieldSignupDate: "4 Oct 2026", FieldWorkspaceName: "",
	} {
		if got := r.Field(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestValidateNamesTheBlock(t *testing.T) {
	cases := map[string]struct {
		doc  string
		want string
	}{
		"unknown type":     {`[{"id":"v1","type":"video","props":{"url":"https://x"}}]`, "block video (v1)"},
		"script link":      {`[{"id":"b","type":"button","props":{"label":"x","href":"javascript:alert(1)"}}]`, "href must be an https, http or mailto link"},
		"no label":         {`[{"id":"b","type":"button","props":{"href":"https://x.com"}}]`, "label is required"},
		"heading level":    {`[{"id":"h","type":"heading","props":{"level":4},"content":[]}]`, "level must be 1, 2 or 3"},
		"unknown field":    {`[{"id":"p","type":"paragraph","content":[{"type":"field","props":{"name":"email"}}]}]`, `unknown personal field "email"`},
		"off-brand colour": {`[{"id":"p","type":"paragraph","content":[{"type":"text","text":"x","styles":{"textColor":"red"}}]}]`, `text colour "red"`},
		"http image":       {`[{"id":"i","type":"image","props":{"url":"http://x.com/a.png"}}]`, "url must be an https address"},
		"nested paragraph": {`[{"id":"l","type":"bulletListItem","content":[],"children":[{"id":"p","type":"paragraph","content":[]}]}]`, "only list items can be nested"},
		"bad event start":  {`[{"id":"e","type":"event","props":{"title":"x","start":"tomorrow"}}]`, "start must be YYYY-MM-DDTHH:MM"},
		"bad spacer":       {`[{"id":"s","type":"spacer","props":{"size":20}}]`, "size must be 16, 32 or 48"},
		"not an array":     {`{"type":"paragraph"}`, "not a JSON array of blocks"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			doc, err := Parse([]byte(tc.doc))
			if err == nil {
				err = Validate(doc)
			}
			if err == nil || !IsInvalid(err) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
		})
	}
}

// TestBlockRoundTrip checks that every block type, saved as Harbor's JSON,
// validates and renders.
func TestBlockRoundTrip(t *testing.T) {
	seen := map[string]bool{}
	for _, b := range fixture(t) {
		seen[b.Type] = true
		raw, err := json.Marshal(Document{b})
		if err != nil {
			t.Fatal(err)
		}
		doc, err := Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Render(doc, opts()); err != nil {
			t.Errorf("%s: %v", b.Type, err)
		}
	}
	for typ := range specs {
		if !seen[typ] {
			t.Errorf("the fixture has no %s block", typ)
		}
	}
}

func TestParseEmpty(t *testing.T) {
	doc, err := Parse(nil)
	if err != nil || len(doc) != 0 {
		t.Fatalf("Parse(nil) = %v, %v", doc, err)
	}
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"What’s new in Ogen · December": "what-s-new-in-ogen-december",
		"  Black Friday: 3 months!  ":   "black-friday-3-months",
		"":                              "",
		strings.Repeat("ab ", 40):       strings.TrimRight(strings.Repeat("ab-", 20), "-"),
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}
