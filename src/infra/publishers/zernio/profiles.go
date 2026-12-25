package zernio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Profile mirrors a Zernio profile object. Known fields are typed for
// ergonomic access; the full payload is preserved in Raw so we don't
// silently drop fields when Zernio adds new ones. Zernio's documented
// schema only confirms _id, name, and description; the timestamp and
// color fields are tolerated as zero-values when absent.
type Profile struct {
	ID          string          `json:"_id"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Color       string          `json:"color,omitempty"`
	CreatedAt   time.Time       `json:"createdAt,omitzero"`
	UpdatedAt   time.Time       `json:"updatedAt,omitzero"`
	Raw         json.RawMessage `json:"-"`
}

// listProfilesEnvelope mirrors Zernio's list-response shape:
// `{"profiles": [...]}`. The single-key envelope is consistent across
// every list endpoint Zernio exposes.
type listProfilesEnvelope struct {
	Profiles []json.RawMessage `json:"profiles"`
}

// getProfileEnvelope mirrors Zernio's single-resource shape:
// `{"profile": {...}}`. Both GET /profiles/{id} and POST /profiles
// return this shape.
type getProfileEnvelope struct {
	Profile json.RawMessage `json:"profile"`
}

// ListProfiles returns the full set of profiles for the authenticated
// account. The Zernio docs do not expose pagination on this endpoint,
// so a single GET is sufficient — for a Phase 1 single-tenant Ogen
// the list is guaranteed to be small.
func (c *Client) ListProfiles(ctx context.Context) ([]Profile, error) {
	if c == nil {
		return nil, errors.New("zernio: client is disabled")
	}
	var env listProfilesEnvelope
	if err := c.do(ctx, http.MethodGet, "/profiles", nil, nil, &env); err != nil {
		return nil, err
	}
	out := make([]Profile, 0, len(env.Profiles))
	for _, raw := range env.Profiles {
		p, err := decodeProfile(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, nil
}

// GetProfile fetches one profile by ID. Returns an *APIError with
// Status=404 when the profile does not exist on Zernio.
func (c *Client) GetProfile(ctx context.Context, id string) (*Profile, error) {
	if c == nil {
		return nil, errors.New("zernio: client is disabled")
	}
	var env getProfileEnvelope
	if err := c.do(ctx, http.MethodGet, "/profiles/"+url.PathEscape(id), nil, nil, &env); err != nil {
		return nil, err
	}
	return decodeProfile(env.Profile)
}

// CreateProfile creates a new profile. Zernio returns the created
// object wrapped in `{"profile": {...}}`; we unwrap and adopt its
// generated _id directly.
func (c *Client) CreateProfile(ctx context.Context, name, description string) (*Profile, error) {
	if c == nil {
		return nil, errors.New("zernio: client is disabled")
	}
	body := map[string]string{"name": name, "description": description}
	var env getProfileEnvelope
	if err := c.do(ctx, http.MethodPost, "/profiles", nil, body, &env); err != nil {
		return nil, err
	}
	return decodeProfile(env.Profile)
}

// DeleteProfile permanently deletes a profile on Zernio
// (DELETE /profiles/{id}). Zernio responds 200 on success and 404 when the id
// is unknown; the 404 surfaces as an *APIError{Status:404} so the caller can
// treat an already-gone profile as an idempotent no-op. Zernio
// returns 400 while the profile still has active connected accounts — the
// caller must disconnect them (DeleteAccount) first. There is no request body
// or query parameter; the id is path-escaped defensively.
func (c *Client) DeleteProfile(ctx context.Context, id string) error {
	if c == nil {
		return errors.New("zernio: client is disabled")
	}
	return c.do(ctx, http.MethodDelete, "/profiles/"+url.PathEscape(id), nil, nil, nil)
}

// CreateConnectLink fetches the OAuth authorization URL for a platform.
// The Zernio endpoint is a GET (despite returning a derived value)
// with the platform as a path segment and `profileId` as a query
// parameter. The response shape is `{"authUrl": "..."}`.
//
// The request is always headless (`headless=true`) so Zernio renders
// none of its own hosted selection screens. After OAuth it redirects the
// browser back to redirectURL with tempToken / connect_token / step so Ogen
// drives any secondary target selection (LinkedIn org, Facebook page) itself.
// For LinkedIn the redirect URL also gets pendingDataOnly=true, so the
// redirect carries a pendingDataToken instead of the OAuth token and org list.
// redirectURL must be an absolute URL Ogen controls (the backend callback
// carrying the connect-session id); when empty it falls back to the Client's
// configured RedirectURL.
//
// Caller is responsible for log redaction — the returned URL contains
// a short-lived token that must not appear in log lines verbatim.
func (c *Client) CreateConnectLink(ctx context.Context, profileID, platform, redirectURL string) (string, error) {
	return c.CreateConnectLinkFor(ctx, ConnectLinkRequest{ProfileID: profileID, Platform: platform, RedirectURL: redirectURL})
}

// ConnectLinkRequest is a connect link to fetch. ReconnectAccountID renews
// that account in place instead of adding a new one; Zernio then fails the
// sign-in with error=reconnect_account_mismatch when someone signs in as a
// different account.
type ConnectLinkRequest struct {
	ProfileID          string
	Platform           string
	RedirectURL        string
	ReconnectAccountID string
}

// CreateConnectLinkFor is CreateConnectLink for a full request.
func (c *Client) CreateConnectLinkFor(ctx context.Context, r ConnectLinkRequest) (string, error) {
	if c == nil {
		return "", errors.New("zernio: client is disabled")
	}
	profileID, platform, redirectURL := r.ProfileID, r.Platform, r.RedirectURL
	q := url.Values{"profileId": {profileID}, "headless": {"true"}}
	if r.ReconnectAccountID != "" {
		q.Set("reconnectAccountId", r.ReconnectAccountID)
	}
	if redirectURL == "" {
		redirectURL = c.redirectURL
	}
	if redirectURL != "" && usesPendingData(platform) {
		u, err := url.Parse(redirectURL)
		if err != nil {
			return "", fmt.Errorf("zernio: parse redirect url: %w", err)
		}
		rq := u.Query()
		rq.Set("pendingDataOnly", "true")
		u.RawQuery = rq.Encode()
		redirectURL = u.String()
	}
	if redirectURL != "" {
		q.Set("redirect_url", redirectURL)
	}
	var out struct {
		AuthURL string `json:"authUrl"`
	}
	if err := c.do(ctx, http.MethodGet, "/connect/"+url.PathEscape(platform), q, nil, &out); err != nil {
		return "", err
	}
	return out.AuthURL, nil
}

func decodeProfile(raw json.RawMessage) (*Profile, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("zernio: decode profile: empty body")
	}
	var p Profile
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("zernio: decode profile: %w", err)
	}
	// Defensive copy — the raw slice may share backing storage with the
	// HTTP response buffer, which is reused once the body is closed.
	p.Raw = append(json.RawMessage(nil), raw...)
	return &p, nil
}
