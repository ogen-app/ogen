package handlers

import (
	"net"
	"net/url"
	"strings"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"
)

// SignedInHintCookie tells the marketing site (getogen.com) whether this
// browser holds a session, so its header can offer "Dashboard" instead of
// "Log in". The session cookie itself is HttpOnly and host-only on the app's
// host, so the site can see neither it nor anything derived from it.
//
// The hint carries no secret — its value is always "1" — and only picks a
// label. It is readable by script and scoped to the app's parent domain, and
// always Secure: it only exists on a real parent domain, which is served over
// HTTPS (localhost gets no hint, see SignedInHintDomain).
const SignedInHintCookie = "ogen_signed_in"

// SignedInHint mirrors the session cookie into SignedInHintCookie: whenever a
// response sets the session cookie, the hint is set on domain with the same
// expiry, and whenever a response clears it, the hint is cleared. Every way a
// session opens or ends over HTTP (login, signup, invitation accept, Google
// sign-in, logout) therefore keeps the two in step without each handler
// knowing about the hint, and a session that runs out at its TTL takes the
// hint with it, since the browser drops both at the same moment.
//
// A session that ends server-side before its expiry (revoked, or logged out
// in another browser) is rejected with a 401 that carries no cookie, so the
// hint outlives it here. The web app clears the hint from script when its
// session check finds no user; until then the site shows "Dashboard", which
// lands on the login page.
//
// Mount it before the routes that set the session cookie; with an empty
// domain it is a no-op.
func SignedInHint(sessionCookie, domain string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		err := c.Next()
		if domain == "" {
			return err
		}
		session := fasthttp.AcquireCookie()
		defer fasthttp.ReleaseCookie(session)
		session.SetKey(sessionCookie)
		if !c.Response().Header.Cookie(session) {
			return err
		}
		hint := &fiber.Cookie{
			Name:     SignedInHintCookie,
			Path:     "/",
			Domain:   domain,
			Secure:   true,
			SameSite: "Lax",
			// The marketing site reads it from script; it holds no secret.
			HTTPOnly: false,
		}
		if len(session.Value()) == 0 {
			hint.MaxAge = -1
		} else {
			hint.Value = "1"
			hint.Expires = session.Expire()
		}
		c.Cookie(hint) // NOSONAR: script-readable by design, see HTTPOnly above
		return err
	}
}

// SignedInHintDomain is the domain the hint is set on: the app's host minus
// its first label, so app.getogen.com gives getogen.com and
// app.dev.getogen.com gives dev.getogen.com (a dev sign-in never reaches
// production's site). Empty — no hint — for localhost, an IP address, a bare
// two-label host, or a URL that does not parse.
func SignedInHintDomain(appBaseURL string) string {
	u, err := url.Parse(appBaseURL)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if host == "" || net.ParseIP(host) != nil {
		return ""
	}
	_, parent, ok := strings.Cut(host, ".")
	if !ok || !strings.Contains(parent, ".") {
		return ""
	}
	return parent
}
