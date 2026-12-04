// Copyright © 2026 Michael Shields
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package zota

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCandidateTies(t *testing.T) {
	t.Parallel()
	now := time.Unix(1800000000, 0)
	j := NewJournal()
	m := Mesh{Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{}}
	for _, addr := range []string{"a", "b"} {
		m.Devices[addr] = &Observation{
			Name: addr, Address: addr, Vendor: "Example", Model: "P", Target: 2, Installed: 1,
			Supported: true, Online: true, Available: true, PowerSource: battery,
			QuietSince: now.Add(-2 * time.Hour), Reported: true,
		}
	}
	a, b := m.Devices["a"], m.Devices["b"]
	b.QuietSince = b.QuietSince.Add(time.Second)
	selected := map[string]bool{}
	for range 32 {
		first := j.candidate(&m, now)
		a.Name, b.Name = b.Name, a.Name
		if j.candidate(&m, now.Add(time.Second)) != first {
			t.Fatal("rename changed selection")
		}
		snapshot := j.Snapshot(&m, "observe", now)
		if snapshot.Devices[0].Name != first.Name || snapshot.Decision != "Next device: "+first.Name {
			t.Fatal(snapshot)
		}
		selected[first.Address] = true
		now = now.Add(15 * time.Minute)
	}
	if len(selected) != 2 {
		t.Fatal("startup order fixed the winner")
	}
	a.lastUse = now.Add(-2 * time.Hour)
	if j.candidate(&m, now) != b {
		t.Fatal("use ignored")
	}
	b.lastUse = now.Add(-time.Hour)
	if j.candidate(&m, now) != a {
		t.Fatal("older use lost priority")
	}
	a.Online = false
	if rows := j.Snapshot(&m, "observe", now).Devices; rows[0].Name != b.Name || rows[1].Decision != "offline" {
		t.Fatal(rows)
	}
}

func TestEligibilityLabel(t *testing.T) {
	t.Parallel()
	now := time.Unix(1800000000, 0)
	d := &Observation{
		Vendor: "Example", Model: "P", PowerSource: "Mains", Installed: 1, Target: 2,
		Supported: true, Available: true, Online: true, Actuator: true, Restore: previous,
		QuietSince: now, Reported: true,
	}
	m := Mesh{Devices: map[string]*Observation{"a": d}}
	j := NewJournal()
	for _, tc := range []struct {
		output  string
		metered bool
		watts   *float64
		label   string
		reasons []string
	}{
		{"ON", false, new(3.2), "In use", []string{"output ON", "needs one quiet hour"}},
		{"OFF", false, new(3.2), "Quiet hour", []string{"needs one quiet hour"}},
		{
			"ON", true, new(3.2), "In use",
			[]string{"load exceeds 0.5 W", "ON switch requires restore ON", "needs one quiet hour"},
		},
		{
			"ON", true, nil, "Load unknown",
			[]string{"standby power unknown", "ON switch requires restore ON", "needs one quiet hour"},
		},
	} {
		d.Output = tc.output
		d.MeteredSwitch = tc.metered
		d.Watts = tc.watts
		s := j.Snapshot(&m, "observe", now)
		row := s.Devices[0]
		if row.Eligibility != tc.label || !slices.Equal(row.Reasons, tc.reasons) || s.EligibleCount() != 0 {
			t.Fatal(row)
		}
	}
}

