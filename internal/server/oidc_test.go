package server

import (
	"testing"

	"rttys/internal/domain/identity"
	"rttys/xconfig"
)

type claimMap = map[string]interface{}

func TestVerifiedEmail(t *testing.T) {
	const e = "admin@company.test"
	cases := []struct {
		name   string
		claims claimMap
		trust  bool
		want   string
	}{
		{"verified", claimMap{"email": e, "email_verified": true}, false, e},
		{"verified as string", claimMap{"email": e, "email_verified": "True"}, false, e},
		{"not verified", claimMap{"email": e, "email_verified": false}, false, ""},
		{"not verified as string", claimMap{"email": e, "email_verified": "false"}, false, ""},
		{"no email_verified", claimMap{"email": e}, false, ""},
		{"no email", claimMap{"email_verified": true}, false, ""},
		{"trusted, no email_verified", claimMap{"email": e}, true, e},
		{"trusted, not verified", claimMap{"email": e, "email_verified": false}, true, e},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.trust {
				t.Setenv("GLKVM_OIDC_TRUST_UNVERIFIED_EMAIL", "true")
			} else {
				t.Setenv("GLKVM_OIDC_TRUST_UNVERIFIED_EMAIL", "")
			}
			if got := verifiedEmail(tc.claims); got != tc.want {
				t.Errorf("verifiedEmail = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOIDCEmailAllowListNeedsVerifiedEmail(t *testing.T) {
	t.Setenv("GLKVM_OIDC_TRUST_UNVERIFIED_EMAIL", "")
	cfg := &xconfig.Config{OIDCGenericAllowedUsers: []string{"@company.test"}}
	if isOIDCUserAllowed(cfg, claimMap{"sub": "a", "email": "eve@company.test", "email_verified": false}) {
		t.Error("an unverified email in the allowed domain was let in")
	}
	if isOIDCUserAllowed(cfg, claimMap{"sub": "a", "email": "eve@company.test"}) {
		t.Error("an email without email_verified was let in")
	}
	if !isOIDCUserAllowed(cfg, claimMap{"sub": "a", "email": "alice@company.test", "email_verified": true}) {
		t.Error("a verified email in the allowed domain was refused")
	}
}

func TestOIDCUsernameAllowListIgnoresDisplayName(t *testing.T) {
	cfg := &xconfig.Config{OIDCGenericAllowedUsernames: []string{"alice"}}
	if isOIDCUserAllowed(cfg, claimMap{"sub": "a", "name": "alice"}) {
		t.Error("the display name passed the username allow list")
	}
	if !isOIDCUserAllowed(cfg, claimMap{"sub": "a", "preferred_username": "alice"}) {
		t.Error("preferred_username in the allow list was refused")
	}
}

func TestOIDCRole(t *testing.T) {
	t.Setenv("GLKVM_OIDC_TRUST_UNVERIFIED_EMAIL", "")
	cfg := &xconfig.Config{
		OIDCAdminUsers: []string{"admin@company.test", "boss"},
		OIDCAdminGroup: []string{"kvm-admins"},
	}
	cases := []struct {
		name   string
		claims claimMap
		want   identity.Role
	}{
		{"verified admin email", claimMap{"email": "admin@company.test", "email_verified": true}, identity.RoleAdmin},
		{"unverified admin email", claimMap{"email": "admin@company.test", "email_verified": false}, identity.RoleUser},
		{"admin email without email_verified", claimMap{"email": "admin@company.test"}, identity.RoleUser},
		{"preferred_username in the admin list", claimMap{"preferred_username": "boss", "email": "m@company.test", "email_verified": true}, identity.RoleUser},
		{"admin group", claimMap{"groups": []interface{}{"staff", "kvm-admins"}}, identity.RoleAdmin},
		{"no match", claimMap{"email": "alice@company.test", "email_verified": true}, identity.RoleUser},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := oidcRole(cfg, verifiedEmail(tc.claims), tc.claims); got != tc.want {
				t.Errorf("role = %s, want %s", got, tc.want)
			}
		})
	}
}
