/*
 * MIT License
 *
 * Copyright (c) 2019 Jianhui Zhao <zhaojh329@gmail.com>
 *
 * Permission is hereby granted, free of charge, to any person obtaining a copy
 * of this software and associated documentation files (the "Software"), to deal
 * in the Software without restriction, including without limitation the rights
 * to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
 * copies of the Software, and to permit persons to whom the Software is
 * furnished to do so, subject to the following conditions:
 *
 * The above copyright notice and this permission notice shall be included in all
 * copies or substantial portions of the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
 * IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
 * FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
 * AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
 * LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
 * OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
 * SOFTWARE.
 */

package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"rttys/internal/proxy"
	"rttys/internal/store/sqlite"
	"rttys/utils"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
	"github.com/valyala/bytebufferpool"
)

type HttpProxySession struct {
	expire   atomic.Int64
	ctx      context.Context
	cancel   context.CancelFunc
	devid    string
	group    string
	destaddr string
	https    bool
	logID    int64 // device-event-log row id (0 if not recorded)
	userID   int64
	loginSID string
}

type httpProxyTicket struct {
	proxySID  string
	loginSID  string
	userID    int64
	devid     string
	expiresAt time.Time
}

var httpProxySessions = sync.Map{}
var httpProxyTickets = sync.Map{}

const (
	httpProxySessionsExpire = 15 * time.Minute
	httpProxyTicketTTL      = 30 * time.Second
)

func proxySessionSetCookie(sid, cookiePath string, secure bool) string {
	if secure {
		return fmt.Sprintf("rtty-http-sid=%s; Path=%s; HttpOnly; Secure; SameSite=Lax", sid, cookiePath)
	}
	return fmt.Sprintf("rtty-http-sid=%s; Path=%s; HttpOnly; SameSite=Lax", sid, cookiePath)
}

func isAllowedKVMWebTarget(ip net.IP, port uint16) bool {
	return ip != nil && ip.Equal(net.IPv4(127, 0, 0, 1)) && (port == 443 || port == 80)
}

func redactProxyURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		if idx := strings.Index(raw, "?"); idx >= 0 {
			return raw[:idx] + "?[redacted]"
		}
		return raw
	}
	q := u.Query()
	if q.Has("rttysid") {
		q.Set("rttysid", "[redacted]")
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func deleteTicketsForProxySID(proxySID string) {
	httpProxyTickets.Range(func(k, v any) bool {
		if tkt, ok := v.(*httpProxyTicket); ok && tkt.proxySID == proxySID {
			httpProxyTickets.Delete(k)
		}
		return true
	})
}

// The device web learns it is open remotely through this platform, so it can
// hide what would cut the tunnel it is served over: the page reads the
// cookie, the device's web server the request header.
const (
	cloudSessionCookie = "cloud-session-flag"
	cloudSessionHeader = "X-Cloud-Session-Flag"
	cloudSessionValue  = "selfhost"
)

// cloudSessionSetCookie is the Set-Cookie value marking a remote session,
// for the pages under path. The page must read it, so no HttpOnly;
// SameSite=None needs Secure, which only holds over HTTPS.
func cloudSessionSetCookie(secure bool, path string) string {
	if secure {
		return cloudSessionCookie + "=" + cloudSessionValue + "; Path=" + path + "; Secure; SameSite=None"
	}
	return cloudSessionCookie + "=" + cloudSessionValue + "; Path=" + path + "; SameSite=Lax"
}

// Path-based device access: an entry nginx serves each device under
// /access/<devid> on the platform's own host. It strips the prefix, names the
// device in accessIDHeader (set over whatever the browser sent) and marks
// every platform request with accessStyleHeader: path, so the platform hands
// out /access/<devid> addresses instead of per-device hosts.
const (
	accessIDHeader    = "X-KVM-Access-ID"
	accessStyleHeader = "X-KVM-Access-Style"
)

func (ses *HttpProxySession) Expire() {
	ses.expire.Store(time.Now().Add(httpProxySessionsExpire).Unix())
}

func (ses *HttpProxySession) String() string {
	return fmt.Sprintf("{devid: %s, group: %s, destaddr: %s, https: %v}",
		ses.devid, ses.group, ses.destaddr, ses.https)
}

// endWebSessionLog stamps ended_at on the web-session log row, if any.
// Safe to call on a session whose log was never recorded (logID == 0).
func endWebSessionLog(ses *HttpProxySession) {
	if ses == nil || ses.logID == 0 {
		return
	}
	cont := sqlite.TryContainer()
	if cont == nil || cont.DeviceLogSvc == nil {
		return
	}
	cont.DeviceLogSvc.EndSession(context.Background(), ses.logID)
}

func (srv *RttyServer) ListenHttpProxy() {
	cfg := &srv.cfg

	if cfg.AddrHttpProxy != "" {
		addr, err := net.ResolveTCPAddr("tcp", cfg.AddrHttpProxy)
		if err != nil {
			log.Warn().Msg("invalid http proxy addr: " + err.Error())
		} else {
			srv.httpProxyPort = addr.Port
		}
	}

	ln, err := net.Listen("tcp", cfg.AddrHttpProxy)
	if err != nil {
		log.Fatal().Msg(err.Error())
	}
	defer ln.Close()

	// In reverse proxy mode (TLS terminated by nginx), never enable TLS here.
	enableTLS := !cfg.ReverseProxyEnabled && cfg.SslCert != "" && cfg.SslKey != ""
	if enableTLS {
		crt, err := tls.LoadX509KeyPair(cfg.SslCert, cfg.SslKey)
		if err != nil {
			log.Fatal().Msg(err.Error())
		}

		tlsConfig := &tls.Config{Certificates: []tls.Certificate{crt}}

		ln = tls.NewListener(ln, tlsConfig)
	}

	srv.httpProxyPort = ln.Addr().(*net.TCPAddr).Port

	log.Info().Msgf("Listen http proxy on: %s", ln.Addr().(*net.TCPAddr))

	go httpProxySessionsClean()

	for {
		c, err := ln.Accept()
		if err != nil {
			log.Error().Msg(err.Error())
			continue
		}

		go doHttpProxy(srv, c)
	}
}

func httpProxySessionsClean() {
	for {
		time.Sleep(time.Second * 30)

		now := time.Now()
		httpProxyTickets.Range(func(key, value any) bool {
			tkt := value.(*httpProxyTicket)
			if now.After(tkt.expiresAt) {
				httpProxyTickets.Delete(key)
			}
			return true
		})
		httpProxySessions.Range(func(key, value any) bool {
			ses := value.(*HttpProxySession)
			if now.Unix() > ses.expire.Load() {
				log.Debug().Msgf("Http proxy session expired for device '%s'", ses.devid)
				endWebSessionLog(ses)
				ses.cancel()
				httpProxySessions.Delete(key)
				deleteTicketsForProxySID(key.(string))
			}
			return true
		})
	}
}

func doHttpProxy(srv *RttyServer, c net.Conn) {
	defer LogPanic()
	defer c.Close()

	br := bufio.NewReader(c)

	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}

	domain, port, proto := proxy.GetRequestHostInfo(req)
	log.Debug().Msgf("http proxy incoming host=%s port=%s proto=%s uri=%s",
		domain, port, proto, redactProxyURL(req.URL.String()))
	// The device is named by the path (through nginx), by the first label of
	// a per-device host, or not at all (access by IP).
	devID := strings.TrimSpace(req.Header.Get(accessIDHeader))
	pathAccess := devID != ""
	if pathAccess {
		// It ends up in a cookie path: the same shape as a session ID only.
		if !validProxySessionID(devID) {
			sendHTTPErrorResponse(c, "invalid")
			return
		}
		log.Debug().Msgf("deviceId from path: %s", devID)
	} else if id, ok := proxy.ExtractDeviceIDFromHost(domain); ok {
		devID = id
		log.Debug().Msgf("parsed deviceId from host: %s", devID)
	} else {
		log.Debug().Msgf("host is IP or invalid, skip deviceId parsing")
	}

	queryParams := req.URL.Query()
	name := queryParams.Get("rttysid")
	if name != "" {
		// It goes into a response header: take only an ID this platform could
		// have issued, so a crafted link cannot add headers of its own.
		if !validProxySessionID(name) {
			sendHTTPErrorResponse(c, "invalid")
			return
		}
		// Redeem a short-lived one-time ticket issued by httpProxyRedirect.
		rawTkt, ok := httpProxyTickets.LoadAndDelete(name)
		if !ok {
			sendHTTPErrorResponse(c, "unauthorized")
			return
		}
		tkt := rawTkt.(*httpProxyTicket)
		if time.Now().After(tkt.expiresAt) {
			sendHTTPErrorResponse(c, "unauthorized")
			return
		}
		if devID != "" && devID != tkt.devid {
			sendHTTPErrorResponse(c, "invalid")
			return
		}
		// On a shared host (IP or path access), the browser sends the platform
		// sid cookie: require it to match the login session that created this proxy.
		sharedHost := devID == "" || pathAccess
		if sharedHost && tkt.loginSID != "" {
			sidCookie, err := req.Cookie("sid")
			if err != nil || strings.TrimSpace(sidCookie.Value) != tkt.loginSID {
				sendHTTPErrorResponse(c, "unauthorized")
				return
			}
		}
		if _, ok := httpProxySessions.Load(tkt.proxySID); !ok {
			sendHTTPErrorResponse(c, "unauthorized")
			return
		}
		// Under /access/<devid> the cookies stay on that device's path, so
		// devices open side by side in one browser keep their own sessions.
		location, cookiePath := "/", "/"
		if pathAccess {
			location, cookiePath = "/access/"+devID+"/", "/access/"+devID
		}
		_, overTLS := c.(*tls.Conn)
		secure := overTLS || proto == "https"
		Write302WithCookies(c, location,
			proxySessionSetCookie(tkt.proxySID, cookiePath, secure),
			cloudSessionSetCookie(secure, cookiePath))
		return
	}

	cookie, err := req.Cookie("rtty-http-sid")
	if err != nil {
		log.Debug().Msgf(`not found cookie "rtty-http-sid"`)
		sendHTTPErrorResponse(c, "invalid")
		return
	}
	sid := cookie.Value

	sesVal, ok := httpProxySessions.Load(sid)
	if !ok {
		log.Debug().Msg("not found httpProxySession")
		sendHTTPErrorResponse(c, "unauthorized")
		return
	}

	ses := sesVal.(*HttpProxySession)
	if ses.loginSID != "" && sessionStore != nil {
		if _, ok := sessionStore.Get(ses.loginSID); !ok {
			if _, loaded := httpProxySessions.LoadAndDelete(sid); loaded {
				endWebSessionLog(ses)
				ses.cancel()
			}
			sendHTTPErrorResponse(c, "unauthorized")
			return
		}
	}

	dev := srv.GetDevice(ses.group, ses.devid)
	if dev == nil {
		log.Debug().Msgf(`device "%s" group "%s" offline`, ses.devid, ses.group)
		sendHTTPErrorResponse(c, "offline")
		return
	}

	// 3) match hostDevID vs session devid, and optionally lookup by hostDevID
	if devID != "" {
		match := devID == ses.devid
		log.Debug().Msgf(
			"http proxy devid check: hostDevID=%s sessionDevid=%s match=%v hostDevFound=%v group=%s",
			devID, ses.devid, match, domain, ses.group,
		)

		// If you want, you can also log when mismatch happens
		if !match {
			log.Info().Msgf(
				"http proxy devid mismatch: hostDevID=%s sessionDevid=%s group=%s host=%s uri=%s",
				devID, ses.devid, ses.group, domain, redactProxyURL(req.URL.String()),
			)
			sendHTTPErrorResponse(c, "invalid")
			return
		}
	} else {
		log.Debug().Msgf(
			"http proxy devid check skipped: no hostDevID (host=%s) group=%s sessionDevid=%s",
			domain, ses.group, ses.devid,
		)
	}

	hostHeaderRewrite := ses.destaddr

	destAddr := genDestAddr(hostHeaderRewrite)
	srcAddr := tcpAddr2Bytes(c.RemoteAddr().(*net.TCPAddr))

	ctx, cancel := context.WithCancel(ses.ctx)
	defer cancel()

	go func() {
		<-ctx.Done()
		c.Close()
		log.Debug().Msgf("http proxy conn closed: %s", ses)
		dev.https.Delete(string(srcAddr))
		sendHttpReq(dev, ses.https, srcAddr[:], destAddr, nil)
	}()

	log.Debug().Msgf("new http proxy conn: %s", ses)

	dev.https.Store(string(srcAddr), c)

	// Accessed by IP or by path, the page is on the platform's own host, so
	// the browser sends it the platform's cookies too.
	hpw := &HttpProxyWriter{destAddr, srcAddr, hostHeaderRewrite, dev, ses.https, devID == "" || pathAccess}

	req.Host = hostHeaderRewrite
	hpw.WriteRequest(req)

	if req.Header.Get("Upgrade") == "websocket" {
		b := make([]byte, 4096)

		for {
			n, err := c.Read(b)
			if err != nil {
				return
			}
			sendHttpReq(dev, ses.https, srcAddr, destAddr, b[:n])
			ses.Expire()
		}
	} else {
		for {
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			hpw.WriteRequest(req)
			ses.Expire()
		}
	}
}

