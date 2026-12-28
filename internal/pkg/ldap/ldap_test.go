package ldap

import (
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	ber "github.com/go-asn1-ber/asn1-ber"
	"rttys/xconfig"
)

func TestDNHelpers(t *testing.T) {
	if !equalDN("CN=Alice, OU=People, DC=Example, DC=COM", "cn=alice,ou=people,dc=example,dc=com") {
		t.Error("equalDN should normalize case and spacing")
	}
	if equalDN("cn=adm,ou=people,dc=example,dc=com", "cn=administrator,ou=people,dc=example,dc=com") {
		t.Error("equalDN matched prefix DN")
	}

	cases := []struct {
		memberOf, group string
		want            bool
	}{
		{"cn=admin,ou=groups,dc=example,dc=com", "admin", true},
		{"CN=Admin,OU=Groups,DC=example,DC=com", "admin", true},
		{"cn=administrators,ou=groups,dc=example,dc=com", "admin", false},
		{"cn=admin-readonly,ou=groups,dc=example,dc=com", "admin", false},
		{"cn=users,ou=admin,dc=example,dc=com", "admin", false},
		{"cn=kvm-admins,ou=groups,dc=example,dc=com", "cn=kvm-admins,ou=groups,dc=example,dc=com", true},
		{"cn=kvm-admins,ou=other,dc=example,dc=com", "cn=kvm-admins,ou=groups,dc=example,dc=com", false},
		{"not-a-valid-dn", "admin", false},
	}
	for _, tc := range cases {
		if got := memberOfMatchesGroup(tc.memberOf, tc.group); got != tc.want {
			t.Errorf("memberOfMatchesGroup(%q, %q) = %v, want %v", tc.memberOf, tc.group, got, tc.want)
		}
	}
}

type mockLDAPEntry struct {
	dn    string
	attrs map[string][]string
}

func startMockLDAP(t *testing.T, entries []mockLDAPEntry) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleMockLDAPConn(conn, entries)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func handleMockLDAPConn(conn net.Conn, entries []mockLDAPEntry) {
	defer conn.Close()
	for {
		pkt, err := ber.ReadPacket(conn)
		if err != nil {
			if err != io.EOF {
				return
			}
			return
		}
		if len(pkt.Children) < 2 {
			return
		}
		msgID := pkt.Children[0].Value.(int64)
		op := pkt.Children[1]
		switch op.Tag {
		case 0: // BindRequest
			sendLDAPResp(conn, msgID, 1, 0)
		case 3: // SearchRequest
			baseDN := string(op.Children[0].ByteValue)
			scope := op.Children[1].Value.(int64)
			filterStr := extractMockFilter(op.Children[6])
			for _, e := range entries {
				if scope == 0 {
					if strings.EqualFold(e.dn, baseDN) {
						sendLDAPEntry(conn, msgID, e)
					}
					continue
				}
				if matchMockEntry(e, filterStr) {
					sendLDAPEntry(conn, msgID, e)
				}
			}
			sendLDAPResp(conn, msgID, 5, 0)
		case 2: // UnbindRequest
			return
		}
	}
}

func extractMockFilter(p *ber.Packet) string {
	if p.Tag == 3 && len(p.Children) == 2 {
		return fmt.Sprintf("(%s=%s)", strings.ToLower(string(p.Children[0].ByteValue)), strings.ToLower(string(p.Children[1].ByteValue)))
	}
	return ""
}

func matchMockEntry(e mockLDAPEntry, f string) bool {
	if !strings.HasPrefix(f, "(") || !strings.HasSuffix(f, ")") {
		return false
	}
	k, v, ok := strings.Cut(f[1:len(f)-1], "=")
	if !ok {
		return false
	}
	for ak, vals := range e.attrs {
		if strings.EqualFold(ak, k) {
			for _, av := range vals {
				if strings.EqualFold(av, v) {
					return true
				}
			}
		}
	}
	return false
}

func sendLDAPResp(conn net.Conn, msgID, appTag, code int64) {
	env := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "LDAPMessage")
	env.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, msgID, "msgID"))
	resp := ber.Encode(ber.ClassApplication, ber.TypeConstructed, ber.Tag(appTag), nil, "Resp")
	resp.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, code, "resultCode"))
	resp.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "matchedDN"))
	resp.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "diagnosticMessage"))
	env.AppendChild(resp)
	_, _ = conn.Write(env.Bytes())
}

func sendLDAPEntry(conn net.Conn, msgID int64, e mockLDAPEntry) {
	env := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "LDAPMessage")
	env.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, msgID, "msgID"))
	entry := ber.Encode(ber.ClassApplication, ber.TypeConstructed, 4, nil, "SearchResultEntry")
	entry.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, e.dn, "objectName"))
	attrs := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "attributes")
	for k, vals := range e.attrs {
		pa := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "PartialAttribute")
		pa.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, k, "type"))
		vs := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "vals")
		for _, v := range vals {
			vs.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, v, "val"))
		}
		pa.AppendChild(vs)
		attrs.AppendChild(pa)
	}
	entry.AppendChild(attrs)
	env.AppendChild(entry)
	_, _ = conn.Write(env.Bytes())
}

