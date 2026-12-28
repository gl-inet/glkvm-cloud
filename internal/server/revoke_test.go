package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"rttys/internal/store/sqlite"

	"github.com/gorilla/websocket"
)

func dialTestWS(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srvConnCh := make(chan *websocket.Conn, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err == nil {
			srvConnCh <- c
		}
	}))
	t.Cleanup(ts.Close)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	cli, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	srvConn := <-srvConnCh
	t.Cleanup(func() { srvConn.Close() })
	return srvConn, cli
}

func TestRemoteSessionRevocation(t *testing.T) {
	discardLogFile()
	setupAccessFixture(t)

	srv := &RttyServer{}
	d1End, d1Plat := net.Pipe()
	t.Cleanup(func() { d1End.Close(); d1Plat.Close() })
	go func() { buf := make([]byte, 1024); for { if _, err := d1End.Read(buf); err != nil { return } } }()
	dev1 := &Device{id: "dev-g1", conn: d1Plat, ctx: context.Background()}
	srv.GetGroup("", true).devices.Store("dev-g1", dev1)

	d2End, d2Plat := net.Pipe()
	t.Cleanup(func() { d2End.Close(); d2Plat.Close() })
	go func() { buf := make([]byte, 1024); for { if _, err := d2End.Read(buf); err != nil { return } } }()
	dev2 := &Device{id: "dev-g2", conn: d2Plat, ctx: context.Background()}
	srv.GetGroup("", true).devices.Store("dev-g2", dev2)

	addProxy := func(key, devid string, uid int64, lsid string) context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		httpProxySessions.Store(key, &HttpProxySession{
			ctx: ctx, cancel: cancel, devid: devid, destaddr: "127.0.0.1:443", userID: uid, loginSID: lsid,
		})
		t.Cleanup(func() { cancel(); httpProxySessions.Delete(key) })
		return ctx
	}
	addTerm := func(dev *Device, sid string, uid int64, lsid string) *User {
		sc, _ := dialTestWS(t)
		u := &User{conn: sc, sid: sid, dev: dev, userID: uid, loginSID: lsid}
		dev.users.Store(sid, u)
		t.Cleanup(func() { u.Close() })
		return u
	}

	// A) RevokeLoginSession (Logout) only closes sessions from that loginSID
	ctxAlice1 := addProxy("p-alice-1", "dev-g1", 2, "sid-alice")
	ctxAliceOther := addProxy("p-alice-other", "dev-g1", 2, "sid-alice-2")
	termAlice1 := addTerm(dev1, "t-alice-1", 2, "sid-alice")
	termAdmin := addTerm(dev1, "t-admin-1", 1, "sid-admin")

	srv.RevokeLoginSession("sid-alice")

	if ctxAlice1.Err() == nil || !termAlice1.closed.Load() {
		t.Fatalf("RevokeLoginSession did not close alice sid-alice sessions")
	}
	if ctxAliceOther.Err() != nil || termAdmin.closed.Load() {
		t.Fatalf("RevokeLoginSession affected unrelated sessions")
	}

	// B) ReconcileUserSessions after removing alice from ug1 -> closes alice's dev-g1 sessions, keeps admin's
	ctxAliceReconcile := addProxy("p-alice-rec", "dev-g1", 2, "sid-alice-2")
	termAliceRec := addTerm(dev1, "t-alice-rec", 2, "sid-alice-2")
	if err := sqlite.TryContainer().Gorm.Exec(`DELETE FROM user_group_members WHERE user_id = 2`).Error; err != nil {
		t.Fatal(err)
	}
	srv.ReconcileUserSessions(2)
	if ctxAliceReconcile.Err() == nil || !termAliceRec.closed.Load() {
		t.Fatalf("ReconcileUserSessions did not close alice's revoked dev-g1 sessions")
	}
	if termAdmin.closed.Load() {
		t.Fatalf("ReconcileUserSessions closed admin's terminal")
	}

	// C) RevokeUserSessions (DeleteUser / password change) drops all sessions for user
	ctxAdmin := addProxy("p-admin-all", "dev-g2", 1, "sid-admin")
	termAdmin2 := addTerm(dev2, "t-admin-2", 1, "sid-admin")
	httpProxyTickets.Store("tkt-admin-pending", &httpProxyTicket{
		proxySID: "p-admin-all", loginSID: "sid-admin", userID: 1, devid: "dev-g2", expiresAt: time.Now().Add(time.Minute),
	})
	srv.RevokeUserSessions(1)
	if ctxAdmin.Err() == nil || !termAdmin2.closed.Load() || !termAdmin.closed.Load() {
		t.Fatalf("RevokeUserSessions(1) did not close all admin sessions")
	}
	if _, still := httpProxyTickets.Load("tkt-admin-pending"); still {
		t.Fatalf("RevokeUserSessions(1) left pending ticket behind")
	}
}