func httpProxyRedirect(srv *RttyServer, c *gin.Context, group string) {
	cfg := &srv.cfg
	devid := c.Param("devid")
	proto := c.Param("proto")
	addr := c.Param("addr")
	rawPath := c.Param("path")
	log.Info().Msgf("httpProxyRedirect devid: %s, proto: %s, addr: %s, path: %s", devid, proto, addr, rawPath)

	if !callUserHookUrl(cfg, c) {
		c.Status(http.StatusForbidden)
		return
	}

	log.Debug().Msgf("httpProxyRedirect devid: %s, proto: %s, addr: %s, path: %s", devid, proto, addr, rawPath)

	destIP, destPort, err := httpProxyVaildAddr(addr)
	if err != nil {
		log.Debug().Msgf("invalid addr: %s", addr)
		c.Status(http.StatusBadRequest)
		return
	}

	path, err := url.Parse(rawPath)
	if err != nil {
		log.Debug().Msgf("invalid path: %s", rawPath)
		c.Status(http.StatusBadRequest)
		return
	}

	dev := srv.GetDevice(group, devid)
	if dev == nil {
		c.Redirect(http.StatusFound, "/error/offline")
		return
	}

	if dev.IsKVM() && !isAllowedKVMWebTarget(destIP, destPort) {
		log.Warn().Str("devid", devid).Str("addr", addr).Msg("rejected non-loopback web proxy target for KVM device")
		c.Data(http.StatusForbidden, "text/html; charset=utf-8", []byte(generateErrorHTML("unauthorized")))
		return
	}

	location := c.Request.Header.Get("HttpProxyRedir")
	log.Info().Msgf("HttpProxyRedir location: %s, devid: %s", location, devid)
	if location == "" {
		location = cfg.HttpProxyRedirURL
		if location != "" {
			log.Debug().Msgf("use HttpProxyRedirURL from config: %s, devid: %s", location, devid)
		}
	} else {
		log.Debug().Msgf("use HttpProxyRedir from HTTP header: %s, devid: %s", location, devid)
	}

	if location == "" {
		host, _, err := net.SplitHostPort(c.Request.Host)
		if err != nil {
			host = c.Request.Host
		}

		location = "http://" + host

		if srv.httpProxyPort != 80 {
			location += fmt.Sprintf(":%d", srv.httpProxyPort)
		}
	}

	location += path.Path

	if path.RawQuery != "" {
		location += "&" + path.RawQuery
	}

	if oldSID, err := c.Cookie("rtty-http-sid"); err == nil && oldSID != "" {
		if v, loaded := httpProxySessions.LoadAndDelete(oldSID); loaded {
			s := v.(*HttpProxySession)
			endWebSessionLog(s)
			s.cancel()
			deleteTicketsForProxySID(oldSID)
			log.Debug().Msgf("del old httpProxySession for device %q", devid)
		}
	}

	loginSID := loginSIDFromCtx(c)
	userID := userIDFromCtx(c)

	proxySID := utils.GenUniqueID()
	ticket := utils.GenUniqueID()
	ctx, cancel := context.WithCancel(dev.ctx)

	ses := &HttpProxySession{
		ctx:      ctx,
		cancel:   cancel,
		devid:    devid,
		group:    group,
		destaddr: addr,
		https:    proto == "https",
		userID:   userID,
		loginSID: loginSID,
	}
	if cont := sqlite.TryContainer(); cont != nil && cont.DeviceLogSvc != nil {
		actorID, actorName := principalFromCtx(c)
		if dev.IsKVM() {
			// A KVM's own web UI → remote_control
			ses.logID = cont.DeviceLogSvc.StartRemoteControlSession(
				c.Request.Context(), devid, dev.desc, actorID, actorName, c.ClientIP())
			if cont.NotificationSvc != nil {
				cont.NotificationSvc.NotifyRemoteAccess("Remote Control", devid, dev.desc, actorName, c.ClientIP())
			}
		} else {
			ses.logID = cont.DeviceLogSvc.StartRemoteWebSession(
				c.Request.Context(), devid, dev.desc, actorID, actorName, c.ClientIP(), addr, proto)
			if cont.NotificationSvc != nil {
				cont.NotificationSvc.NotifyRemoteAccess("Remote Web", devid, dev.desc, actorName, c.ClientIP())
			}
		}
	}
	ses.Expire()
	httpProxySessions.Store(proxySID, ses)
	httpProxyTickets.Store(ticket, &httpProxyTicket{
		proxySID:  proxySID,
		loginSID:  loginSID,
		userID:    userID,
		devid:     devid,
		expiresAt: time.Now().Add(httpProxyTicketTTL),
	})

	// Re-check login session and device authorization after storing the proxy
	// session, closing the window if access was revoked during a slow hook.
	revoked := false
	if loginSID != "" && sessionStore != nil {
		if _, ok := sessionStore.Get(loginSID); !ok {
			revoked = true
		}
	}
	if !revoked && userID > 0 && !canUserAccessDevice(c.Request.Context(), userID, devid) {
		revoked = true
	}
	if revoked {
		httpProxyTickets.Delete(ticket)
		if _, loaded := httpProxySessions.LoadAndDelete(proxySID); loaded {
			endWebSessionLog(ses)
			ses.cancel()
		}
		forbidDeviceAccess(c)
		return
	}

	log.Debug().Msgf("new httpProxySession created for device %q", devid)

	domain := c.Request.Header.Get("HttpProxyRedirDomain")
	if domain == "" {
		domain = cfg.HttpProxyRedirDomain
		if domain != "" {
			log.Debug().Msgf("set cookie domain from config: %s, devid: %s", domain, devid)
		}
	} else {
		log.Debug().Msgf("set cookie domain from HTTP header: %s, devid: %s", domain, devid)
	}

	// Path-based access, when the entry nginx says so. Only devices that
	// joined with an access code run firmware whose web works under the
	// /access/<devid> prefix; the others keep their per-device host.
	if strings.EqualFold(strings.TrimSpace(c.GetHeader(accessStyleHeader)), "path") && dev.certMAC != "" {
		location = pathAccessLocation(c.Request, devid, path.Path, ticket)
		log.Info().Msgf("Using path redirect: %s", redactProxyURL(location))
		c.Redirect(http.StatusFound, location)
		return
	}

	// Get domain info
	host := c.Request.Host
	hostname, _, err := net.SplitHostPort(host)
	if err != nil {
		hostname = host
	}
	log.Info().Msgf("hostname: %s", hostname)

	ip := net.ParseIP(hostname)
	isIP := ip != nil
	if isIP {
		location = fmt.Sprintf("https://%s%s?rttysid=%s", hostname, cfg.AddrHttpProxy, ticket)
		log.Info().Msgf("Using IP redirect: %s", redactProxyURL(location))
	} else {
		redirHost := proxy.BuildRedirectHost(hostname, devid)
		// Keep original behavior when NOT in reverse proxy mode
		if !cfg.ReverseProxyEnabled {
			location = fmt.Sprintf("https://%s%s?rttysid=%s", redirHost, cfg.AddrHttpProxy, ticket)
			log.Info().Msgf("Using domain redirect: %s", redactProxyURL(location))
		} else {
			// ---- verify forwarded headers from reverse proxy ----
			rawHost := c.GetHeader("Host")
			xfHost := c.GetHeader("X-Forwarded-Host")
			xfProto := c.GetHeader("X-Forwarded-Proto")
			xfPort := c.GetHeader("X-Forwarded-Port")
			xRealIP := c.GetHeader("X-Real-IP")
			xFF := c.GetHeader("X-Forwarded-For")

			log.Info().Msgf(
				"reverse-proxy info: method=%s uri=%s host=%q tls=%v remoteIP=%q",
				c.Request.Method,
				c.Request.URL.String(),
				rawHost,
				c.Request.TLS != nil,
				c.ClientIP(),
			)
			log.Info().Msgf(
				"reverse-proxy headers: Host=%q X-Forwarded-Host=%q X-Forwarded-Proto=%q X-Forwarded-Port=%q X-Real-IP=%q X-Forwarded-For=%q",
				rawHost, xfHost, xfProto, xfPort, xRealIP, xFF,
			)

			// -------------------------------------------------
			// Proxy mode:
			// 1) If DEVICE_ENDPOINT_HOST is configured, use it directly
			// 2) Otherwise, fallback to forwarded-header logic
			// -------------------------------------------------

			// 0) scheme: follow reverse proxy
			scheme := ""
			if v := strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")); v != "" {
				scheme = strings.ToLower(strings.Split(v, ",")[0])
			} else if c.Request.TLS != nil {
				scheme = "https"
			} else {
				scheme = "http"
			}

			// [A] Prefer explicit DEVICE_ENDPOINT_HOST if set
			if v := strings.TrimSpace(cfg.DeviceEndpointHost); v != "" {
				endpoint := v // already normalized when reading env: host[:port] only

				baseHost := endpoint
				port := ""
				if h, p, err := net.SplitHostPort(endpoint); err == nil {
					baseHost = h
					port = p
				}

				// Build device host: <deviceId>.<baseHost>
				// NOTE: DEVICE_ENDPOINT_HOST is a base domain (host[:port]) for device access,
				baseHost = strings.TrimSuffix(strings.TrimSpace(baseHost), ".")
				deviceHost := devid
				if baseHost != "" {
					deviceHost = devid + "." + baseHost
				}

				hostPort := proxy.JoinHostPortIfNeeded(deviceHost, scheme, port)

				redirectPath := c.Request.URL.Path
				location = proxy.BuildRedirectLocation(scheme, hostPort, redirectPath, ticket)
				log.Info().Msgf("Using domain redirect (proxy mode, DEVICE_ENDPOINT_HOST): %s", redactProxyURL(location))
			} else {
				// 1) external port: prefer the one user actually accessed
				port := ""
				if fp := strings.TrimSpace(c.GetHeader("X-Forwarded-Port")); fp != "" {
					port = strings.TrimSpace(strings.Split(fp, ",")[0])
				} else if fh := strings.TrimSpace(c.GetHeader("X-Forwarded-Host")); fh != "" {
					fh = strings.TrimSpace(strings.Split(fh, ",")[0])
					if _, p, err := net.SplitHostPort(fh); err == nil && p != "" {
						port = p
					}
				}
				log.Info().Msgf("port: %s", port)

				// 3) Build host: in proxy mode redirect domain to be redirHost
				hostPort := proxy.JoinHostPortIfNeeded(redirHost, scheme, port)

				redirectPath := c.Request.URL.Path
				location = proxy.BuildRedirectLocation(scheme, hostPort, redirectPath, ticket)
				log.Info().Msgf("Using domain redirect (proxy mode): %s", redactProxyURL(location))
			}
		}
	}

	log.Info().Msgf("Final redirect location: %s", redactProxyURL(location))
	c.Redirect(http.StatusFound, location)
}

