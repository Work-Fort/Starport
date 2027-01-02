// SPDX-License-Identifier: Apache-2.0

package domain

import "testing"

func TestTokenPrincipals(t *testing.T) {
	for _, c := range []struct {
		namespace, sub string
		want           Principal // empty: refused
	}{
		{"", "x", "user:x"}, {"", "tester:x", "user:tester:x"}, {"tester", "x", "oidc:tester:x"}, {"tester", "a:x", "oidc:tester:a:x"},
		{"", "", ""}, {"tester", "", ""}, {"Tester", "x", ""}, {"tester:a", "x", ""}, {"*", "x", ""}, {"tester\n", "x", ""},
	} {
		if got, err := TokenPrincipal(c.namespace, c.sub); got != c.want || (err == nil) != (c.want != "") || (err == nil && !got.grantable()) {
			t.Errorf("%q, %q: got %q, %v", c.namespace, c.sub, got, err)
		}
	}
}

func TestPrincipalsOfGrants(t *testing.T) {
	for who, ok := range map[Principal]bool{
		"user:4f1c": true, "user:Some.One@x": true, "mtls:builder": true, "mtls:build-2": true,
		"": false, "mtls:": false, "mtls:Builder": false, "mtls:a.b": false, "mtls:*": false, "mtls:a b": false,
		"user:tester:x": true, "user:mtls:builder": true, "oidc:tester:x": true, "oidc:tester:a:b c/D": true, "oidc:2-a-:x": true,
		"user:": false, "ann": false, "User:ann": false, " user:ann": false, "group:ann": false, "*": false,
		"oidc:": false, "oidc:x": false, "oidc::x": false, "oidc:tester:": false, "oidc:Tester:x": false, "oidc:-a:x": false,
		"oidc:*:x": false, "oidc:a b:x": false, "oidc:tester\n:x": false, "OIDC:tester:x": false, "tester:x": false,
	} {
		for _, o := range []Operator{
			{Grants: []Grant{{Principal: who, ProjectID: "prj_1", Permission: PermissionRead}}},
			{SecretGrants: []SecretGrant{{Principal: who, Ref: "sec_1"}}},
		} {
			if err := o.Check(); (err == nil) != ok {
				t.Errorf("%q: got %v", who, err)
			}
		}
	}
}