func TestRollout(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	j := NewJournal()
	var m Mesh
	tick := func() *Request { return j.Tick(&m, now, "id") }
	status := func() Status { return j.Snapshot(&m, "observe", now) }
	if tick() != nil || status().Ready {
		t.Fatal("started before inventory")
	}
	d := &Observation{
		Name: "prism", Address: "a", Vendor: "Example", Model: "P", Target: 2, Installed: 1,
		Supported: true, Online: true, Available: true, PowerSource: "Mains",
		Actuator: true, Restore: previous, Output: "OFF",
		QuietSince: now.Add(-time.Hour), Phase: available, Reported: true, RestoreProperty: "power_on_behavior",
	}
	m = Mesh{
		Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"a": d},
		routes: map[string][]string{"a": {"a"}, "exhibit": {"a"}},
	}
	sensor := *d
	sensor.Address = "b"
	sensor.Actuator = false
	sensor.PowerSource = battery
	sensor.Model = "W"
	m.Devices["b"] = &sensor
	sensor.Reported = false
	if tick() != nil || !strings.Contains(status().Decision, "device reports") {
		t.Fatal("incomplete snapshot")
	}
	sensor.Reported = true
	if !strings.Contains(status().Decision, "prism") {
		t.Fatal(status())
	}
	if tick().Topic != "a/get" || status().Attempt == "" {
		t.Fatal(j)
	}
	j.UserCommand(&m, "exhibit/set", map[string]any{"color_temp": float64(270)})
	if j.Active == nil {
		t.Fatal("temperature fade canceled preflight")
	}
	j.UserCommand(&m, "exhibit/1/set", map[string]any{})
	if j.Active != nil {
		t.Fatal("stale preflight")
	}
	tick()
	verify := ReportEvent{Fields: map[string]any{"state": "OFF", d.RestoreProperty: previous}}
	if j.Report(&m, d, *d, verify, now) != nil {
		t.Fatal("cached readback")
	}
	d.LastSeen = now.Add(time.Second)
	now = d.LastSeen
	d.LastSeen = now.Add(time.Minute)
	if j.Report(&m, d, *d, verify, now) != nil || j.Active == nil {
		t.Fatal("future-dated readback accepted")
	}
	d.LastSeen = now
	d.Restore = "on"
	if j.Report(&m, d, *d, verify, now) != nil || j.Active != nil {
		t.Fatal("restore mismatch")
	}
	d.Restore = previous
	tick()
	now = now.Add(time.Second)
	d.LastSeen = now
	if req := j.Report(&m, d, *d, ReportEvent{Fields: map[string]any{stateField: "OFF"}}, now); req != nil {
		t.Fatal("missing restore readback")
	}
	restoreReport := ReportEvent{Fields: map[string]any{d.RestoreProperty: previous}}
	if j.Report(&m, d, *d, restoreReport, now).Topic != otaPath+"update" {
		t.Fatal(j)
	}
	j.UserCommand(&m, "irrelevant", nil)
	j.UserCommand(&m, "b/set", nil)
	j.UserCommand(&m, "a/set/brightness", nil)
	if !j.Active.Uncertain {
		t.Fatal(j)
	}
	j.UserCommand(&m, "exhibit/set", map[string]any{"state": "ON"})
	if j.Active.Expected != "ON" || j.Active.Uncertain {
		t.Fatal(j)
	}
	before := *d
	d.Phase = updating
	j.Report(&m, d, before, verify, now)
	j.Response("update", "ok", "wrong", now)
	if j.Active.Stage != updating {
		t.Fatal(j)
	}
	j.Response("update", "ok", "id", now)
	j.Response("update", "ok", "id", now)
	d.Installed = d.Target
	d.Output = "ON"
	d.Available = false
	d.Phase = "idle"
	if tick().Topic != "a/get" {
		t.Fatal(j)
	}
	j.Report(&m, d, before, verify, now)
	now = now.Add(time.Second)
	d.LastSeen = now
	j.Report(&m, d, before, ReportEvent{}, now)
	j.Report(&m, d, before, verify, now)
	if j.Active != nil || !j.Releases[d.Key()].Recovered["a"] {
		t.Fatal(j)
	}
	if tick().Topic != otaPath+"schedule" {
		t.Fatal("battery should use rollout gap")
	}
	j.Response("schedule", "ok", "id", now)
	d.Phase = updating
	sensor.Phase = scheduled
	sensor.Available = false
	if table := status(); table.Devices[0].Decision != "updating" || table.Devices[0].Eligibility != "Updating" ||
		table.Devices[1].Decision != scheduled || table.Devices[1].Eligibility != "Scheduled" {
		t.Fatal(table)
	}
	d.Phase = "idle"
	if tick() != nil {
		t.Fatal("schedule canceled early")
	}
	now = now.Add(48 * time.Hour)
	if tick().Topic != otaPath+"unschedule" {
		t.Fatal(j)
	}
	j.Response("unschedule", "error", "id", now)
	if tick() != nil {
		t.Fatal("unschedule flood")
	}
	now = now.Add(time.Hour)
	if tick().Topic != otaPath+"unschedule" {
		t.Fatal("lost cancellation")
	}
	j.Response("unschedule", "ok", "id", now)
	sensor.Phase = available
	sensor.Available = true
	if tick() != nil || !j.Cooldowns["b"].Equal(now.Add(7*24*time.Hour)) {
		t.Fatal(j)
	}
	sensor.Phase = ""
	sensor.Available = false
	d.Phase = ""
	if tick().Topic != otaPath+"check" || tick() != nil {
		t.Fatal("daily discovery")
	}
	other := *d
	other.Address = "c"
	m.Devices["c"] = &other
	now = now.Add(24 * time.Hour)
	if got := tick(); got == nil || got.Body["id"] != "c" {
		t.Fatal("discovery did not rotate", got)
	}
}

