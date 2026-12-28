/*
 * @Author: CU-Jon
 * @Date: 2025-09-26 13:28:12 EDT
 * @LastEditors: CU-Jon
 * @LastEditTime: 2025-09-26 14:02:57 EDT
 * @FilePath: \glkvm-cloud\ldap.go
 * @Description: LDAP认证模块 (LDAP authentication module)
 */

package ldap

import (
    "crypto/tls"
    "fmt"
    "os"
    "rttys/xconfig"
    "strings"
    "time"

    "github.com/go-ldap/ldap/v3"
    "github.com/rs/zerolog/log"
)

// skipVerifyFromEnv reports whether the operator has explicitly accepted a
// self-signed LDAP certificate by setting GLKVM_LDAP_INSECURE_SKIP_VERIFY.
func skipVerifyFromEnv() bool {
    switch strings.ToLower(strings.TrimSpace(os.Getenv("GLKVM_LDAP_INSECURE_SKIP_VERIFY"))) {
    case "1", "true", "yes":
        return true
    }
    return false
}

// LDAP认证器结构体 (LDAP authenticator struct)
type LDAPAuthenticator struct {
    config *xconfig.Config
}

// 创建新的LDAP认证器 (Create new LDAP authenticator)
func NewLDAPAuthenticator(config *xconfig.Config) *LDAPAuthenticator {
    return &LDAPAuthenticator{config: config}
}

// 执行用户LDAP认证 (Perform LDAP authentication for a user)
// Returns (success, userDN, isAdmin, error). userDN is the distinguished name of the authenticated user.
func (l *LDAPAuthenticator) Authenticate(username, password string) (bool, string, bool, error) {
    if !l.config.LdapEnabled {
        return false, "", false, fmt.Errorf("LDAP authentication is disabled")
    }

    if username == "" || password == "" {
        return false, "", false, fmt.Errorf("username and password are required")
    }

    // 连接到LDAP服务器 (Connect to LDAP server)
    conn, err := l.connect()
    if err != nil {
        return false, "", false, fmt.Errorf("failed to connect to LDAP server: %v", err)
    }
    defer conn.Close()

    // 使用服务账户进行绑定和搜索 (Use service account for binding and searching)
    if l.config.LdapBindDN == "" || l.config.LdapBindPassword == "" {
        return false, "", false, fmt.Errorf("service account credentials are required for LDAP authentication - BindDN empty: %v, BindPassword empty: %v", l.config.LdapBindDN == "", l.config.LdapBindPassword == "")
    }

    err = conn.Bind(l.config.LdapBindDN, l.config.LdapBindPassword)
    if err != nil {
        return false, "", false, fmt.Errorf("service account bind failed: %v", err)
    } // 使用服务账户搜索用户 (Use service account to search for user)
    userDN, err := l.findUserDN(conn, username)
    if err != nil {
        return false, "", false, fmt.Errorf("user search failed: %v", err)
    }

    // 找到用户，现在用用户凭证验证密码 (Found user, now validate password with user credentials)
    err = conn.Bind(userDN, password)
    if err != nil {
        return false, "", false, fmt.Errorf("password validation failed: %v", err)
    }

    // 重新绑定为服务账户以进行授权检查 (Rebind as service account for authorization check)
    err = conn.Bind(l.config.LdapBindDN, l.config.LdapBindPassword)
    if err != nil {
        return false, "", false, fmt.Errorf("failed to rebind as service account for authorization: %v", err)
    }

    // 检查用户授权 (Check user authorization)
    authorized, err := l.checkAuthorization(conn, userDN, username)
    if err != nil {
        return false, "", false, fmt.Errorf("authorization check failed: %v", err)
    }

    if !authorized {
        return false, "", false, fmt.Errorf("user not authorized")
    }

    // 检查用户是否为管理员 (Check if user is admin by group or username)
    isAdmin := l.checkIsAdmin(conn, userDN, username)

    log.Info().
        Str("username", username).
        Str("userDN", userDN).
        Str("adminGroup", l.config.LdapAdminGroup).
        Str("adminUsers", l.config.LdapAdminUsers).
        Bool("isAdmin", isAdmin).
        Msg("LDAP authentication successful")

    return true, userDN, isAdmin, nil
}

