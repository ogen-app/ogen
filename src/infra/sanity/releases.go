// Package sanity reads the website changelog's releases from Sanity's public
// CDN API, token-free, as the ui's help panel does. The queries mirror
// getogen.com's studio/schemaTypes/release.ts: the schema is the source of
// truth, and these read the published English releases the site serves.
package sanity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// DefaultBaseURL is the query endpoint of getogen.com's public dataset.
const DefaultBaseURL = "https://s5ikqvpd.apicdn.sanity.io/v2025-02-19/data/query/production"

// servedReleases is the releases getogen.com's changelog serves.
const servedReleases = `_type == "release" && coalesce(language, "en") == "en" && defined(number) && defined(date)`

const listQuery = `*[` + servedReleases + `] | order(number desc)[0...$limit]{
  number, date, title, summary,
  "coverUrl": coalesce(cover.image.asset->url, cover.poster.asset->url, ""),
  "highlights": count(coalesce(highlights, [])),
  "fixes": count(coalesce(fixes, []))
}`

const releaseQuery = `*[` + servedReleases + ` && number == $number][0]{
  number, date, title, summary,
  "cover": {"url": coalesce(cover.image.asset->url, cover.poster.asset->url, ""), "alt": coalesce(cover.alt, "")},
  "highlights": coalesce(highlights[]{
    title, availability,
    "text": coalesce(pt::text(body), ""),
    "media": {"url": coalesce(media.image.asset->url, media.poster.asset->url, ""), "alt": coalesce(media.alt, "")}
  }, []),
  "fixes": coalesce(fixes[].text, [])
}`

// ReleaseSummary is a release as the list shows it.
type ReleaseSummary struct {
	Number     int    `json:"number"`
	Date       string `json:"date"`
	Title      string `json:"title"`
	Summary    string `json:"summary"`
	CoverURL   string `json:"coverUrl"`
	Highlights int    `json:"highlights"`
	Fixes      int    `json:"fixes"`
}

// Media is a release's picture: its image, or a video's poster frame.
type Media struct {
	URL string `json:"url"`
	Alt string `json:"alt"`
}

// Highlight is one change worth a picture. Availability is everyone,
// rolling-out or beta; Text is its body as plain text.
type Highlight struct {
	Title        string `json:"title"`
	Availability string `json:"availability"`
	Text         string `json:"text"`
	Media        Media  `json:"media"`
}

// Release is one published release.
type Release struct {
	Number     int         `json:"number"`
	Date       string      `json:"date"`
	Title      string      `json:"title"`
	Summary    string      `json:"summary"`
	Cover      Media       `json:"cover"`
	Highlights []Highlight `json:"highlights"`
	Fixes      []string    `json:"fixes"`
}

// PageURL is the release's page on the website.
func (r *Release) PageURL() string {
	return "https://getogen.com/en/changelog/ogen-" + strconv.Itoa(r.Number)
}

// Client queries the dataset.
type Client struct {
	base string
	http *http.Client
}

// New returns a client for base (DefaultBaseURL when empty).
func New(base string) *Client {
	if base == "" {
		base = DefaultBaseURL
	}
	return &Client{base: base, http: &http.Client{Timeout: 10 * time.Second}}
}

// Releases returns up to limit published releases, newest first.
func (c *Client) Releases(ctx context.Context, limit int) ([]ReleaseSummary, error) {
	var out []ReleaseSummary
	return out, c.query(ctx, listQuery, map[string]any{"limit": limit}, &out)
}

// Release returns the published release number; nil when there is none.
func (c *Client) Release(ctx context.Context, number int) (*Release, error) {
	var out *Release
	return out, c.query(ctx, releaseQuery, map[string]any{"number": number}, &out)
}

func (c *Client) query(ctx context.Context, groq string, params map[string]any, into any) error {
	u, err := url.Parse(c.base)
	if err != nil {
		return err
	}
	q := url.Values{"query": {groq}, "perspective": {"published"}}
	for name, v := range params {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		q.Set("$"+name, string(raw))
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("sanity: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("sanity: answered %d: %s", res.StatusCode, body)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&env); err != nil {
		return fmt.Errorf("sanity: decode: %w", err)
	}
	if len(env.Result) == 0 || string(env.Result) == "null" {
		return nil
	}
	return json.Unmarshal(env.Result, into)
}