func TestRecoveryFailures(t *testing.T) {
	t.Parallel()
	now := time.Now()
	j := NewJournal()
	d := &Observation{
		Address: "x", PowerSource: battery, Target: 8, Installed: 7,
		Actuator: true, Online: true, Available: true,
	}
	m := Mesh{Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"x": d}}
	d.RestoreProperty = "power_on_behavior"
	d.Restore = previous
	report := ReportEvent{Fields: map[string]any{"state": "OFF", d.RestoreProperty: previous}}
	j.UserCommand(&m, "x/set", nil)
	j.Response("schedule", "ok", "unknown", now)
	stale := func(stage string) {
		j.Active = &Attempt{Address: "x", Release: "firmware", Stage: stage, Owned: true, Since: now.Add(-49 * time.Hour)}
	}
	tick := func() { j.Tick(&m, now, "tx") }
	stale(checking)
	tick()
	if j.Active != nil {
		t.Fatal(j)
	}
	stale(sent)
	tick()
	if j.Releases["firmware"].Hold == "" {
		t.Fatal(j)
	}
	stale(recovering)
	tick()
	if !strings.Contains(j.Releases["firmware"].Hold, "deadline") {
		t.Fatal(j)
	}
	stale(sent)
	j.Response("schedule", "error", "", now)
	if j.Active != nil {
		t.Fatal(j)
	}
	stale(scheduled)
	d.Phase = "idle"
	d.Reported = true
	tick()
	if j.Active != nil {
		t.Fatal("expired schedule")
	}
	stale(sent)
	j.Active.Address = "removed"
	tick()
	j.Active = nil
	before := *d
	d.Phase = updating
	j.Report(&m, d, before, report, now)
	if j.Active == nil || j.Active.Owned {
		t.Fatal("missed manual start")
	}
	before.Phase = updating
	d.Phase = available
	j.Report(&m, d, before, report, now)
	if j.Active != nil {
		t.Fatal(j)
	}
	stale(sent)
	d.Phase = scheduled
	j.Report(&m, d, before, report, now)
	d.Phase = available
	j.Report(&m, d, before, report, now)
	if j.Active.Stage != scheduled {
		t.Fatal(j)
	}
	j.Active.Target = 8
	d.Installed = 8
	d.Phase = "idle"
	j.Report(&m, d, before, report, now)
	if j.Active.Stage != recovering {
		t.Fatal(j)
	}
	tick()
	d.LastSeen = now.Add(time.Second)
	d.Output = "ON"
	j.Active.Expected = "OFF"
	j.Report(&m, d, before, report, d.LastSeen)
	if !strings.Contains(j.Releases["firmware"].Hold, "observed ON") {
		t.Fatal(j)
	}
	stale(recovering)
	j.Active.Target = 8
	j.Active.Since = now.Add(-time.Minute)
	j.Active.ReadAt = now
	d.Restore = "on"
	j.Report(&m, d, before, report, d.LastSeen)
	if !strings.Contains(j.Releases["firmware"].Hold, "restore") {
		t.Fatal(j)
	}
	if len(j.Snapshot(&m, "apply", now).Holds) != 1 {
		t.Fatal("missing hold")
	}
	j.Active = nil
	d.Phase = available
	j.Report(&m, d, *d, ReportEvent{Retained: true}, now)
	if j.Active != nil {
		t.Fatal(j)
	}
	stale(checking)
	j.Active.Target = 8
	j.Active.Release = d.Key()
	d.Available = true
	d.Installed = 7
	d.Supported = true
	d.Model = "P"
	d.Vendor = "Example"
	j.Active.Release = d.Key()
	d.QuietSince = now.Add(-time.Hour)
	d.Output = "OFF"
	d.Restore = previous
	d.Reported = true
	d.RestoreProperty = "power_on_behavior"
	report.Fields[d.RestoreProperty] = previous
	clear(j.Cooldowns)
	j.Active.Expected = "OFF"
	if got := j.Report(&m, d, *d, report, d.LastSeen); got == nil || got.Topic != otaPath+"update" {
		t.Fatal(got)
	}
}