// 建立到LDAP服务器的连接 (Establish connection to LDAP server)
func (l *LDAPAuthenticator) connect() (*ldap.Conn, error) {
    address := fmt.Sprintf("%s:%d", l.config.LdapServer, l.config.LdapPort)

    var conn *ldap.Conn
    var err error

    if l.config.LdapUseTLS {
        // TLS配置 (TLS configuration)
        tlsConfig := &tls.Config{
            ServerName: l.config.LdapServer,
            // 证书默认校验；仅有显式选择退出的部署才跳过 (certificates are
            // verified unless the operator opts out for a self-signed directory)
            InsecureSkipVerify: skipVerifyFromEnv(), //nolint:gosec // opt-in via GLKVM_LDAP_INSECURE_SKIP_VERIFY; default is verification
        }

        if l.config.LdapPort == 636 {
            // 使用LDAPS (直接TLS连接) (Use LDAPS - direct TLS connection)
            conn, err = ldap.DialTLS("tcp", address, tlsConfig)
        } else {
            // 使用StartTLS (先连接再升级到TLS) (Use StartTLS - connect first then upgrade to TLS)
            conn, err = ldap.Dial("tcp", address)
            if err == nil {
                err = conn.StartTLS(tlsConfig)
            }
        }
    } else {
        // 使用普通连接 (Use plain connection)
        conn, err = ldap.Dial("tcp", address)
    }

    if err != nil {
        return nil, err
    }

    // 设置超时时间 (Set timeout)
    conn.SetTimeout(10 * time.Second)

    return conn, nil
}

// splitGroupList splits a configured group list while preserving full DNs
// (which contain commas). Semicolons separate multiple DNs; a single valid DN
// is kept intact; otherwise entries are split on commas.
func splitGroupList(raw string) []string {
    raw = strings.TrimSpace(raw)
    if raw == "" {
        return nil
    }
    if strings.Contains(raw, ";") {
        parts := strings.Split(raw, ";")
        out := make([]string, 0, len(parts))
        for _, p := range parts {
            if p = strings.TrimSpace(p); p != "" {
                out = append(out, p)
            }
        }
        return out
    }
    if strings.Contains(raw, "=") {
        if _, err := ldap.ParseDN(raw); err == nil {
            return []string{raw}
        }
    }
    parts := strings.Split(raw, ",")
    out := make([]string, 0, len(parts))
    for _, p := range parts {
        if p = strings.TrimSpace(p); p != "" {
            out = append(out, p)
        }
    }
    return out
}

// equalDN reports whether two LDAP distinguished names are equivalent after
// RFC 4514 parsing and case-insensitive RDN normalization.
func equalDN(a, b string) bool {
    a = strings.TrimSpace(a)
    b = strings.TrimSpace(b)
    if a == "" || b == "" {
        return false
    }
    dnA, errA := ldap.ParseDN(a)
    dnB, errB := ldap.ParseDN(b)
    if errA != nil || errB != nil {
        return false
    }
    return dnA.EqualFold(dnB)
}

// dnMatchesLeafRDN reports whether rawDN parses as a valid DN whose leaf
// (first) RDN contains an attribute matching attrType=expectedValue
// (case-insensitive exact value match, never substring).
func dnMatchesLeafRDN(rawDN, attrType, expectedValue string) bool {
    rawDN = strings.TrimSpace(rawDN)
    expectedValue = strings.TrimSpace(expectedValue)
    if rawDN == "" || expectedValue == "" {
        return false
    }
    dn, err := ldap.ParseDN(rawDN)
    if err != nil || len(dn.RDNs) == 0 {
        return false
    }
    for _, attr := range dn.RDNs[0].Attributes {
        if strings.EqualFold(attr.Type, attrType) && strings.EqualFold(attr.Value, expectedValue) {
            return true
        }
    }
    return false
}

