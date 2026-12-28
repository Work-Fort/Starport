// SPDX-License-Identifier: Apache-2.0

package domain

import "testing"

func TestPrincipalsOfGrants(t *testing.T) {
	for who, ok := range map[Principal]bool{
		"user:4f1c": true, "user:Some.One@x": true, "mtls:builder": true, "mtls:build-2": true,
		"": false, "mtls:": false, "mtls:Builder": false, "mtls:a.b": false, "mtls:*": false, "mtls:a b": false,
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
