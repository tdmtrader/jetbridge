package token_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/concourse/concourse/skymarshal/token"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Token Middleware", func() {

	var (
		err           error
		expiry        time.Time
		r             *http.Request
		w             *httptest.ResponseRecorder
		secureCookies bool
		middleware    token.Middleware
	)

	BeforeEach(func() {
		expiry = time.Now().Add(time.Minute)

		r, err = http.NewRequest("GET", "http://example.come", nil)
		Expect(err).NotTo(HaveOccurred())

		w = httptest.NewRecorder()

		secureCookies = false
	})

	JustBeforeEach(func() {
		middleware = token.NewMiddleware(secureCookies)
	})

	Describe("Auth Tokens", func() {
		Describe("GetAuthToken", func() {
			var result string

			BeforeEach(func() {
				r.AddCookie(&http.Cookie{Name: "skymarshal_auth", Value: "blah"})
			})

			JustBeforeEach(func() {
				result = middleware.GetAuthToken(r)
			})

			It("gets the token from the request", func() {
				Expect(result).To(Equal("blah"))
			})
		})

		Describe("SetAuthToken", func() {
			JustBeforeEach(func() {
				err = middleware.SetAuthToken(w, "blah", expiry)
			})

			It("writes the token to a cookie", func() {
				Expect(err).NotTo(HaveOccurred())

				cookies := w.Result().Cookies()
				Expect(cookies).To(HaveLen(1))

				Expect(cookies[0].Name).To(Equal("skymarshal_auth"))
				Expect(cookies[0].Expires.Unix()).To(Equal(expiry.Unix()))
				Expect(cookies[0].Value).To(Equal("blah"))
				Expect(cookies[0].Path).To(Equal("/"))
				Expect(cookies[0].HttpOnly).To(BeTrue())
				Expect(cookies[0].SameSite).To(Equal(http.SameSiteLaxMode))
			})
		})

		Describe("UnsetAuthToken", func() {
			JustBeforeEach(func() {
				middleware.UnsetAuthToken(w, r)
			})

			It("clears the token from the cookie", func() {
				cookies := w.Result().Cookies()
				Expect(cookies).To(HaveLen(1))
				Expect(cookies[0].Name).To(Equal("skymarshal_auth"))
				Expect(cookies[0].Value).To(Equal(""))
				Expect(cookies[0].MaxAge).To(Equal(-1))
				Expect(cookies[0].Path).To(Equal("/"))
				Expect(cookies[0].HttpOnly).To(BeTrue())
				Expect(cookies[0].SameSite).To(Equal(http.SameSiteLaxMode))
			})

			Context("when the request carried a token spread over cookies", func() {
				BeforeEach(func() {
					r.AddCookie(&http.Cookie{Name: "skymarshal_auth", Value: "chunked:3:a"})
					r.AddCookie(&http.Cookie{Name: "skymarshal_auth_1", Value: "b"})
					r.AddCookie(&http.Cookie{Name: "skymarshal_auth_2", Value: "c"})
				})

				It("clears every one of them", func() {
					cookies := w.Result().Cookies()
					Expect(cookies).To(HaveLen(3))
					Expect(cookies[1].Name).To(Equal("skymarshal_auth_1"))
					Expect(cookies[2].Name).To(Equal("skymarshal_auth_2"))
					for _, cookie := range cookies {
						Expect(cookie.Value).To(BeEmpty())
						Expect(cookie.MaxAge).To(Equal(-1))
						Expect(cookie.Path).To(Equal("/"))
						Expect(cookie.HttpOnly).To(BeTrue())
					}
				})
			})
		})

		Describe("a token too large for one cookie", func() {
			// The shape of a real session: "bearer " and a signed token.
			large := func(size int) string {
				return "bearer " + strings.Repeat("abcdefghij", size/10)
			}

			// What a browser would send back after being given w's cookies.
			replay := func(w *httptest.ResponseRecorder) *http.Request {
				req, err := http.NewRequest("GET", "http://example.com", nil)
				Expect(err).NotTo(HaveOccurred())
				for _, cookie := range w.Result().Cookies() {
					req.AddCookie(cookie)
				}
				return req
			}

			It("is spread over cookies a browser will keep, and read back whole", func() {
				token := large(10000)
				Expect(middleware.SetAuthToken(w, token, expiry)).To(Succeed())

				cookies := w.Result().Cookies()
				Expect(cookies).To(HaveLen(3))
				Expect(cookies[0].Name).To(Equal("skymarshal_auth"))
				Expect(cookies[1].Name).To(Equal("skymarshal_auth_1"))
				Expect(cookies[2].Name).To(Equal("skymarshal_auth_2"))
				for _, header := range w.Result().Header.Values("Set-Cookie") {
					Expect(len(header)).To(BeNumerically("<", 4096))
				}
				for _, cookie := range cookies {
					Expect(cookie.Expires.Unix()).To(Equal(expiry.Unix()))
					Expect(cookie.Path).To(Equal("/"))
					Expect(cookie.HttpOnly).To(BeTrue())
					Expect(cookie.SameSite).To(Equal(http.SameSiteLaxMode))
				}

				Expect(middleware.GetAuthToken(replay(w))).To(Equal(token))
			})

			It("is not read when a chunk is missing", func() {
				Expect(middleware.SetAuthToken(w, large(10000), expiry)).To(Succeed())

				req, err := http.NewRequest("GET", "http://example.com", nil)
				Expect(err).NotTo(HaveOccurred())
				for _, cookie := range w.Result().Cookies()[:2] {
					req.AddCookie(cookie)
				}
				Expect(middleware.GetAuthToken(req)).To(BeEmpty())
			})

			It("leaves no trace in a later, smaller token", func() {
				Expect(middleware.SetAuthToken(w, large(10000), expiry)).To(Succeed())
				req := replay(w)

				// The browser replaces skymarshal_auth and keeps the stale chunks.
				next := httptest.NewRecorder()
				Expect(middleware.SetAuthToken(next, "bearer small", expiry)).To(Succeed())
				Expect(next.Result().Cookies()).To(HaveLen(1))

				after, err := http.NewRequest("GET", "http://example.com", nil)
				Expect(err).NotTo(HaveOccurred())
				after.AddCookie(next.Result().Cookies()[0])
				for _, cookie := range req.Cookies()[1:] {
					after.AddCookie(cookie)
				}
				Expect(middleware.GetAuthToken(after)).To(Equal("bearer small"))
			})

			It("is refused, saying why, when no number of cookies would carry it", func() {
				err := middleware.SetAuthToken(w, large(40000), expiry)
				Expect(err).To(MatchError(token.ErrAuthTokenTooLarge))
				Expect(err.Error()).To(ContainSubstring("groups"))
				Expect(w.Result().Cookies()).To(BeEmpty())
			})

			It("reads nothing from a count it could not have written", func() {
				for _, value := range []string{"chunked:1:x", "chunked:9:x", "chunked:x", "chunked:two:x"} {
					req, err := http.NewRequest("GET", "http://example.com", nil)
					Expect(err).NotTo(HaveOccurred())
					req.AddCookie(&http.Cookie{Name: "skymarshal_auth", Value: value})
					Expect(middleware.GetAuthToken(req)).To(BeEmpty(), value)
				}
			})
		})
	})

	Describe("CSRF Tokens", func() {

		Describe("GetCSRFToken", func() {
			var result string

			BeforeEach(func() {
				r.AddCookie(&http.Cookie{Name: "skymarshal_csrf", Value: "blah"})
			})

			JustBeforeEach(func() {
				result = middleware.GetCSRFToken(r)
			})

			It("gets the token from the request", func() {
				Expect(result).To(Equal("blah"))
			})
		})

		Describe("SetCSRFToken", func() {
			JustBeforeEach(func() {
				err = middleware.SetCSRFToken(w, "blah", expiry)
			})

			It("writes the token to a cookie", func() {
				Expect(err).NotTo(HaveOccurred())

				cookies := w.Result().Cookies()
				Expect(cookies).To(HaveLen(1))
				Expect(cookies[0].Name).To(Equal("skymarshal_csrf"))
				Expect(cookies[0].Expires.Unix()).To(Equal(expiry.Unix()))
				Expect(cookies[0].Value).To(Equal("blah"))
				Expect(cookies[0].Path).To(Equal("/"))
				Expect(cookies[0].HttpOnly).To(BeTrue())
				Expect(cookies[0].SameSite).To(Equal(http.SameSiteLaxMode))
			})
		})

		Describe("UnsetCSRFToken", func() {
			JustBeforeEach(func() {
				middleware.UnsetCSRFToken(w)
			})

			It("clears the token from the cookie", func() {
				cookies := w.Result().Cookies()
				Expect(cookies).To(HaveLen(1))
				Expect(cookies[0].Name).To(Equal("skymarshal_csrf"))
				Expect(cookies[0].Value).To(Equal(""))
				Expect(cookies[0].MaxAge).To(Equal(-1))
				Expect(cookies[0].Path).To(Equal("/"))
				Expect(cookies[0].HttpOnly).To(BeTrue())
				Expect(cookies[0].SameSite).To(Equal(http.SameSiteLaxMode))
			})
		})
	})

	Describe("Refresh Tokens", func() {

		Describe("GetRefreshToken", func() {
			var result string

			BeforeEach(func() {
				r.AddCookie(&http.Cookie{Name: "skymarshal_refresh", Value: "blah"})
			})

			JustBeforeEach(func() {
				result = middleware.GetRefreshToken(r)
			})

			It("gets the token from the request", func() {
				Expect(result).To(Equal("blah"))
			})
		})

		Describe("SetRefreshToken", func() {
			JustBeforeEach(func() {
				err = middleware.SetRefreshToken(w, "blah", expiry)
			})

			It("writes the token to a cookie scoped to /sky/", func() {
				Expect(err).NotTo(HaveOccurred())

				cookies := w.Result().Cookies()
				Expect(cookies).To(HaveLen(1))
				Expect(cookies[0].Name).To(Equal("skymarshal_refresh"))
				Expect(cookies[0].Expires.Unix()).To(Equal(expiry.Unix()))
				Expect(cookies[0].Value).To(Equal("blah"))
				Expect(cookies[0].Path).To(Equal("/sky/"))
				Expect(cookies[0].HttpOnly).To(BeTrue())
				Expect(cookies[0].SameSite).To(Equal(http.SameSiteLaxMode))
			})
		})

		Describe("UnsetRefreshToken", func() {
			JustBeforeEach(func() {
				middleware.UnsetRefreshToken(w)
			})

			It("clears the token from the cookie scoped to /sky/", func() {
				cookies := w.Result().Cookies()
				Expect(cookies).To(HaveLen(1))
				Expect(cookies[0].Name).To(Equal("skymarshal_refresh"))
				Expect(cookies[0].Value).To(Equal(""))
				Expect(cookies[0].MaxAge).To(Equal(-1))
				Expect(cookies[0].Path).To(Equal("/sky/"))
				Expect(cookies[0].HttpOnly).To(BeTrue())
				Expect(cookies[0].SameSite).To(Equal(http.SameSiteLaxMode))
			})
		})
	})

	Describe("Secure Cookies", func() {
		var cookies []*http.Cookie

		JustBeforeEach(func() {
			Expect(middleware.SetAuthToken(w, "blah", expiry)).To(Succeed())
			Expect(middleware.SetCSRFToken(w, "blah", expiry)).To(Succeed())
			Expect(middleware.SetRefreshToken(w, "blah", expiry)).To(Succeed())
			middleware.UnsetAuthToken(w, r)
			middleware.UnsetCSRFToken(w)
			middleware.UnsetRefreshToken(w)

			cookies = w.Result().Cookies()
			Expect(cookies).To(HaveLen(6))
		})

		Context("when secure cookies are disabled", func() {
			It("marks no cookie secure", func() {
				for _, cookie := range cookies {
					Expect(cookie.Secure).To(BeFalse(), cookie.Name)
				}
			})
		})

		Context("when secure cookies are enabled", func() {
			BeforeEach(func() {
				secureCookies = true
			})

			It("marks every cookie secure", func() {
				for _, cookie := range cookies {
					Expect(cookie.Secure).To(BeTrue(), cookie.Name)
				}
			})
		})
	})
})