// memberOfMatchesGroup checks whether a memberOf DN matches groupName.
// If groupName is itself a DN (e.g. "cn=admins,ou=groups,dc=example,dc=com"),
// it compares full normalized DNs; otherwise it requires an exact leaf cn RDN match.
func memberOfMatchesGroup(memberOfDN, groupName string) bool {
    groupName = strings.TrimSpace(groupName)
    if groupName == "" {
        return false
    }
    if strings.Contains(groupName, "=") {
        return equalDN(memberOfDN, groupName)
    }
    return dnMatchesLeafRDN(memberOfDN, "cn", groupName)
}

// buildUserFilter formats the configured user search filter with an escaped username.
// It supports both %s and %[1]s (including multiple occurrences) and rejects
// misconfigured filters that omit a username placeholder.
func (l *LDAPAuthenticator) buildUserFilter(username string) (string, error) {
    escaped := ldap.EscapeFilter(username)
    tpl := strings.TrimSpace(l.config.LdapUserFilter)
    if tpl == "" {
        return fmt.Sprintf("(uid=%s)", escaped), nil
    }
    if !strings.Contains(tpl, "%s") && !strings.Contains(tpl, "%[1]s") {
        return "", fmt.Errorf("invalid LDAP_USER_FILTER: missing %%s placeholder")
    }
    f := strings.ReplaceAll(tpl, "%[1]s", escaped)
    f = strings.ReplaceAll(f, "%s", escaped)
    return f, nil
}

// 基于用户名搜索用户DN (Search for user DN based on username)
func (l *LDAPAuthenticator) findUserDN(conn *ldap.Conn, username string) (string, error) {
    // 准备搜索过滤器 (Prepare search filter)
    filter, err := l.buildUserFilter(username)
    if err != nil {
        return "", err
    }

    // 执行搜索 (Perform search)
    searchRequest := ldap.NewSearchRequest(
        l.config.LdapBaseDN,
        ldap.ScopeWholeSubtree,
        ldap.NeverDerefAliases,
        0, // 无大小限制 (No size limit)
        0, // 无时间限制 (No time limit)
        false,
        filter,
        []string{"dn"},
        nil,
    )

    sr, err := conn.Search(searchRequest)
    if err != nil {
        return "", err
    }

    if len(sr.Entries) == 0 {
        return "", fmt.Errorf("user not found")
    }

    if len(sr.Entries) > 1 {
        return "", fmt.Errorf("multiple users found")
    }

    return sr.Entries[0].DN, nil
}

// 基于组或用户列表检查用户是否授权 (Check if user is authorized based on groups or users list)
func (l *LDAPAuthenticator) checkAuthorization(conn *ldap.Conn, userDN, username string) (bool, error) {
    // 如果没有配置限制，则允许所有已认证用户 (If no restrictions are configured, allow all authenticated users)
    if l.config.LdapAllowedGroups == "" && l.config.LdapAllowedUsers == "" {
        return true, nil
    }

    // 检查允许的用户列表 (Check allowed users list)
    if l.config.LdapAllowedUsers != "" {
        allowedUsers := strings.Split(strings.TrimSpace(l.config.LdapAllowedUsers), ",")
        for _, allowedUser := range allowedUsers {
            if strings.TrimSpace(allowedUser) == username {
                return true, nil
            }
        }
    }

    // 检查允许的组 (Check allowed groups)
    if l.config.LdapAllowedGroups != "" {
        return l.checkGroupMembership(conn, userDN, username)
    }

    return false, nil
}