// pathAccessLocation is where the browser opens devid by path: on the host it
// is already on, as the entry nginx forwarded it.
func pathAccessLocation(req *http.Request, devid, reqPath, sid string) string {
	first := func(v string) string { return strings.TrimSpace(strings.Split(v, ",")[0]) }

	scheme := strings.ToLower(first(req.Header.Get("X-Forwarded-Proto")))
	if scheme == "" {
		scheme = "https"
		if req.TLS == nil {
			scheme = "http"
		}
	}
	host := first(req.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = req.Host
	}
	port := ""
	if h, p, err := net.SplitHostPort(host); err == nil {
		host, port = h, p
	} else {
		port = first(req.Header.Get("X-Forwarded-Port"))
	}
	return proxy.BuildAccessPathLocation(scheme, proxy.JoinHostPortIfNeeded(host, scheme, port), devid, reqPath, sid)
}

func sendHttpReq(dev *Device, https bool, srcAddr []byte, destAddr []byte, data []byte) {
	bb := bytebufferpool.Get()
	defer bytebufferpool.Put(bb)

	if dev.proto > 3 {
		if https {
			bb.WriteByte(1)
		} else {
			bb.WriteByte(0)
		}
	}

	bb.Write(srcAddr)
	bb.Write(destAddr)
	bb.Write(data)

	dev.WriteMsg(msgTypeHttp, "", bb.Bytes())
}

