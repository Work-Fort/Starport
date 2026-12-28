// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func image(repo, c string) ImageRef { return ImageRef{repo, "sha256:" + strings.Repeat(c, 64)} }

func releaseOf(components map[string]ImageRef) *Release {
	r := &Release{}
	for name, i := range components {
		r.Components = append(r.Components, Component{Name: name, Image: i})
	}
	return r
}

func names(pins []Pin) (out []string) {
	for _, p := range pins {
		out = append(out, p.PinName("")+"="+p.Image.Repository+":"+p.Image.Digest[7:8])
	}
	return out
}

func TestPlanPins(t *testing.T) {
	ends := time.Now()
	db, job := DatabaseSpec{Image: image("pg", "d")}, JobSpec{Name: "migrate", Image: image("job", "e")}
	withDB := releaseOf(map[string]ImageRef{"web": image("w", "a")})
	withDB.Database, withDB.Migration = &db, &job
	newDB := DatabaseSpec{Image: image("pg", "f")}
	nextDB := *withDB
	nextDB.Database = &newDB
	for name, c := range map[string]struct {
		active       *Release
		target       Release
		held         []Pin
		keep, remove []string
	}{
		"first": {nil, *withDB, nil, []string{"component.web.deployed=w:a", "database.deployed=pg:d", "job.migrate.deployed=job:e"}, nil},
		"database": {withDB, nextDB, nil, []string{"database.rollback=pg:d",
			"component.web.deployed=w:a", "database.deployed=pg:f", "job.migrate.deployed=job:e"}, nil},
		"removed": {releaseOf(map[string]ImageRef{"web": image("w", "a"), "cache": image("c", "c")}), *releaseOf(map[string]ImageRef{"web": image("w", "b")}),
			[]Pin{{Subject: SubjectComponent, Name: "cache", Purpose: PinDeployed, Image: image("c", "c")}},
			[]string{"component.cache.rollback=c:c", "component.web.rollback=w:a", "component.web.deployed=w:b"}, []string{"component.cache.deployed=c:c"}},
		"another repository": {releaseOf(map[string]ImageRef{"web": image("w", "a")}), *releaseOf(map[string]ImageRef{"web": image("v", "b")}),
			[]Pin{{Subject: SubjectComponent, Name: "web", Purpose: PinDeployed, Image: image("w", "a")}, {Subject: SubjectComponent, Name: "web", Purpose: PinRollback, Image: image("u", "9")}},
			[]string{"component.web.rollback=w:a", "component.web.deployed=v:b"}, []string{"component.web.deployed=w:a", "component.web.rollback=u:9"}},
	} {
		plan := PlanPins(c.active, c.target, c.held, ends)
		if !slices.Equal(names(plan.Keep), c.keep) || !slices.Equal(names(plan.Remove), c.remove) {
			t.Errorf("%s: keep %v, remove %v", name, names(plan.Keep), names(plan.Remove))
		}
		for _, p := range plan.Keep {
			if removed := p.Name == "cache"; p.KeepUntil.IsZero() == removed {
				t.Errorf("%s: %s is kept until %v", name, p.PinName(""), p.KeepUntil)
			}
		}
	}
}

// TestPinsThatStay has a database and an ad hoc job that no release names.
func TestPinsThatStay(t *testing.T) {
	db := Pin{Subject: SubjectDatabase, Purpose: PinDeployed, Image: image("pg", "d"), Revision: 1}
	job := Pin{Subject: SubjectAdHocJob, Name: "web", Purpose: PinDeployed, Image: image("j", "e"), Revision: 1}
	held := []Pin{db, job}
	without := releaseOf(map[string]ImageRef{"web": image("w", "a")})
	for name, plan := range map[string]PinPlan{"rollout": PlanPins(without, *without, held, time.Now()),
		"settled": SettlePins(without, held, time.Now()), "uninstalled": SettlePins(nil, held, time.Now())} {
		if len(plan.Remove) != 0 {
			t.Errorf("%s: remove %v", name, names(plan.Remove))
		}
	}
	// Another image of the database takes its place, here from another repository.
	moved := *without
	next := DatabaseSpec{Image: image("pg2", "f")}
	moved.Database = &next
	if plan := PlanPins(without, moved, held, time.Now()); !slices.Equal(names(plan.Remove), []string{"database.deployed=pg:d"}) {
		t.Errorf("remove %v", names(plan.Remove))
	}
	if plan := SettlePins(&moved, held, time.Now()); !slices.Equal(names(plan.Remove), []string{"database.deployed=pg:d"}) {
		t.Errorf("remove %v", names(plan.Remove))
	}
}

// TestWants has the cases of secret_recovery in the contract.
func TestWants(t *testing.T) {
	running := Installation{Desired: DesiredRunning, Generation: 2, ActiveRevision: "spr_2", Observed: Observation{Generation: 2, State: DesiredRunning}}
	stopping, stopped, newer := running, running, running
	stopping.Desired = DesiredStopped
	stopped.Desired, stopped.Observed.State = DesiredStopped, DesiredStopped
	newer.Generation, newer.Observed.Generation = 3, 3
	unit := Unit{Generation: 2, Revision: "spr_2"}
	for name, c := range map[string]struct {
		i    Installation
		u    Unit
		open bool
		want bool
	}{
		"wanted":                {running, unit, false, true},
		"being replaced":        {running, unit, true, false},
		"stopping":              {stopping, unit, false, false},
		"stopped":               {stopped, unit, false, false},
		"superseded generation": {newer, unit, false, false},
		"superseded revision":   {running, Unit{Generation: 2, Revision: "spr_1"}, false, false},
	} {
		if got := c.i.Wants(c.u, c.open); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestCheckURL(t *testing.T) {
	for url, ok := range map[string]bool{"https://a.example": true, "https://a.example:8443/x": true, "http://127.0.0.1:1": true, "http://[::1]:1": true,
		"http://a.example": false, "http://10.0.0.1": false, "https://u:p@a.example": false, "ftp://a.example": false, "a.example": false, "": false} {
		if err := CheckURL(url); (err == nil) != ok {
			t.Errorf("%s: got %v", url, err)
		}
	}
}