// 检查用户是否属于任何允许的组 (Check if user belongs to any of the allowed groups)
func (l *LDAPAuthenticator) checkGroupMembership(conn *ldap.Conn, userDN, username string) (bool, error) {
    allowedGroups := splitGroupList(l.config.LdapAllowedGroups)

    for _, group := range allowedGroups {
        group = strings.TrimSpace(group)
        if group == "" {
            continue
        }

        // 搜索组成员关系 - 尝试不同的常见LDAP组结构 (Search for group membership - try different common LDAP group structures)
        isMember, err := l.isGroupMember(conn, userDN, username, group)
        if err != nil {
            log.Warn().Msgf("Error checking group membership for %s in %s: %v", username, group, err)
            continue
        }

        if isMember {
            return true, nil
        }
    }

    return false, nil
}

// 检查用户是否是指定组的成员 (Check if user is a member of the specified group)
func (l *LDAPAuthenticator) isGroupMember(conn *ldap.Conn, userDN, username, groupName string) (bool, error) {
    // 首先查找用户的实际DN，因为我们可能使用了UPN格式进行认证 (First find the user's actual DN, as we may have used UPN format for authentication)
    actualUserDN, err := l.findActualUserDN(conn, username)
    if err != nil {
        actualUserDN = userDN // 回退到原始DN (Fallback to original DN)
    }

    // 尝试不同的常见组搜索模式 (Try different common group search patterns)

    // 模式1：搜索组并检查成员属性 (Pattern 1: Search for group and check member attributes)
    searchBase := l.config.LdapBaseDN
    searchScope := ldap.ScopeWholeSubtree
    groupFilter := fmt.Sprintf("(cn=%s)", ldap.EscapeFilter(groupName))
    isGroupDN := strings.Contains(groupName, "=")
    if isGroupDN {
        searchBase = groupName
        searchScope = ldap.ScopeBaseObject
        groupFilter = "(objectClass=*)"
    }

    groupSearchRequest := ldap.NewSearchRequest(
        searchBase,
        searchScope,
        ldap.NeverDerefAliases,
        0, 0, false,
        groupFilter,
        []string{"member", "memberUid", "uniqueMember"},
        nil,
    )

    sr, err := conn.Search(groupSearchRequest)
    if err != nil {
        log.Warn().Msgf("Group search failed: %v", err)
    } else {
        for _, entry := range sr.Entries {
            if isGroupDN && !equalDN(entry.DN, groupName) {
                continue
            }
            members := entry.GetAttributeValues("member")
            memberUids := entry.GetAttributeValues("memberUid")
            uniqueMembers := entry.GetAttributeValues("uniqueMember")

            // 检查member属性（规范化完整DN精确匹配） (Check member attribute - exact normalized DN)
            for _, member := range members {
                if equalDN(member, userDN) || equalDN(member, actualUserDN) {
                    return true, nil
                }
            }

            // 检查memberUid属性（仅用户名精确匹配） (Check memberUid attribute - exact username)
            for _, memberUid := range memberUids {
                if memberUid == username {
                    return true, nil
                }
            }

            // 检查uniqueMember属性（规范化完整DN精确匹配） (Check uniqueMember attribute - exact normalized DN)
            for _, uniqueMember := range uniqueMembers {
                if equalDN(uniqueMember, userDN) || equalDN(uniqueMember, actualUserDN) {
                    return true, nil
                }
            }
        }
    }

    // 模式2：通过用户名搜索用户并检查memberOf属性 (Pattern 2: Search for user by username and check memberOf attribute)
    userFilter, err := l.buildUserFilter(username)
    if err != nil {
        return false, err
    }

    userSearchRequest := ldap.NewSearchRequest(
        l.config.LdapBaseDN,
        ldap.ScopeWholeSubtree,
        ldap.NeverDerefAliases,
        0, 0, false,
        userFilter,
        []string{"memberOf", "distinguishedName"},
        nil,
    )

    sr, err = conn.Search(userSearchRequest)
    if err != nil {
        log.Warn().Msgf("User search for memberOf failed: %v", err)
    } else {
        for _, entry := range sr.Entries {
            memberOfValues := entry.GetAttributeValues("memberOf")

            for _, memberOf := range memberOfValues {
                if memberOfMatchesGroup(memberOf, groupName) {
                    return true, nil
                }
            }
        }
    }

    return false, nil
}

