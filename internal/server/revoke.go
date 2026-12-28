package server

import (
	"context"
	"strings"

	"rttys/internal/domain/identity"
	"rttys/internal/store/sqlite"
)

// canUserAccessDevice checks whether user uid currently has permission to
// access devid, using the same visibility rules as canAccessDevice.
func canUserAccessDevice(ctx context.Context, uid int64, devid string) bool {
	devid = strings.TrimSpace(devid)
	if uid <= 0 || devid == "" {
		return false
	}

	cont := sqlite.TryContainer()
	if cont == nil || cont.Gorm == nil || cont.UserSvc == nil {
		return false
	}

	// GetByID rejects disabled or deleted accounts.
	u, err := cont.UserSvc.GetByID(ctx, uid)
	if err != nil || u == nil {
		return false
	}
	if u.Role == identity.RoleAdmin {
		return true
	}

	var n int64
	err = cont.Gorm.WithContext(ctx).Raw(
		`SELECT COUNT(1)
		   FROM devices d
		   JOIN user_group_device_group_links l ON l.device_group_id = d.device_group_id
		   JOIN user_group_members m ON m.group_id = l.user_group_id
		  WHERE d.ddns = ? AND m.user_id = ?`,
		devid, uid,
	).Scan(&n).Error
	return err == nil && n > 0
}

func revokeMatchingProxySessions(matchSes func(*HttpProxySession) bool, matchTkt func(*httpProxyTicket) bool) {
	if matchTkt != nil {
		httpProxyTickets.Range(func(key, value any) bool {
			if tkt, ok := value.(*httpProxyTicket); ok && matchTkt(tkt) {
				httpProxyTickets.Delete(key)
			}
			return true
		})
	}
	if matchSes != nil {
		httpProxySessions.Range(func(key, value any) bool {
			ses, ok := value.(*HttpProxySession)
			if !ok || !matchSes(ses) {
				return true
			}
			if _, loaded := httpProxySessions.LoadAndDelete(key); loaded {
				endWebSessionLog(ses)
				ses.cancel()
				if k, ok := key.(string); ok {
					deleteTicketsForProxySID(k)
				}
			}
			return true
		})
	}
}

func (srv *RttyServer) revokeMatchingTerminals(match func(u *User, devid string) bool) {
	if srv == nil || match == nil {
		return
	}
	srv.groups.Range(func(_, gv any) bool {
		dg, ok := gv.(*DeviceGroup)
		if !ok {
			return true
		}
		dg.devices.Range(func(_, dv any) bool {
			dev, ok := dv.(*Device)
			if !ok {
				return true
			}
			// Scan pending BEFORE users (reverse of handleLoginMsg's users.Store -> pending.Delete)
			// so a terminal transitioning between the two maps is always observed.
			dev.pending.Range(func(_, uv any) bool {
				if u, ok := uv.(*User); ok && match(u, dev.id) {
					u.Close()
				}
				return true
			})
			dev.users.Range(func(_, uv any) bool {
				if u, ok := uv.(*User); ok && match(u, dev.id) {
					u.Close()
				}
				return true
			})
			return true
		})
		return true
	})
}

// RevokeLoginSession tears down all web proxy and terminal sessions started
// under loginSID (e.g. on logout).
func (srv *RttyServer) RevokeLoginSession(loginSID string) {
	loginSID = strings.TrimSpace(loginSID)
	if loginSID == "" {
		return
	}
	revokeMatchingProxySessions(
		func(ses *HttpProxySession) bool { return ses.loginSID == loginSID },
		func(tkt *httpProxyTicket) bool { return tkt.loginSID == loginSID },
	)
	srv.revokeMatchingTerminals(func(u *User, _ string) bool {
		return u.loginSID == loginSID
	})
}

// RevokeUserSessions tears down all web proxy and terminal sessions owned by
// userID (e.g. on user deletion, password change, or role change).
func (srv *RttyServer) RevokeUserSessions(userID int64) {
	if userID <= 0 {
		return
	}
	revokeMatchingProxySessions(
		func(ses *HttpProxySession) bool { return ses.userID == userID },
		func(tkt *httpProxyTicket) bool { return tkt.userID == userID },
	)
	srv.revokeMatchingTerminals(func(u *User, _ string) bool {
		return u.userID == userID
	})
}

// ReconcileUserSessions re-checks device permissions for every active remote
// session owned by userID and closes any that are no longer authorized.
func (srv *RttyServer) ReconcileUserSessions(userID int64) {
	if userID <= 0 {
		return
	}
	ctx := context.Background()
	revokeMatchingProxySessions(
		func(ses *HttpProxySession) bool {
			return ses.userID == userID && !canUserAccessDevice(ctx, userID, ses.devid)
		},
		func(tkt *httpProxyTicket) bool {
			return tkt.userID == userID && !canUserAccessDevice(ctx, userID, tkt.devid)
		},
	)
	srv.revokeMatchingTerminals(func(u *User, devid string) bool {
		return u.userID == userID && !canUserAccessDevice(ctx, userID, devid)
	})
}

// ReconcileAllSessions re-checks device permissions for all active remote
// sessions and closes any whose owner no longer has access.
func (srv *RttyServer) ReconcileAllSessions() {
	ctx := context.Background()
	revokeMatchingProxySessions(
		func(ses *HttpProxySession) bool {
			return ses.userID > 0 && !canUserAccessDevice(ctx, ses.userID, ses.devid)
		},
		func(tkt *httpProxyTicket) bool {
			return tkt.userID > 0 && !canUserAccessDevice(ctx, tkt.userID, tkt.devid)
		},
	)
	srv.revokeMatchingTerminals(func(u *User, devid string) bool {
		return u.userID > 0 && !canUserAccessDevice(ctx, u.userID, devid)
	})
}
