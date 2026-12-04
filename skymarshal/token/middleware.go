package token

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type Middleware interface {
	SetAuthToken(http.ResponseWriter, string, time.Time) error
	UnsetAuthToken(http.ResponseWriter, *http.Request)
	GetAuthToken(*http.Request) string

	SetCSRFToken(http.ResponseWriter, string, time.Time) error
	UnsetCSRFToken(http.ResponseWriter)
	GetCSRFToken(*http.Request) string

	SetRefreshToken(http.ResponseWriter, string, time.Time) error
	UnsetRefreshToken(http.ResponseWriter)
	GetRefreshToken(*http.Request) string
}

type middleware struct {
	secureCookies bool
}

func NewMiddleware(secureCookies bool) Middleware {
	return &middleware{secureCookies: secureCookies}
}

const authCookieName = "skymarshal_auth"
const csrfCookieName = "skymarshal_csrf"
const refreshCookieName = "skymarshal_refresh"

// A browser drops a cookie larger than about 4 KB without a word, and the
// auth cookie holds a whole signed identity token: a user in enough groups
// logged in and was handed a session the browser never kept. A token that
// does not fit one cookie is spread over several.
//
// A token that fits is stored exactly as it always was. Otherwise the first
// cookie's value is "chunked:<n>:<first chunk>" and the rest follow in
// skymarshal_auth_1 .. skymarshal_auth_<n-1>. The count travels in the first
// cookie so that chunks left behind by an earlier, larger token are never
// read: setting a shorter token needs to clear nothing.
const (
	authCookieChunkSize = 3800
	authCookieMaxChunks = 8
	authCookieChunked   = "chunked:"
)

// ErrAuthTokenTooLarge is returned for a token that would not fit in
// authCookieMaxChunks cookies. Past that size the request header itself is
// refused by most proxies, so the session could not be used anyway.
var ErrAuthTokenTooLarge = fmt.Errorf(
	"auth token exceeds the %d bytes a session's cookies can hold; reduce the claims the identity provider sends (typically groups)",
	authCookieChunkSize*authCookieMaxChunks,
)

func authChunkCookieName(i int) string {
	if i == 0 {
		return authCookieName
	}
	return authCookieName + "_" + strconv.Itoa(i)
}

func (m *middleware) authCookie(i int) *http.Cookie {
	return &http.Cookie{
		Name:     authChunkCookieName(i),
		Path:     "/",
		HttpOnly: true,
		Secure:   m.secureCookies,
		SameSite: http.SameSiteLaxMode,
	}
}

// UnsetAuthToken clears the auth cookie and every chunk cookie the request
// carried, so no part of a token outlives the session in the browser.
func (m *middleware) UnsetAuthToken(w http.ResponseWriter, r *http.Request) {
	for i := range authCookieMaxChunks {
		if i > 0 {
			if _, err := r.Cookie(authChunkCookieName(i)); err != nil {
				continue
			}
		}
		cookie := m.authCookie(i)
		cookie.MaxAge = -1
		http.SetCookie(w, cookie)
	}
}

func (m *middleware) SetAuthToken(w http.ResponseWriter, tokenStr string, expiry time.Time) error {
	values := []string{tokenStr}
	if len(tokenStr) > authCookieChunkSize {
		values = nil
		for rest := tokenStr; rest != ""; {
			n := min(len(rest), authCookieChunkSize)
			values = append(values, rest[:n])
			rest = rest[n:]
		}
		if len(values) > authCookieMaxChunks {
			return ErrAuthTokenTooLarge
		}
		values[0] = authCookieChunked + strconv.Itoa(len(values)) + ":" + values[0]
	}

	for i, value := range values {
		cookie := m.authCookie(i)
		cookie.Value = value
		cookie.Expires = expiry
		http.SetCookie(w, cookie)
	}
	return nil
}

// GetAuthToken returns the token the request's cookies hold, or "" when
// there is none or a chunk of it is missing.
func (m *middleware) GetAuthToken(r *http.Request) string {
	cookie, err := r.Cookie(authCookieName)
	if err != nil {
		return ""
	}
	rest, chunked := strings.CutPrefix(cookie.Value, authCookieChunked)
	if !chunked {
		return cookie.Value
	}
	count, first, ok := strings.Cut(rest, ":")
	n, err := strconv.Atoi(count)
	if !ok || err != nil || n < 2 || n > authCookieMaxChunks {
		return ""
	}
	var token strings.Builder
	token.WriteString(first)
	for i := 1; i < n; i++ {
		chunk, err := r.Cookie(authChunkCookieName(i))
		if err != nil {
			return ""
		}
		token.WriteString(chunk.Value)
	}
	return token.String()
}

func (m *middleware) UnsetCSRFToken(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Path:     "/",
		MaxAge:   -1,
		Secure:   m.secureCookies,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func (m *middleware) SetCSRFToken(w http.ResponseWriter, csrfToken string, expiry time.Time) error {
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    csrfToken,
		Path:     "/",
		Expires:  expiry,
		Secure:   m.secureCookies,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	return nil
}

func (m *middleware) GetCSRFToken(r *http.Request) string {
	cookie, err := r.Cookie(csrfCookieName)
	if err != nil {
		return ""
	}
	return cookie.Value
}

func (m *middleware) SetRefreshToken(w http.ResponseWriter, tokenStr string, expiry time.Time) error {
	http.SetCookie(w, &http.Cookie{
		Name:     refreshCookieName,
		Value:    tokenStr,
		Path:     "/sky/",
		Expires:  expiry,
		HttpOnly: true,
		Secure:   m.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

func (m *middleware) UnsetRefreshToken(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     refreshCookieName,
		Path:     "/sky/",
		MaxAge:   -1,
		Secure:   m.secureCookies,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func (m *middleware) GetRefreshToken(r *http.Request) string {
	cookie, err := r.Cookie(refreshCookieName)
	if err != nil {
		return ""
	}
	return cookie.Value
}