// 查找用户的实际DN (Find the user's actual DN)
func (l *LDAPAuthenticator) findActualUserDN(conn *ldap.Conn, username string) (string, error) {
    // 使用配置的用户过滤器搜索用户 (Search for user using configured user filter)
    userFilter, err := l.buildUserFilter(username)
    if err != nil {
        return "", err
    }

    userSearchRequest := ldap.NewSearchRequest(
        l.config.LdapBaseDN,
        ldap.ScopeWholeSubtree,
        ldap.NeverDerefAliases,
        0, 0, false,
        userFilter,
        []string{"distinguishedName"},
        nil,
    )

    sr, err := conn.Search(userSearchRequest)
    if err != nil {
        return "", err
    }

    if len(sr.Entries) == 0 {
        return "", fmt.Errorf("user not found")
    }

    if len(sr.Entries) > 1 {
        return "", fmt.Errorf("multiple users found")
    }

    return sr.Entries[0].DN, nil
}

// checkIsAdmin checks whether the authenticated user should be assigned the admin role,
// by matching against LdapAdminUsers (username list) OR LdapAdminGroup (group membership).
func (l *LDAPAuthenticator) checkIsAdmin(conn *ldap.Conn, userDN, username string) bool {
    // 1) Check admin users list
    adminUsers := strings.TrimSpace(l.config.LdapAdminUsers)
    if adminUsers != "" {
        users := strings.Split(adminUsers, ",")
        for _, u := range users {
            if strings.TrimSpace(u) == username {
                return true
            }
        }
    }

    // 2) Check admin group membership
    adminGroups := strings.TrimSpace(l.config.LdapAdminGroup)
    if adminGroups != "" {
        groups := splitGroupList(adminGroups)
        for _, group := range groups {
            group = strings.TrimSpace(group)
            if group == "" {
                continue
            }
            isMember, err := l.isGroupMember(conn, userDN, username, group)
            if err != nil {
                log.Warn().Msgf("Error checking admin group membership for %s in %s: %v", username, group, err)
                continue
            }
            if isMember {
                return true
            }
        }
    }

    return false
}

// 执行用户认证，支持LDAP和传统密码认证 (Perform user authentication with LDAP and legacy password support)
func AuthenticateUser(cfg *xconfig.Config, username, password, authMethod string) bool {
    success, _, _, _ := AuthenticateUserWithError(cfg, username, password, authMethod)
    return success
}

// AuthenticateUserWithError performs authentication and returns (success, errorType, userDN, isAdmin).
// userDN and isAdmin are only populated for successful LDAP authentication.
func AuthenticateUserWithError(cfg *xconfig.Config, username, password, authMethod string) (bool, string, string, bool) {
    // 处理LDAP认证 (Handle LDAP authentication)
    if cfg.LdapEnabled && authMethod == "ldap" && username != "" {
        ldapAuth := NewLDAPAuthenticator(cfg)
        success, userDN, isAdmin, err := ldapAuth.Authenticate(username, password)
        if err != nil {
            log.Error().Msgf("LDAP authentication error: %v", err)
            // 检查错误类型以区分认证和授权错误 (Check error type to distinguish between authentication and authorization errors)
            if strings.Contains(err.Error(), "user not authorized") {
                return false, "authorization", "", false
            }
            return false, "authentication", "", false
        }
        return success, "", userDN, isAdmin
    }

    if authMethod == "legacy" || authMethod == "" {
        if cfg.Password == password {
            return true, "", "", false
        }
        return false, "authentication", "", false
    }

    return false, "authentication", "", false
}
