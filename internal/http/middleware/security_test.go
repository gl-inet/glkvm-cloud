package middleware

import (
	"bytes"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSessionCookieAttributes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name       string
		tls        bool
		xfProto    string
		wantSecure bool
	}{
		{"plain HTTP", false, "", false},
		{"direct TLS", true, "", true},
		{"reverse proxy HTTPS", false, "https", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			if tc.xfProto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.xfProto)
			}
			c.Request = req
			SetSessionCookie(c, "tok123")

			cookies := w.Result().Cookies()
			if len(cookies) != 1 {
				t.Fatalf("cookies = %d, want 1", len(cookies))
			}
			ck := cookies[0]
			if ck.Name != "sid" || ck.Value != "tok123" || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode || ck.Secure != tc.wantSecure || ck.Path != "/" || ck.Domain != "" {
				t.Errorf("cookie = %+v, want HttpOnly SameSite=Lax Secure=%v host-only", ck, tc.wantSecure)
			}
		})
	}
}

func TestSameOriginRequest(t *testing.T) {
	mk := func(host, origin, xfHost, xfProto, sfs string, overTLS bool) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/connect/dev1", nil)
		r.Host = host
		if overTLS {
			r.TLS = &tls.ConnectionState{}
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if xfHost != "" {
			r.Header.Set("X-Forwarded-Host", xfHost)
		}
		if xfProto != "" {
			r.Header.Set("X-Forwarded-Proto", xfProto)
		}
		if sfs != "" {
			r.Header.Set("Sec-Fetch-Site", sfs)
		}
		return r
	}

	cases := []struct {
		name string
		req  *http.Request
		want bool
	}{
		{"same origin IP https", mk("106.55.158.199", "https://106.55.158.199", "", "", "same-origin", true), true},
		{"same origin explicit 443", mk("106.55.158.199:443", "https://106.55.158.199", "", "", "", true), true},
		{"reverse proxy match", mk("127.0.0.1:443", "https://kvm.example.com", "kvm.example.com", "https", "same-origin", false), true},
		{"cross-port 10443 to 443", mk("106.55.158.199", "https://106.55.158.199:10443", "", "", "same-site", true), false},
		{"cross-subdomain", mk("kvm.example.com", "https://dev1.kvm.example.com", "", "", "same-site", true), false},
		{"cross-site", mk("106.55.158.199", "https://evil.example", "", "", "cross-site", true), false},
		{"null origin", mk("106.55.158.199", "null", "", "", "", true), false},
		{"missing origin", mk("106.55.158.199", "", "", "", "", true), false},
		{"scheme mismatch", mk("106.55.158.199", "http://106.55.158.199", "", "", "", true), false},
	}
	for _, tc := range cases {
		if got := SameOriginRequest(tc.req); got != tc.want {
			t.Errorf("%s: SameOriginRequest = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCSRFMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Trace())
	r.Use(func(c *gin.Context) {
		c.Set(AuthViaCookieKey, c.GetHeader("Authorization") == "" && c.GetHeader("Token") == "")
		c.Next()
	})
	r.Use(CSRF())
	r.POST("/api/users", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"code": "OK"}) })
	r.GET("/api/users", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"code": "OK"}) })

	cases := []struct {
		name     string
		method   string
		ct       string
		origin   string
		referer  string
		sfs      string
		authHdr  string
		body     string
		wantCode int
	}{
		{"GET is safe", http.MethodGet, "", "https://evil.example", "", "cross-site", "", "", http.StatusOK},
		{"same-origin JSON POST", http.MethodPost, "application/json", "https://106.55.158.199", "", "same-origin", "", `{"a":1}`, http.StatusOK},
		{"text/plain form CSRF blocked", http.MethodPost, "text/plain;charset=UTF-8", "https://106.55.158.199", "", "same-origin", "", `{"a":1}`, http.StatusForbidden},
		{"form-urlencoded blocked", http.MethodPost, "application/x-www-form-urlencoded", "https://106.55.158.199", "", "", "", `a=1`, http.StatusForbidden},
		{"cross-site Origin blocked", http.MethodPost, "application/json", "https://evil.example", "", "cross-site", "", `{"a":1}`, http.StatusForbidden},
		{"cross-port 10443 Origin blocked", http.MethodPost, "application/json", "https://106.55.158.199:10443", "", "same-site", "", `{"a":1}`, http.StatusForbidden},
		{"null Origin blocked", http.MethodPost, "application/json", "null", "", "", "", `{"a":1}`, http.StatusForbidden},
		{"cross-origin Referer blocked", http.MethodPost, "application/json", "", "https://evil.example/page", "", "", `{"a":1}`, http.StatusForbidden},
		{"body without Content-Type blocked", http.MethodPost, "", "https://106.55.158.199", "", "", "", `{"a":1}`, http.StatusForbidden},
		{"empty body POST same-origin allowed (logout)", http.MethodPost, "", "https://106.55.158.199", "", "same-origin", "", "", http.StatusOK},
		{"Bearer token exempt from CSRF", http.MethodPost, "text/plain", "https://evil.example", "", "cross-site", "Bearer tok", `{"a":1}`, http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/api/users", bytes.NewBufferString(tc.body))
			req.Host = "106.55.158.199"
			req.TLS = &tls.ConnectionState{}
			if tc.ct != "" {
				req.Header.Set("Content-Type", tc.ct)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.referer != "" {
				req.Header.Set("Referer", tc.referer)
			}
			if tc.sfs != "" {
				req.Header.Set("Sec-Fetch-Site", tc.sfs)
			}
			if tc.authHdr != "" {
				req.Header.Set("Authorization", tc.authHdr)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.wantCode {
				t.Errorf("status = %d, want %d (body=%s)", w.Code, tc.wantCode, w.Body.String())
			}
		})
	}
}