func genDestAddr(addr string) []byte {
	destIP, destPort, err := httpProxyVaildAddr(addr)
	if err != nil {
		return nil
	}

	b := make([]byte, 6)
	copy(b, destIP)

	binary.BigEndian.PutUint16(b[4:], destPort)

	return b
}

func tcpAddr2Bytes(addr *net.TCPAddr) []byte {
	b := make([]byte, 18)

	binary.BigEndian.PutUint16(b[:2], uint16(addr.Port))

	copy(b[2:], addr.IP)

	return b
}

func httpProxyVaildAddr(addr string) (net.IP, uint16, error) {
	ips, ports, err := net.SplitHostPort(addr)
	if err != nil {
		ips = addr
		ports = "80"
	}

	ip := net.ParseIP(ips)
	if ip == nil {
		return nil, 0, errors.New("invalid IPv4 Addr")
	}

	ip = ip.To4()
	if ip == nil {
		return nil, 0, errors.New("invalid IPv4 Addr")
	}

	port, err := strconv.Atoi(ports)
	if err != nil || port < 1 || port > 65535 {
		return nil, 0, errors.New("invalid port")
	}

	return ip, uint16(port), nil
}

type HttpProxyWriter struct {
	destAddr          []byte
	srcAddr           []byte
	hostHeaderRewrite string
	dev               *Device
	https             bool
	sharedHost        bool // the platform's own host: its cookies come along
}

