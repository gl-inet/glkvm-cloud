package http

import (
    "rttys/internal/domain/device"
    "rttys/internal/domain/devicelog"
    "rttys/internal/domain/notification"
    "rttys/internal/domain/permission"
    "rttys/internal/domain/user"
    "rttys/internal/http/dto"
    "rttys/internal/http/handler"
    "rttys/internal/http/middleware"
    "rttys/internal/legacyscript"
    "rttys/internal/store/memory"
    "rttys/internal/store/sqlite"
    "rttys/xconfig"

    "github.com/gin-gonic/gin"
)

type Deps struct {
    UserSvc           *user.Service
    PermSvc           *permission.Service
    DevSvc            *device.Service
    GroupRepo         *sqlite.GroupRepo
    SessionStore      *memory.SessionStore
    RelationsRepo     *sqlite.RelationsRepo
    TrustedDeviceRepo *sqlite.TrustedDeviceRepo
    DeviceLogSvc      *devicelog.Service
    NotificationSvc   *notification.Service
    AccessRepo        *sqlite.AccessRepo
    // DisconnectDevice drops a device's live connection and its sessions.
    DisconnectDevice func(devid string)
    // Remote session revocation callbacks for web proxy and terminal sessions.
    RevokeLoginSession    func(loginSID string)
    RevokeUserSessions    func(userID int64)
    ReconcileUserSessions func(userID int64)
    ReconcileAllSessions  func()
    // LegacyScript renders the add device script for KVMs on firmware below
    // V1.11.0; used while legacy token access is on.
    LegacyScript func(reqHost string) (legacyscript.Script, error)
    Cfg               *xconfig.Config
    CloudVersion      string
}

