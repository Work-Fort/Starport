// SPDX-License-Identifier: Apache-2.0

package domain

import "testing"

func TestPushCredentialIsForPushesOnly(t *testing.T) {
	e := Enrollment{ID: "a", PinCredential: "a-pins", PullCredential: "pull", PushCredential: "a-push"}
	for name, c := range map[string]struct {
		other Enrollment
		want  bool
	}{
		"its own":       {Enrollment{PinCredential: "b-pins", PullCredential: "pull", PushCredential: "b-push"}, false},
		"none":          {Enrollment{PinCredential: "b-pins", PullCredential: "pull"}, false},
		"the same":      {Enrollment{PinCredential: "b-pins", PullCredential: "pull", PushCredential: "a-push"}, true},
		"pins with it":  {Enrollment{PinCredential: "a-push", PullCredential: "pull"}, true},
		"pulls with it": {Enrollment{PinCredential: "b-pins", PullCredential: "a-push"}, true},
	} {
		if got := e.pushesAs(c.other); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
	if (Enrollment{}).pushesAs(Enrollment{}) {
		t.Error("two without one share it")
	}
}
