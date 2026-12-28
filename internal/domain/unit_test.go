// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"errors"
	"maps"
	"testing"
)

func TestHost(t *testing.T) {
	n := Network{Name: "n", CIDR: "10.90.1.0/24"}
	if host, err := n.Host("10.90.1.7"); err != nil || host != "10.90.1.7" {
		t.Errorf("got %q, %v", host, err)
	}
	for _, ip := range []string{"", "vm-name", "10.90.1.7/24", "10.90.2.7", "10.90.1.0", "127.0.0.1", "0.0.0.0", "fd00::7", "::ffff:10.90.1.7"} {
		if host, err := n.Host(ip); !errors.Is(err, ErrUnavailable) || host != "" {
			t.Errorf("%q: got %q, %v", ip, host, err)
		}
	}
	if _, err := (Network{}).Host("10.90.1.7"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("without a block: got %v", err)
	}
}

func TestAddressesEnv(t *testing.T) {
	got := Addresses{Components: map[string]string{"my-api": "10.90.1.7"}, DatabaseHost: "10.90.1.8",
		Database: &Database{Spec: DatabaseSpec{Port: 5433, Role: "app"}}}.Env()
	want := map[string]string{"STARPORT_HOST_MY_API": "10.90.1.7", "STARPORT_DATABASE_HOST": "10.90.1.8",
		"STARPORT_DATABASE_PORT": "5433", "STARPORT_DATABASE_NAME": "app", "STARPORT_DATABASE_USER": "app"}
	if !maps.Equal(got, want) {
		t.Errorf("got %v", got)
	}
}