func RegisterAPIRoutes(r *gin.Engine, d Deps) {
    cfg := d.Cfg
    if cfg == nil {
        cfg = xconfig.Must()
    }

    authH := handler.NewAuthHandler(d.UserSvc, d.SessionStore, d.TrustedDeviceRepo, d.RevokeLoginSession)
    meH := handler.NewMeHandler()
    devH := handler.NewDeviceHandler(d.DevSvc, d.GroupRepo, d.RelationsRepo, d.AccessRepo, d.DeviceLogSvc, d.DisconnectDevice, d.ReconcileAllSessions)
    dgH := handler.NewDeviceGroupHandler(d.GroupRepo, d.RelationsRepo, d.ReconcileAllSessions)
    ugH := handler.NewUserGroupHandler(d.GroupRepo, d.ReconcileAllSessions)
    relH := handler.NewRelationsHandler(d.RelationsRepo, d.ReconcileUserSessions, d.ReconcileAllSessions)

    userH := handler.NewUserHandler(d.UserSvc, d.GroupRepo, d.RelationsRepo, d.SessionStore, d.RevokeUserSessions, d.ReconcileUserSessions)
    personalH := handler.NewPersonalHandler(d.UserSvc, d.TrustedDeviceRepo, "GLKVM Cloud")
    devLogH := handler.NewDeviceLogHandler(d.DeviceLogSvc)
    notifH := handler.NewNotificationHandler(d.NotificationSvc)
    accessH := handler.NewAccessHandler(d.AccessRepo, cfg, d.LegacyScript)

    // public
    r.GET("/auth-config", func(c *gin.Context) {
        traceID := middleware.GetTraceID(c)
        data := authConfigResp{
            LdapEnabled:     cfg.LdapEnabled,
            LegacyPassword:  cfg.Password != "",
            OidcEnabled:     cfg.OIDCEnabled,
            OidcPrimary:     cfg.OIDCEnabled && cfg.OIDCPrimaryLogin,
            KVMCloudVersion: d.CloudVersion,
        }

        dto.Write(c, dto.Ok(traceID, data))
    })

    // public
    r.POST("/api/login", middleware.LoginCSRF(), authH.Login)

    // authed group
    api := r.Group("/api")
    api.Use(middleware.Auth(d.SessionStore, d.UserSvc, d.PermSvc))
    api.Use(middleware.CSRF())

    // auth
    api.POST("/logout", middleware.Require(permission.AuthWrite), authH.Logout)

    // me
    api.GET("/me", middleware.Require(permission.MeRead), meH.GetMe)

    // personal center
    api.GET("/me/profile", middleware.Require(permission.MeRead), personalH.GetProfile)
    api.PUT("/me/profile", middleware.Require(permission.MeRead), personalH.UpdateProfile)
    api.POST("/me/2fa/setup", middleware.Require(permission.MeRead), personalH.Setup2fa)
    api.POST("/me/2fa/enable", middleware.Require(permission.MeRead), personalH.Enable2fa)
    api.POST("/me/2fa/disable", middleware.Require(permission.MeRead), personalH.Disable2fa)
    api.GET("/me/2fa/trusted-devices", middleware.Require(permission.MeRead), personalH.ListTrustedDevices)
    api.DELETE("/me/2fa/trusted-devices/:id", middleware.Require(permission.MeRead), personalH.RevokeTrustedDevice)

    // device scope list
    api.GET("/devices", middleware.Require(permission.DeviceRead), devH.ListDevices)
    api.POST("/devices/move-to-device-group", middleware.Require(permission.DeviceGroupWrite), devH.MoveToDeviceGroup)
    api.PUT("/devices/:id", middleware.Require(permission.DeviceWrite), devH.UpdateDevice)
    api.DELETE("/devices/:id", middleware.Require(permission.DeviceWrite), devH.DeleteDevice)

    // registration codes for devices joining over mTLS (admin)
    api.GET("/device-access", middleware.Require(permission.DeviceWrite), accessH.DeviceAccess)
    api.GET("/registration-codes", middleware.Require(permission.DeviceWrite), accessH.ListCodes)
    api.POST("/registration-codes", middleware.Require(permission.DeviceWrite), accessH.CreateCodes)
    api.DELETE("/registration-codes/:id", middleware.Require(permission.DeviceWrite), accessH.RevokeCode)
    // script adding KVMs on firmware below V1.11.0 (admin: it holds the device token)
    api.GET("/script-info", middleware.Require(permission.DeviceWrite), accessH.LegacyScript)

    // --- users ---
    api.GET("/users", middleware.Require(permission.UserRead), userH.ListUsers)
    api.POST("/users", middleware.Require(permission.UserWrite), userH.CreateUser)
    api.PUT("/users/:id", middleware.Require(permission.UserWrite), userH.UpdateUser)
    api.DELETE("/users/:id", middleware.Require(permission.UserWrite), userH.DeleteUser)

    // user groups
    api.GET("/user-groups", middleware.Require(permission.UserGroupRead), ugH.ListUserGroups)
    api.GET("/user-groups/options", middleware.Require(permission.UserGroupRead), ugH.ListOptions)
    api.POST("/user-groups", middleware.Require(permission.UserGroupWrite), ugH.Create)
    api.PUT("/user-groups/:id", middleware.Require(permission.UserGroupWrite), ugH.Update)
    api.DELETE("/user-groups/:id", middleware.Require(permission.UserGroupWrite), ugH.Delete)

    // device groups list
    api.GET("/device-groups", middleware.Require(permission.DeviceGroupRead), dgH.ListDeviceGroups)
    api.GET("/device-groups/options", middleware.Require(permission.DeviceGroupRead), dgH.ListOptions)
    api.POST("/device-groups", middleware.Require(permission.DeviceGroupWrite), dgH.Create)
    api.PUT("/device-groups/:id", middleware.Require(permission.DeviceGroupWrite), dgH.Update)
    api.DELETE("/device-groups/:id", middleware.Require(permission.DeviceGroupWrite), dgH.Delete)
    api.POST("/device-groups/:id/devices", middleware.Require(permission.DeviceGroupWrite), dgH.AddDevices)
    api.DELETE("/device-groups/:id/devices", middleware.Require(permission.DeviceGroupWrite), dgH.RemoveDevices)

    // device event logs (admin only)
    api.GET("/device-event-logs", middleware.Require(permission.DeviceLogRead), devLogH.List)

    // notification settings (admin only)
    notifGroup := api.Group("/notification")
    notifGroup.GET("/smtp", middleware.Require(permission.NotificationRead), notifH.GetSMTPConfig)
    notifGroup.PUT("/smtp", middleware.Require(permission.NotificationWrite), notifH.SaveSMTPConfig)
    notifGroup.POST("/smtp/test", middleware.Require(permission.NotificationWrite), notifH.TestSMTP)
    notifGroup.GET("/rules", middleware.Require(permission.NotificationRead), notifH.GetNotifyRules)
    notifGroup.PUT("/rules", middleware.Require(permission.NotificationWrite), notifH.SaveNotifyRules)
    notifGroup.GET("/recipients", middleware.Require(permission.NotificationRead), notifH.ListRecipients)
    notifGroup.POST("/recipients", middleware.Require(permission.NotificationWrite), notifH.AddRecipient)
    notifGroup.DELETE("/recipients/:id", middleware.Require(permission.NotificationWrite), notifH.RemoveRecipient)

    // Relations (cover / set)
    api.PUT("/users/:id/user-groups", middleware.Require(permission.UserWrite), relH.SetUserGroups)
    api.PUT("/user-groups/:id/device-groups", middleware.Require(permission.UserGroupWrite), relH.SetUserGroupDeviceGroups)
    api.PUT("/device-groups/:id/devices", middleware.Require(permission.DeviceGroupWrite), relH.SetDeviceGroupDevices)
}

type authConfigResp struct {
    LdapEnabled     bool   `json:"ldapEnabled"`
    LegacyPassword  bool   `json:"legacyPassword"`
    OidcEnabled     bool   `json:"oidcEnabled"`
    OidcPrimary     bool   `json:"oidcPrimary"`
    KVMCloudVersion string `json:"kvmCloudVersion"`
}
