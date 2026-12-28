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
// either directly or through a reverse proxy that sets X-Forwarded-Proto
// (including "wss" sent by proxies such as Traefik on WebSocket upgrades).
func RequestIsSecureHTTP(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	fp := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(fp, "https") || strings.EqualFold(fp, "wss")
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

func bareHostname(hostPort string) string {
	h, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		h = strings.Trim(hostPort, "[]")
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
}

func isIPHostname(hostPort string) bool {
	return net.ParseIP(bareHostname(hostPort)) != nil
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
	if gotScheme == wantScheme && gotHost == wantHost {
		return true
	}
	// Behind a reverse proxy (plain HTTP into rttys) on a domain name, an
	// upstream TLS-terminating LB or port mapping (e.g. 8443 -> 443) can make
	// forwarded scheme/port differ from the browser's Origin, and Chromium
	// omits Sec-Fetch-Site on WebSocket handshakes. Match exact domain hostname
	// only (never subdomains, never IP hosts where :10443 shares the IP).
	if r != nil && r.TLS == nil && gotScheme == "https" && !isIPHostname(wantHost) {
		return bareHostname(gotHost) == bareHostname(wantHost)
	}
	return false
}

// SameOriginRequest reports whether r originates from the platform's own
// origin. Used for WebSocket CheckOrigin.
//
// When a modern browser asserts Sec-Fetch-Site: same-origin (a forbidden header
// that neither cross-site nor same-site cross-port/subdomain pages can forge),
// it is trusted even when an upstream reverse proxy alters scheme/port headers.
func SameOriginRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" {
		if strings.EqualFold(sfs, "same-origin") {
			return origin != "" && !strings.EqualFold(origin, "null")
		}
		if !strings.EqualFold(sfs, "none") {
			return false
		}
	}
	if origin == "" {
		return false
	}
	return originMatchesRequest(origin, r)
}

// SameOriginNavigation guards cookie-authenticated navigation endpoints such as
// /web/:devid/... so a same-site device page (e.g. :10443) or cross-site page
// cannot pivot the browser into opening another device.
func SameOriginNavigation(r *http.Request) bool {
	if r == nil {
		return false
	}
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" {
		return strings.EqualFold(sfs, "same-origin") || strings.EqualFold(sfs, "none")
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		return originMatchesRequest(origin, r)
	}
	if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" {
		return originMatchesRequest(referer, r)
	}
	return true
}

func isSafeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

func enforceCSRF(c *gin.Context) {
	traceID := GetTraceID(c)
	reject := func(msg string) {
		c.JSON(http.StatusForbidden, dto.Err(traceID, dto.CodeForbidden, msg, nil))
		c.Abort()
	}

	// 1) Fetch Metadata: same-origin is browser-enforced (tolerates proxy
	// scheme/port rewrites); same-site (e.g. :10443 or subdomain) and
	// cross-site are rejected immediately.
	sfs := strings.TrimSpace(c.GetHeader("Sec-Fetch-Site"))
	browserSameOrigin := false
	if sfs != "" {
		if strings.EqualFold(sfs, "same-origin") {
			if origin := strings.TrimSpace(c.GetHeader("Origin")); strings.EqualFold(origin, "null") {
				reject("Cross-origin request rejected")
				return
			}
			browserSameOrigin = true
		} else if !strings.EqualFold(sfs, "none") {
			reject("Cross-origin request rejected")
			return
		}
	}

	// 2) Fallback Origin / Referer strict same-origin check when the browser
	// did not assert Sec-Fetch-Site: same-origin.
	if !browserSameOrigin {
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

// CSRF guards cookie-authenticated state-changing API endpoints against
// cross-site and cross-origin (including cross-port/cross-subdomain) forgery.
// Callers authenticating via Authorization: Bearer or Token headers are exempt.
func CSRF() gin.HandlerFunc {
	return func(c *gin.Context) {
		if isSafeMethod(c.Request.Method) || !c.GetBool(AuthViaCookieKey) {
			c.Next()
			return
		}
		enforceCSRF(c)
	}
}

// LoginCSRF guards POST /api/login against login-CSRF (cross-origin form posts
// planting a session cookie in the victim's browser) while still allowing
// non-browser JSON API callers.
func LoginCSRF() gin.HandlerFunc {
	return func(c *gin.Context) {
		if isSafeMethod(c.Request.Method) {
			c.Next()
			return
		}
		enforceCSRF(c)
	}
}
