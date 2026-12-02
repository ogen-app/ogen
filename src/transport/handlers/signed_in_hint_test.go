package handlers_test

import (
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ogen-app/ogen/src/transport/handlers"
)

var _ = Describe("Signed-in hint", func() {
	expires := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

	newApp := func(domain string) *fiber.App {
		app := fiber.New()
		app.Use(handlers.SignedInHint("c3_session", domain, true))
		app.Post("/login", func(c *fiber.Ctx) error {
			c.Cookie(&fiber.Cookie{Name: "c3_session", Value: "tok", Path: "/", Expires: expires, HTTPOnly: true})
			return c.SendStatus(http.StatusCreated)
		})
		app.Delete("/logout", func(c *fiber.Ctx) error {
			c.Cookie(&fiber.Cookie{Name: "c3_session", Value: "", Path: "/", Expires: time.Unix(0, 0), MaxAge: -1})
			return c.SendStatus(http.StatusNoContent)
		})
		app.Get("/other", func(c *fiber.Ctx) error { return c.SendStatus(http.StatusOK) })
		return app
	}

	hintOf := func(res *http.Response) *http.Cookie {
		for _, ck := range res.Cookies() {
			if ck.Name == handlers.SignedInHintCookie {
				return ck
			}
		}
		return nil
	}

	do := func(app *fiber.App, method, path string) *http.Response {
		res, err := app.Test(httptest.NewRequest(method, path, nil))
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	It("sets the hint on the parent domain with the session's expiry", func() {
		hint := hintOf(do(newApp("getogen.com"), http.MethodPost, "/login"))
		Expect(hint).NotTo(BeNil())
		Expect(hint.Value).To(Equal("1"))
		Expect(hint.Domain).To(Equal("getogen.com"))
		Expect(hint.Expires.Equal(expires)).To(BeTrue())
		Expect(hint.HttpOnly).To(BeFalse())
		Expect(hint.Secure).To(BeTrue())
	})

	It("clears the hint when the session cookie is cleared", func() {
		hint := hintOf(do(newApp("getogen.com"), http.MethodDelete, "/logout"))
		Expect(hint).NotTo(BeNil())
		Expect(hint.Value).To(BeEmpty())
		Expect(hint.Expires.Before(time.Now())).To(BeTrue())
	})

	It("leaves responses that do not touch the session alone", func() {
		Expect(hintOf(do(newApp("getogen.com"), http.MethodGet, "/other"))).To(BeNil())
	})

	It("does nothing without a domain", func() {
		Expect(hintOf(do(newApp(""), http.MethodPost, "/login"))).To(BeNil())
	})

	DescribeTable("derives the domain from the app's URL",
		func(appBaseURL, want string) {
			Expect(handlers.SignedInHintDomain(appBaseURL)).To(Equal(want))
		},
		Entry("production", "https://app.getogen.com", "getogen.com"),
		Entry("dev", "https://app.dev.getogen.com", "dev.getogen.com"),
		Entry("with a path", "https://app.getogen.com/", "getogen.com"),
		Entry("localhost", "http://localhost:5173", ""),
		Entry("an IP", "http://127.0.0.1:3000", ""),
		Entry("a bare domain", "https://getogen.com", ""),
		Entry("garbage", "::not a url", ""),
	)
})