func (rw *HttpProxyWriter) Write(p []byte) (n int, err error) {
	sendHttpReq(rw.dev, rw.https, rw.srcAddr, rw.destAddr, p)
	return len(p), nil
}

func (rw *HttpProxyWriter) WriteRequest(req *http.Request) {
	markProxyRequest(req, rw.hostHeaderRewrite, rw.sharedHost)
	req.Write(rw)
}

// platformLoginCookies are set on the platform's own host: the login session
// (sid, see ui/src/utils/auth.ts) and the 2FA trusted device (td).
var platformLoginCookies = []string{"sid", "td"}

// markProxyRequest readies a browser request for the device. The session
// header is set, not added, so the browser cannot claim otherwise. The
// platform's cookies stay behind: always the proxy session, and on a host
// shared with the platform the login too. A device on its own host keeps
// any cookie of its own that happens to share one of those names.
func markProxyRequest(req *http.Request, host string, sharedHost bool) {
	req.Host = host
	req.Header.Set(cloudSessionHeader, cloudSessionValue)
	req.Header.Del(accessIDHeader)
	req.Header.Del(accessStyleHeader)
	dropCookies(req.Header, func(name string) bool {
		return name == "rtty-http-sid" || sharedHost && slices.Contains(platformLoginCookies, name)
	})
}

