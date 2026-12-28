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
