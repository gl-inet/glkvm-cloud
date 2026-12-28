package middleware

import (
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	"rttys/internal/http/dto"

	"github.com/gin-gonic/gin"
)

const AuthViaCookieKey = "authViaCookie"

// RequestIsSecureHTTP reports whether the client reached the server over TLS,
// either directly or through a reverse proxy that sets X-Forwarded-Proto.
func RequestIsSecureHTTP(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	fp := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(fp, "https")
}

// RequestIsSecure is the gin.Context wrapper for RequestIsSecureHTTP.
func RequestIsSecure(c *gin.Context) bool {
	if c == nil {
		return false
	}
	return RequestIsSecureHTTP(c.Request)
}

// SetSessionCookie writes the login sid cookie with HttpOnly and SameSite=Lax,
// plus Secure when served over HTTPS. Domain is left empty (host-only).
func SetSessionCookie(c *gin.Context, sid string) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     "sid",
		Value:    sid,
		Path:     "/",
		MaxAge:   0,
		HttpOnly: true,
		Secure:   RequestIsSecure(c),
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearSessionCookie expires the login sid cookie.
func ClearSessionCookie(c *gin.Context) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     "sid",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   RequestIsSecure(c),
		SameSite: http.SameSiteLaxMode,
	})
}

// SetTrustedDeviceCookie writes the 2FA trusted-device cookie with HttpOnly,
// SameSite=Lax, and Secure when served over HTTPS.
func SetTrustedDeviceCookie(c *gin.Context, name, token string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     name,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   RequestIsSecure(c),
		SameSite: http.SameSiteLaxMode,
	})
}

// normalizeOrigin returns (scheme, canonicalHostPort) with default ports
// (:80 for http, :443 for https) stripped and hostname lowercased.
func normalizeOrigin(scheme, host string) (string, string, bool) {
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	if scheme != "http" && scheme != "https" {
		return "", "", false
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", "", false
	}
	h, p, err := net.SplitHostPort(host)
	if err != nil {
		h = strings.Trim(host, "[]")
		p = ""
	}
	h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
	if h == "" {
		return "", "", false
	}
	if (scheme == "http" && p == "80") || (scheme == "https" && p == "443") {
		p = ""
	}
	if p != "" {
		return scheme, net.JoinHostPort(h, p), true
	}
	if strings.Contains(h, ":") {
		return scheme, "[" + h + "]", true
	}
	return scheme, h, true
}

func requestOrigin(r *http.Request) (string, string, bool) {
	if r == nil {
		return "", "", false
	}
	scheme := "http"
	if RequestIsSecureHTTP(r) {
		scheme = "https"
	}
	host := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0])
	if host == "" {
		host = strings.TrimSpace(r.Host)
	}
	if _, _, err := net.SplitHostPort(host); err != nil {
		if fp := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Port"), ",")[0]); fp != "" {
			host = net.JoinHostPort(strings.Trim(host, "[]"), fp)
		}
	}
	return normalizeOrigin(scheme, host)
}

func originMatchesRequest(rawURL string, r *http.Request) bool {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || strings.EqualFold(rawURL, "null") {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	gotScheme, gotHost, ok := normalizeOrigin(u.Scheme, u.Host)
	if !ok {
		return false
	}
	wantScheme, wantHost, ok := requestOrigin(r)
	if !ok {
		return false
	}
	return gotScheme == wantScheme && gotHost == wantHost
}

// SameOriginRequest reports whether r carries a valid Origin header matching
// the request's own scheme, host, and port. Used for WebSocket CheckOrigin.
func SameOriginRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" {
		if !strings.EqualFold(sfs, "same-origin") && !strings.EqualFold(sfs, "none") {
			return false
		}
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	return originMatchesRequest(origin, r)
}

func isSafeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// CSRF guards cookie-authenticated state-changing API endpoints against
// cross-site and cross-origin (including cross-port/cross-subdomain) forgery.
// Callers authenticating via Authorization: Bearer or Token headers are exempt.
func CSRF() gin.HandlerFunc {
	return func(c *gin.Context) {
		if isSafeMethod(c.Request.Method) {
			c.Next()
			return
		}
		if !c.GetBool(AuthViaCookieKey) {
			c.Next()
			return
		}

		traceID := GetTraceID(c)
		reject := func(msg string) {
			c.JSON(http.StatusForbidden, dto.Err(traceID, dto.CodeForbidden, msg, nil))
			c.Abort()
		}

		// 1) Fetch Metadata: reject cross-site and same-site (e.g. different port/subdomain) requests.
		if sfs := strings.TrimSpace(c.GetHeader("Sec-Fetch-Site")); sfs != "" {
			if !strings.EqualFold(sfs, "same-origin") && !strings.EqualFold(sfs, "none") {
				reject("Cross-origin request rejected")
				return
			}
		}

		// 2) Origin / Referer strict same-origin check (scheme + host + port).
		if origin := strings.TrimSpace(c.GetHeader("Origin")); origin != "" {
			if !originMatchesRequest(origin, c.Request) {
				reject("Cross-origin request rejected")
				return
			}
		} else if referer := strings.TrimSpace(c.GetHeader("Referer")); referer != "" {
			if !originMatchesRequest(referer, c.Request) {
				reject("Cross-origin request rejected")
				return
			}
		}

		// 3) Require application/json when a Content-Type or body is present,
		// blocking HTML form submissions (text/plain, form-urlencoded, multipart).
		ct := strings.TrimSpace(c.GetHeader("Content-Type"))
		hasBody := c.Request.ContentLength > 0 || len(c.Request.TransferEncoding) > 0 || c.Request.ContentLength == -1
		if ct != "" {
			mt, _, err := mime.ParseMediaType(ct)
			if err != nil || !strings.EqualFold(mt, "application/json") {
				reject("Content-Type must be application/json")
				return
			}
		} else if hasBody {
			reject("Content-Type must be application/json")
			return
		}

		c.Next()
	}
}