func TestLDAPGroupMembershipExactMatching(t *testing.T) {
	entries := []mockLDAPEntry{
		{
			dn:    "cn=administrator,ou=people,dc=example,dc=com",
			attrs: map[string][]string{"uid": {"administrator"}, "cn": {"administrator"}},
		},
		{
			dn: "cn=kvm-admins,ou=groups,dc=example,dc=com",
			attrs: map[string][]string{
				"cn":     {"kvm-admins"},
				"member": {"CN=Administrator, OU=People, DC=Example, DC=Com"},
			},
		},
		{
			dn:    "cn=adm,ou=people,dc=example,dc=com",
			attrs: map[string][]string{"uid": {"adm"}, "cn": {"adm"}},
		},
		{
			dn: "cn=alice,ou=people,dc=example,dc=com",
			attrs: map[string][]string{
				"uid":      {"alice"},
				"cn":       {"alice"},
				"memberOf": {"cn=admin-readonly,ou=groups,dc=example,dc=com", "cn=administrators,ou=groups,dc=example,dc=com"},
			},
		},
		{
			dn: "cn=bob,ou=people,dc=example,dc=com",
			attrs: map[string][]string{
				"uid":      {"bob"},
				"cn":       {"bob"},
				"memberOf": {"CN=Admin,OU=Groups,DC=example,DC=com"},
			},
		},
	}

	host, port := startMockLDAP(t, entries)
	baseCfg := func(allowed, adminGroup string) *xconfig.Config {
		return &xconfig.Config{
			LdapEnabled:       true,
			LdapServer:        host,
			LdapPort:          port,
			LdapBindDN:        "cn=svc,dc=example,dc=com",
			LdapBindPassword:  "svcpass",
			LdapBaseDN:        "dc=example,dc=com",
			LdapUserFilter:    "(uid=%s)",
			LdapAllowedGroups: allowed,
			LdapAdminGroup:    adminGroup,
		}
	}

	if ok, _, isAdmin, err := NewLDAPAuthenticator(baseCfg("kvm-admins", "kvm-admins")).Authenticate("adm", "pw"); ok || isAdmin || err == nil {
		t.Errorf("adm in kvm-admins: ok=%v isAdmin=%v err=%v, want rejected", ok, isAdmin, err)
	}
	if ok, _, isAdmin, err := NewLDAPAuthenticator(baseCfg("", "kvm-admins")).Authenticate("adm", "pw"); !ok || isAdmin || err != nil {
		t.Errorf("adm with no allowed group: ok=%v isAdmin=%v err=%v, want ok=true isAdmin=false", ok, isAdmin, err)
	}
	if ok, _, isAdmin, err := NewLDAPAuthenticator(baseCfg("kvm-admins", "kvm-admins")).Authenticate("administrator", "pw"); !ok || !isAdmin || err != nil {
		t.Errorf("administrator in kvm-admins: ok=%v isAdmin=%v err=%v, want ok=true isAdmin=true", ok, isAdmin, err)
	}
	if ok, _, isAdmin, err := NewLDAPAuthenticator(baseCfg("admin", "admin")).Authenticate("alice", "pw"); ok || isAdmin || err == nil {
		t.Errorf("alice in admin: ok=%v isAdmin=%v err=%v, want rejected", ok, isAdmin, err)
	}
	if ok, _, isAdmin, err := NewLDAPAuthenticator(baseCfg("", "admin")).Authenticate("alice", "pw"); !ok || isAdmin || err != nil {
		t.Errorf("alice with no allowed group: ok=%v isAdmin=%v err=%v, want ok=true isAdmin=false", ok, isAdmin, err)
	}
	if ok, _, isAdmin, err := NewLDAPAuthenticator(baseCfg("admin", "admin")).Authenticate("bob", "pw"); !ok || !isAdmin || err != nil {
		t.Errorf("bob in admin: ok=%v isAdmin=%v err=%v, want ok=true isAdmin=true", ok, isAdmin, err)
	}
	if ok, _, isAdmin, err := NewLDAPAuthenticator(baseCfg("", "cn=admin,ou=groups,dc=example,dc=com")).Authenticate("bob", "pw"); !ok || !isAdmin || err != nil {
		t.Errorf("bob in full DN admin: ok=%v isAdmin=%v err=%v, want ok=true isAdmin=true", ok, isAdmin, err)
	}
	if got, err := NewLDAPAuthenticator(baseCfg("", "")).buildUserFilter("admin)(|(uid=*"); err != nil || strings.Contains(got, ")(|(") {
		t.Errorf("buildUserFilter did not escape metacharacters: got=%q err=%v", got, err)
	}
	multiCfg := baseCfg("", "")
	multiCfg.LdapUserFilter = "(&(objectClass=person)(|(uid=%s)(mail=%s)))"
	if got, err := NewLDAPAuthenticator(multiCfg).buildUserFilter("alice"); err != nil || got != "(&(objectClass=person)(|(uid=alice)(mail=alice)))" {
		t.Errorf("multi-placeholder buildUserFilter = %q err=%v", got, err)
	}
	indexedCfg := baseCfg("", "")
	indexedCfg.LdapUserFilter = "(&(objectClass=person)(|(uid=%[1]s)(mail=%[1]s)))"
	if got, err := NewLDAPAuthenticator(indexedCfg).buildUserFilter("alice"); err != nil || got != "(&(objectClass=person)(|(uid=alice)(mail=alice)))" {
		t.Errorf("indexed-placeholder buildUserFilter = %q err=%v", got, err)
	}
	noPlaceCfg := baseCfg("", "")
	noPlaceCfg.LdapUserFilter = "(uid=fixed)"
	if got, err := NewLDAPAuthenticator(noPlaceCfg).buildUserFilter("alice"); err == nil {
		t.Errorf("missing-placeholder buildUserFilter succeeded with %q, want error", got)
	}
}