func TestSameOriginRequestThroughProxies(t *testing.T) {
	for _, tc := range []struct {
		name, origin, host string
		tls                bool
		h                  map[string]string
		want               bool
	}{
		{"nginx 8443->443 with Sec-Fetch-Site same-origin", "https://www.example.com:8443", "www.example.com", false,
			map[string]string{"X-Forwarded-Host": "www.example.com", "X-Forwarded-Proto": "https", "X-Forwarded-Port": "443", "Sec-Fetch-Site": "same-origin"}, true},
		{"upstream TLS-terminating LB", "https://www.example.com", "www.example.com", false,
			map[string]string{"X-Forwarded-Host": "www.example.com", "X-Forwarded-Proto": "http", "X-Forwarded-Port": "80", "Sec-Fetch-Site": "same-origin"}, true},
		{"proxy missing X-Forwarded-Proto", "https://www.example.com", "www.example.com", false,
			map[string]string{"Sec-Fetch-Site": "same-origin"}, true},
		{"traefik ws proto wss without Sec-Fetch-Site", "https://www.example.com", "www.example.com", false,
			map[string]string{"X-Forwarded-Host": "www.example.com", "X-Forwarded-Proto": "wss", "X-Forwarded-Port": "443"}, true},
		{"same-site cross-port still rejected", "https://106.55.158.199:10443", "106.55.158.199", true,
			map[string]string{"Sec-Fetch-Site": "same-site"}, false},
		{"same-origin with null Origin still rejected", "null", "106.55.158.199", true,
			map[string]string{"Sec-Fetch-Site": "same-origin"}, false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/connect/x", nil)
		r.Host = tc.host
		if tc.tls {
			r.TLS = &tls.ConnectionState{}
		}
		for k, v := range tc.h {
			r.Header.Set(k, v)
		}
		r.Header.Set("Origin", tc.origin)
		if got := SameOriginRequest(r); got != tc.want {
			t.Errorf("%s: SameOriginRequest = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSameOriginNavigation(t *testing.T) {
	mk := func(host, sfs, referer string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/web/dev2/https/127.0.0.1:443/", nil)
		r.Host = host
		r.TLS = &tls.ConnectionState{}
		if sfs != "" {
			r.Header.Set("Sec-Fetch-Site", sfs)
		}
		if referer != "" {
			r.Header.Set("Referer", referer)
		}
		return r
	}
	cases := []struct {
		name string
		req  *http.Request
		want bool
	}{
		{"same-origin from platform", mk("106.55.158.199", "same-origin", ""), true},
		{"direct address bar (none)", mk("106.55.158.199", "none", ""), true},
		{"same-site from :10443 rejected", mk("106.55.158.199", "same-site", ""), false},
		{"cross-site rejected", mk("106.55.158.199", "cross-site", ""), false},
		{"fallback matching Referer", mk("106.55.158.199", "", "https://106.55.158.199/#/device"), true},
		{"fallback :10443 Referer rejected", mk("106.55.158.199", "", "https://106.55.158.199:10443/"), false},
		{"no headers (non-browser client)", mk("106.55.158.199", "", ""), true},
	}
	for _, tc := range cases {
		if got := SameOriginNavigation(tc.req); got != tc.want {
			t.Errorf("%s: SameOriginNavigation = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSameOriginRequestChromiumWebSocketNoFetchSite(t *testing.T) {
	for _, tc := range []struct {
		name, origin, host, proto, port string
		tls                             bool
		want                            bool
	}{
		{"nginx 8443->443 domain no Sec-Fetch-Site", "https://www.example.com:8443", "www.example.com", "https", "443", false, true},
		{"nginx behind TLS LB domain no Sec-Fetch-Site", "https://www.example.com", "www.example.com", "http", "80", false, true},
		{"subdomain still rejected behind proxy", "https://dev1.example.com", "www.example.com", "https", "443", false, false},
		{"external domain still rejected behind proxy", "https://evil.example", "www.example.com", "https", "443", false, false},
		{"plain http cross-port origin rejected behind proxy", "http://www.example.com:10443", "www.example.com", "https", "443", false, false},
		{"IP cross-port :10443 still rejected even without TLS", "https://106.55.158.199:10443", "106.55.158.199", "https", "443", false, false},
		{"IP cross-port :10443 rejected with direct TLS", "https://106.55.158.199:10443", "106.55.158.199", "", "", true, false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/connect/x", nil)
		r.Host = tc.host
		if tc.tls {
			r.TLS = &tls.ConnectionState{}
		}
		if tc.proto != "" {
			r.Header.Set("X-Forwarded-Host", tc.host)
			r.Header.Set("X-Forwarded-Proto", tc.proto)
			r.Header.Set("X-Forwarded-Port", tc.port)
		}
		r.Header.Set("Origin", tc.origin)
		if got := SameOriginRequest(r); got != tc.want {
			t.Errorf("%s: SameOriginRequest = %v, want %v", tc.name, got, tc.want)
		}
	}
}