// dropCookies removes the cookies drop picks from the Cookie header, leaving
// the others byte for byte: parsing them would lose any a device web set in
// a form net/http does not accept.
func dropCookies(h http.Header, drop func(name string) bool) {
	lines := h.Values("Cookie")
	if len(lines) == 0 {
		return
	}
	var kept []string
	for _, line := range lines {
		for _, pair := range strings.Split(line, ";") {
			pair = strings.TrimSpace(pair)
			name, _, _ := strings.Cut(pair, "=")
			if pair != "" && !drop(strings.TrimSpace(name)) {
				kept = append(kept, pair)
			}
		}
	}
	h.Del("Cookie")
	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}

// validProxySessionID reports whether s could be an ID from utils.GenUniqueID.
func validProxySessionID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z') {
			return false
		}
	}
	return true
}

func generateErrorHTML(errorType string) string {
	return fmt.Sprintf(
		`<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>RTTY</title>
    <style>
        body {
            font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
            background-color: #555;
            line-height: 1.6;
        }

        .error-container {
            display: flex;
            flex-direction: column;
            align-items: center;
            justify-content: center;
            min-height: 60vh;
            text-align: center;
        }

        .error-icon {
            margin-bottom: 2rem;
            animation: fadeIn 0.8s ease-in-out;
        }

        .error-icon svg {
            width: 90px;
            height: 90px;
            fill: #f56565;
        }

        .error-content {
            max-width: 700px;
            animation: slideUp 0.8s ease-out 0.2s both;
        }

        .error-title {
            font-size: 1.8rem;
            font-weight: 600;
            color: #7a8fb0;
            margin-bottom: 1rem;
            line-height: 1.2;
        }

        .error-message {
            font-size: 1rem;
            color: #b6c1d3;
            margin-bottom: 2rem;
            line-height: 1.6;
            text-align: left;
        }

        @keyframes fadeIn {
            from {
                opacity: 0;
                transform: scale(0.8);
            }
            to {
                opacity: 1;
                transform: scale(1);
            }
        }

        @keyframes slideUp {
            from {
                opacity: 0;
                transform: translateY(20px);
            }
            to {
                opacity: 1;
                transform: translateY(0);
            }
        }
    </style>
</head>
<body>
    <div class="error-container">
        <div class="error-icon">
            <svg viewBox="0 0 24 24">
                <path d="M1 21h22L12 2 1 21zm12-3h-2v-2h2v2zm0-4h-2v-4h2v4z"/>
            </svg>
        </div>
        <div class="error-content">
            <h2 class="error-title" id="errorTitle"></h2>
            <p class="error-message" id="errorMessage"></p>
        </div>
    </div>

	<script>
        const translations = {
            en: {
                'Device Unavailable': 'Device Unavailable',
				'Invalid Request': 'Invalid Request',
				'Unauthorized Access': 'Unauthorized Access',
                'Device offline message': 'The device is currently offline. Please check the device status and try again.',
				'Invalid request message': 'The request is invalid or malformed',
				'Unauthorized request message': 'You are not authorized to access this resource. Please check your session and try again.'
            },
            'zh-CN': {
                'Device Unavailable': '璁惧涓嶅彲鐢?,
				'Invalid Request': '鏃犳晥璇锋眰',
				'Unauthorized Access': '鏈巿鏉冭闂?,
                'Device offline message': '璁惧褰撳墠绂荤嚎锛岃妫€鏌ヨ澶囩姸鎬佸悗閲嶈瘯銆?,
				'Invalid request message': '璇锋眰鏃犳晥鎴栨牸寮忛敊璇?,
				'Unauthorized request message': '鎮ㄦ棤鏉冭闂璧勬簮銆傝妫€鏌ユ偍鐨勪細璇濆苟閲嶈瘯銆?
            }
        };

        function t(key, lang) {
            return translations[lang][key] || translations.en[key] || key;
        }

        function updateContent() {
            const errorType = '%s';
            const lang = navigator.language === 'zh-CN' ? 'zh-CN' : 'en';

            let title = '', message = '';

            switch (errorType) {
			case 'offline':
				title = t('Device Unavailable', lang);
				message = t('Device offline message', lang);
				break;
			case 'invalid':
				title = t('Invalid Request', lang);
				message = t('Invalid request message', lang);
				break;
			case 'unauthorized':
				title = t('Unauthorized Access', lang);
				message = t('Unauthorized request message', lang);
				break;
            }

            document.getElementById('errorTitle').textContent = title;
            document.getElementById('errorMessage').textContent = message;

            // Update page title
            if (title) {
                document.title = title + ' - RTTY';
            } else {
                document.title = 'Error - RTTY';
            }
        }

        // Initialize page on load
        document.addEventListener('DOMContentLoaded', updateContent);
    </script>
</body>
</html>`, errorType)
}

func sendHTTPErrorResponse(conn net.Conn, errorType string) {
	htmlContent := generateErrorHTML(errorType)

	response := "HTTP/1.1 200 OK\r\n"
	response += "Content-Type: text/html; charset=utf-8\r\n"
	response += fmt.Sprintf("Content-Length: %d\r\n", len(htmlContent))
	response += "Connection: close\r\n"
	response += "\r\n"
	response += htmlContent

	conn.Write([]byte(response))
}

func Write302WithCookies(conn net.Conn, location string, cookies ...string) {
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/1.1 302 Found\r\nLocation: %s\r\n", location)
	for _, cookie := range cookies {
		fmt.Fprintf(&b, "Set-Cookie: %s\r\n", cookie)
	}
	b.WriteString("Content-Length: 0\r\nConnection: close\r\n\r\n")
	_, _ = conn.Write([]byte(b.String()))
}
