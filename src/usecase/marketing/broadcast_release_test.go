package marketing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/infra/email/broadcast"
	"github.com/ogen-app/ogen/src/infra/sanity"
)

// sanityFixture serves testdata/release.json for every query and records
// the last request.
func sanityFixture(t *testing.T) (*sanity.Client, *http.Request) {
	t.Helper()
	body, err := os.ReadFile("testdata/release.json")
	if err != nil {
		t.Fatal(err)
	}
	last := &http.Request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*last = *r
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return sanity.New(srv.URL), last
}

func TestReleaseDocumentFromSanity(t *testing.T) {
	client, last := sanityFixture(t)
	r, err := client.Release(t.Context(), 9)
	if err != nil || r == nil {
		t.Fatalf("release = %v, %v", r, err)
	}
	q := last.URL.Query()
	if q.Get("$number") != "9" || q.Get("perspective") != "published" || !strings.Contains(q.Get("query"), `_type == "release"`) {
		t.Errorf("query = %v", q)
	}

	doc := ReleaseDocument(r)
	if err := broadcast.Validate(doc); err != nil {
		t.Fatalf("the release's document is invalid: %v", err)
	}
	types := make([]string, 0, len(doc))
	for _, b := range doc {
		types = append(types, b.Type)
	}
	want := "heading paragraph image releaseItem releaseItem releaseItem heading bulletListItem bulletListItem button"
	if got := strings.Join(types, " "); got != want {
		t.Fatalf("blocks = %s\nwant     %s", got, want)
	}

	page := "https://getogen.com/en/changelog/ogen-9"
	cover := doc[2].Props
	if cover["url"] != "https://cdn.sanity.io/images/s5ikqvpd/production/cover-1200x630.png?w=1200&fit=max" ||
		cover["alt"] != "One post as three platform versions" || cover["href"] != page {
		t.Errorf("cover = %v", cover)
	}
	items := []map[string]any{doc[3].Props, doc[4].Props, doc[5].Props}
	for i, label := range []string{"New", "Rolling out", "Beta"} {
		if items[i]["label"] != label || items[i]["href"] != page {
			t.Errorf("item %d = %v", i, items[i])
		}
	}
	if items[0]["text"] != "Write a post once and Ogen adapts it for every connected account." {
		t.Errorf("a release item takes the highlight's first paragraph: %q", items[0]["text"])
	}
	if _, ok := items[1]["imageUrl"]; ok {
		t.Error("a highlight with no media got an image")
	}
	if items[2]["imageUrl"] != "https://cdn.sanity.io/images/s5ikqvpd/production/poster.png?rect=0,0,10,10" {
		t.Errorf("an address with its own query = %v", items[2]["imageUrl"])
	}
	if doc[9].Props["href"] != page || doc[9].Props["label"] != "Read the release" {
		t.Errorf("button = %v", doc[9].Props)
	}

	out, err := broadcast.Render(doc, broadcast.Options{Footer: broadcast.Footer{TopicName: "Product updates"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"Ogen 9: Write once, post everywhere", "- Scheduled threads keep their order after a reschedule.", "Read the release: " + page} {
		if !strings.Contains(out.Text, s) {
			t.Errorf("text lacks %q", s)
		}
	}
	raw, _ := json.Marshal(doc)
	if back, err := broadcast.Parse(raw); err != nil || len(back) != len(doc) {
		t.Errorf("the document doesn't round-trip as JSON: %v", err)
	}
}

func TestReleasesList(t *testing.T) {
	body := `{"result":[{"number":8,"date":"2026-12-21","title":"T","summary":"S","coverUrl":"","highlights":4,"fixes":11}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("$limit") != "20" {
			t.Errorf("limit = %q", r.URL.Query().Get("$limit"))
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	list, err := sanity.New(srv.URL).Releases(t.Context(), 20)
	if err != nil || len(list) != 1 || list[0].Number != 8 || list[0].Fixes != 11 {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

func TestMissingAlt(t *testing.T) {
	doc, err := broadcast.Parse([]byte(`[
	  {"id":"i1","type":"image","props":{"url":"https://x.test/a.png","alt":""}},
	  {"id":"i2","type":"image","props":{"url":"https://x.test/b.png","alt":"A chart"}},
	  {"id":"r1","type":"releaseItem","props":{"title":"T","imageUrl":"https://x.test/c.png"}},
	  {"id":"r2","type":"releaseItem","props":{"title":"T"}},
	  {"id":"c1","type":"twoColumns","props":{"leftTitle":"L","rightTitle":"R","rightImageUrl":"https://x.test/d.png"}}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(missingAlt(doc), ","); got != "i1,r1,c1" {
		t.Errorf("missing alt = %s, want i1,r1,c1", got)
	}
}
