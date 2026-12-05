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
	"fmt"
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
		snapshot := j.Snapshot(&m, View{Mode: "observe", Synced: true}, now)
		if snapshot.Devices[0].Name != first.Name || snapshot.Decision != "Observe mode: "+first.Name+" would be next" {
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
	rows := j.Snapshot(&m, View{Mode: "observe", Synced: true}, now).Devices
	if rows[0].Name != b.Name || rows[1].Decision != "offline" {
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
	quiet := "needs one quiet hour until 09:00 UTC (in 1 h)"
	for _, tc := range []struct {
		output  string
		metered bool
		watts   *float64
		label   string
		reasons []string
	}{
		{"ON", false, new(3.2), "In use", []string{"output ON", quiet}},
		{"OFF", false, new(3.2), "Quiet hour", []string{quiet}},
		{"ON", true, new(3.2), "In use", []string{"load exceeds 0.5 W", "ON switch requires restore ON", quiet}},
		{"ON", true, nil, "Load unknown", []string{"standby power unknown", "ON switch requires restore ON", quiet}},
	} {
		d.Output = tc.output
		d.MeteredSwitch = tc.metered
		d.Watts = tc.watts
		s := j.Snapshot(&m, View{Mode: "observe", Synced: true}, now)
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
	status := func() Status { return j.Snapshot(&m, View{Mode: "observe", Synced: true}, now) }
	command := func(topic string, fields map[string]any) { j.UserCommand(&m, topic, fields, now) }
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
	if tick() != nil || status().Decision != "Waiting for prism to report" {
		t.Fatal("incomplete snapshot")
	}
	sensor.Reported = true
	if !strings.Contains(status().Decision, "prism") {
		t.Fatal(status())
	}
	if tick().Topic != "a/get" || status().Attempt == "" {
		t.Fatal(j)
	}
	command("exhibit/set", map[string]any{"color_temp": float64(270)})
	if j.Active == nil {
		t.Fatal("temperature fade canceled preflight")
	}
	command("exhibit/1/set", map[string]any{})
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
	command("irrelevant", nil)
	command("b/set", nil)
	command("a/set/brightness", nil)
	if !j.Active.Uncertain {
		t.Fatal(j)
	}
	command("exhibit/set", map[string]any{"state": "ON"})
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
	if table := status(); table.Devices[1].Decision != "updating" || table.Devices[1].Eligibility != "Updating" ||
		table.Devices[0].Decision != scheduled || table.Devices[0].Eligibility != "Scheduled" {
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

func assertRecorded(t *testing.T, s Status, wants ...string) {
	t.Helper()
	events := make([]string, 0, historyLimit)
	for _, row := range slices.Concat(s.History, s.Older) {
		events = append(events, row.Kind+"|"+row.Text)
	}
	for _, want := range wants {
		if !slices.Contains(events, want) {
			t.Fatal(events)
		}
	}
}

func TestSpans(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{
		20 * time.Second: "under a minute", 5 * time.Minute: "5 min", 2 * time.Hour: "2 h",
		90 * time.Minute: "1 h 30 min", 72 * time.Hour: "3 d", 50 * time.Hour: "2 d 2 h",
	} {
		if got := span(d); got != want {
			t.Fatal(got)
		}
	}
	if got := when(now, now.Add(-26*time.Hour)); got != "2026-12-03 06:00 UTC (26 h ago)" {
		t.Fatal(got)
	}
}

type outlookFixture struct {
	t    *testing.T
	now  time.Time
	j    Journal
	m    Mesh
	view View
	a, b *Observation
}

func newOutlookFixture(t *testing.T) *outlookFixture {
	t.Helper()
	f := &outlookFixture{
		t: t, now: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC), j: NewJournal(), view: View{Mode: applyMode, Synced: true},
		m: Mesh{Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{}},
	}
	f.a, f.b = f.add("a", "Mains"), f.add("b", battery)
	return f
}

func (f *outlookFixture) add(addr, power string) *Observation {
	d := &Observation{
		Name: "n" + addr, Address: addr, Vendor: "Example", Model: "P", PowerSource: power, Installed: 1, Target: 2,
		Supported: true, Online: true, Available: true, Actuator: power != battery, Output: "OFF", Restore: previous,
		QuietSince: f.now.Add(-2 * time.Hour), Phase: available, Reported: true,
	}
	f.m.Devices[addr] = d
	return d
}

func (f *outlookFixture) status() Status { return f.j.Snapshot(&f.m, f.view, f.now) }

func (f *outlookFixture) expect(headline, detail string) Status {
	f.t.Helper()
	s := f.status()
	if s.Decision != headline || !strings.Contains(s.Detail, detail) {
		f.t.Fatal(s.Decision, " · ", s.Detail)
	}
	return s
}

func TestActiveOutlook(t *testing.T) {
	t.Parallel()
	f := newOutlookFixture(t)
	j, m, a, now := &f.j, &f.m, f.a, f.now
	if s := j.Snapshot(m, View{Mode: applyMode}, now); s.Ready || s.Decision != "Restoring the saved checkpoint" {
		t.Fatal(s)
	}
	s := f.expect("Starting na", "within a second")
	if !slices.Equal(s.Queue, []string{
		"na · firmware 1 → 2", "nb · firmware 1 → 2 · at least 24 h after na is verified",
	}) ||
		!slices.Equal(s.Devices[1].Reasons, []string{
			"In line behind 1 eligible device", "Starts at least 24 h after na is verified",
			"Update available · quiet for at least 1h",
		}) || s.Devices[0].Reasons[0] != "Next in line: starting within a second" ||
		s.Releases[0] != (ReleaseRow{
			"Example P · firmware 2", "0 verified · 2 pending",
			"2 devices eligible now. The pauses between its devices add up to at least 24 h.",
		}) {
		t.Fatal(s)
	}

	for _, tc := range []struct {
		address, stage, headline, detail string
		foreign, uncertain               bool
	}{
		{"a", checking, "Checking na before its update", "passed at 07:01 UTC (59 min ago); Zota acts at", false, false},
		{"a", sent, "Waiting for Zigbee2MQTT to install firmware 2 on na", "2026-12-06 07:00 UTC (in 47 h)", false, false},
		{"b", sent, "Waiting for Zigbee2MQTT to schedule firmware 2 on nb", "holds the release", false, false},
		{"b", scheduled, "Waiting for nb to collect its update", "since 07:00 UTC (1 h ago) and downloads", false, false},
		{"b", scheduled, "Waiting for nb to collect its update", "retries nb after 7 days", false, false},
		{"b", canceling, "Canceling the unused schedule for nb", "schedule at 08:00 UTC", false, false},
		{"a", recovering, "Verifying na after its update", "explicit ON or OFF command", false, true},
		{"b", recovering, "Verifying nb after its update", "a fresh report from nb. If", false, true},
		{"a", updating, "Updating na 42.0%", "started outside Zota", true, false},
		{"a", updating, "Updating na 42.0%", "hours. Zota then verifies", false, false},
		{"gone", updating, "gone left the inventory during its update", "it is still missing by", false, false},
	} {
		a.Progress = "42.0%"
		j.Active = &Attempt{
			Address: tc.address, Release: a.Key(), Stage: tc.stage, Target: 2, Since: now.Add(-time.Hour), ReadAt: now,
			Owned: !tc.foreign, Uncertain: tc.uncertain,
		}
		f.expect(tc.headline, tc.detail)
		closing := "one device at a time, so nothing else starts until this is settled. Behind it: "
		if tc.stage == scheduled {
			closing = "no other device is updating, scheduled or still unreported, Zota cancels this schedule, updates " +
				"that device and schedules nb again later. Behind it: "
		}
		s = f.expect(tc.headline, closing)
		pacing := "at least 24 h after n" + tc.address + " is verified"
		if tc.stage == scheduled {
			pacing = "na · firmware 1 → 2"
		}
		if row := s.Devices[0]; tc.address != "gone" && (row.Name != "n"+tc.address || row.Decision != tc.stage ||
			row.Eligibility != stageLabels[tc.stage] || row.Reasons[0] != tc.headline || s.EligibleCount() != 1 ||
			!strings.HasSuffix(s.Queue[0], pacing) ||
			!strings.HasPrefix(s.Releases[0].Outlook,
				row.Name+" is in progress. 1 device eligible and in line behind it. The pauses ")) {
			t.Fatal(s)
		}
	}
}

func TestYield(t *testing.T) {
	t.Parallel()
	f := newOutlookFixture(t)
	j, m, a, b := &f.j, &f.m, f.a, f.b
	a.QuietSince = f.now
	if j.Tick(m, f.now, "tx").Topic != otaPath+"schedule" {
		t.Fatal(j)
	}
	j.Response("schedule", "ok", "tx", f.now)
	b.Phase, b.Available = scheduled, false
	f.expect("Waiting for nb to collect its update", "schedules nb again later. No other device is eligible now: "+
		"Quiet hour (1).")

	f.now = f.now.Add(time.Hour)
	b.Reported = false
	if j.Tick(m, f.now, "t1") != nil {
		t.Fatal(j)
	}
	b.Reported = true
	f.add("c", battery).Reported = false
	if j.Tick(m, f.now, "t1") != nil {
		t.Fatal(j)
	}
	delete(m.Devices, "c")
	if j.Tick(m, f.now, "t1").Topic != otaPath+"unschedule" || !j.Active.Yield || j.Active.Stage != canceling {
		t.Fatal(j)
	}
	s := f.expect("Canceling the unused schedule for nb", "A mains-powered device became eligible, so Zota asked "+
		"Zigbee2MQTT to remove the schedule at 09:00 UTC")
	if s.Queue[0] != "na · firmware 1 → 2" ||
		s.Devices[1].Reasons[0] != "Next in line: starts once the schedule for nb is canceled" {
		t.Fatal(s)
	}
	j.Response("unschedule", "busy", "t1", f.now)
	f.expect("Canceling the unused schedule for nb", "after the cancellation. Zigbee2MQTT refused the last request: busy.")
	if j.Tick(m, f.now.Add(30*time.Second), "t2") != nil || j.Active == nil {
		t.Fatal(j)
	}
	f.now = f.now.Add(time.Minute)
	if j.Tick(m, f.now, "t2").Topic != otaPath+"unschedule" {
		t.Fatal(j)
	}
	j.Response("unschedule", "ok", "t2", f.now)
	b.Phase, b.Available = idle, true
	if j.Active != nil || !j.Cooldowns["b"].Equal(f.now.Add(yieldDelay)) {
		t.Fatal(j)
	}
	assertRecorded(t, f.status(),
		"|A mains-powered device is ready; asked Zigbee2MQTT to cancel the schedule (2 times)",
		"|Schedule canceled to make way for a mains-powered device")
	if j.Tick(m, f.now, "t3").Topic != "a/get" || j.Active.Address != "a" {
		t.Fatal(j)
	}

	j.Active = &Attempt{Address: "b", Release: b.Key(), Stage: canceling, Target: 2, Owned: true, Yield: true}
	before := *b
	b.Phase, b.Available = updating, false
	if j.Report(m, b, before, ReportEvent{}, f.now); j.Active.Stage != updating || j.Active.Yield {
		t.Fatal(j.Active)
	}
	before = *b
	b.Phase = scheduled
	if j.Report(m, b, before, ReportEvent{}, f.now); j.Active.Stage != scheduled {
		t.Fatal(j.Active)
	}
	assertRecorded(t, f.status(), "|Transfer stopped early; the schedule remains")

	j.Active.Stage, j.Active.Yield, j.Active.Since = canceling, true, f.now.Add(-patience)
	if j.Tick(m, f.now, "t4").Topic != otaPath+"unschedule" || j.Active.Yield {
		t.Fatal(j.Active)
	}
	assertRecorded(t, f.status(), "|Schedule unused for 48 hours; asked Zigbee2MQTT to cancel it")
}

func TestBacklog(t *testing.T) {
	t.Parallel()
	f := newOutlookFixture(t)
	a, b, now := f.a, f.b, f.now
	b.Phase, b.Available = scheduled, false
	f.j.Active = &Attempt{
		Address: "b", Release: b.Key(), Stage: scheduled, Target: 2, Since: now.Add(-time.Hour), Owned: true,
	}
	a.QuietSince = now.Add(-30 * time.Minute)
	const headline = "Waiting for nb to collect its update"
	s := f.status()
	if !strings.HasSuffix(s.Detail, "schedules nb again later. No other device is eligible now: Quiet hour (1).") ||
		s.Releases[0].Outlook != "nb is in progress. None eligible now: Quiet hour (1). The pauses between its "+
			"devices add up to at least 24 h." {
		t.Fatal(s)
	}
	b.Vendor = "Other"
	f.j.Active.Release = b.Key()
	const timed = ": Quiet hour (1). The first, na, is eligible no earlier than 08:30 UTC (in 30 min)."
	s = f.expect(headline, "schedules nb again later. No other device is eligible now"+timed)
	if s.Releases[0].Outlook != "None eligible now"+timed || s.Releases[1].Outlook != "nb is in progress." {
		t.Fatal(s.Releases)
	}
	a.Online = false
	s = f.expect(headline, "schedules nb again later. No other device is eligible now: Offline (1).")
	if s.Releases[0].Outlook != "None eligible now: Offline (1)." {
		t.Fatal(s.Releases)
	}
	a.Supported = false
	if s = f.status(); !strings.HasSuffix(s.Detail, "schedules nb again later.") || len(s.Releases) != 1 {
		t.Fatal(s)
	}
}

func TestPacingBehindSchedule(t *testing.T) {
	t.Parallel()
	f := newOutlookFixture(t)
	delete(f.m.Devices, "a")
	f.add("c", battery)
	f.b.Phase, f.b.Available = scheduled, false
	f.j.Active = &Attempt{
		Address: "b", Release: f.b.Key(), Stage: scheduled, Target: 2, Since: f.now.Add(-time.Hour), Owned: true,
	}
	if s := f.status(); !strings.HasSuffix(s.Queue[0], "at least 24 h after nb is verified") {
		t.Fatal(s)
	}
}

func TestIdleOutlook(t *testing.T) {
	t.Parallel()
	f := newOutlookFixture(t)
	m, a, b, now := &f.m, f.a, f.b, f.now
	a.Phase, a.Available, a.Progress = updating, false, "42.0%"
	s := f.expect("Waiting for na's update", "No time can be predicted")
	if s.Waiting[0] != "na · updating 42.0%, not tracked by Zota" || s.Devices[0].Eligibility != "Updating" {
		t.Fatal(s)
	}
	a.Phase, b.Reported, b.Online = scheduled, false, false
	s = f.expect("Waiting for 2 devices", "has not seen. Zigbee2MQTT")
	if !slices.Equal(s.Waiting, []string{
		"na · has a scheduled update that Zota is not tracking",
		"nb · has not reported on this connection, and is offline or unconfirmed",
	}) || s.Devices[0].Reasons[0] != "scheduled · every other update waits until it finishes" ||
		s.Devices[1].Eligibility != "No report" {
		t.Fatal(s)
	}
	a.Phase, a.Available = available, true
	for i := range 8 {
		f.add(fmt.Sprint("c", i), battery).Reported = false
	}
	f.view.Mode = "observe"
	s = f.expect("Waiting for 9 devices to report", "blocks every update. This instance is in observe mode")
	if len(s.Waiting) != 8 || s.WaitingMore != 1 || s.Devices[9].Name != "na" {
		t.Fatal(s)
	}
	f.view.Mode = applyMode
	for i := range 8 {
		delete(m.Devices, fmt.Sprint("c", i))
	}

	b.Reported, b.Online = true, true
	a.QuietSince, b.QuietSince = now.Add(-30*time.Minute), now.Add(-10*time.Minute)
	s = f.expect("Next update no earlier than 08:30 UTC (in 30 min)", "na is the first device")
	row := s.Devices[0]
	if row.Next != "08:30 UTC (in 30 min)" || row.Reasons[0] != "needs one quiet hour until "+row.Next {
		t.Fatal(s)
	}
	a.Online, b.Online = false, false
	f.expect("No device can be updated yet", "Updates are available for 2 devices, but each is blocked by "+
		"something Zota cannot time: Offline (2).")
	a.Available, b.Available = false, false
	f.expect("No updates available", "newer than what it runs")
}

func TestHistory(t *testing.T) {
	t.Parallel()
	f := newOutlookFixture(t)
	j, m, b := &f.j, &f.m, f.b
	delete(m.Devices, "a")
	if j.Tick(m, f.now, "tx").Topic != otaPath+"schedule" {
		t.Fatal(j)
	}
	j.Response("schedule", "ok", "tx", f.now)
	b.Phase, b.Available = scheduled, false
	if j.Tick(m, f.now.Add(time.Hour), "tx") != nil {
		t.Fatal(j)
	}
	f.now = f.now.Add(patience)
	for range 2 {
		if j.Tick(m, f.now, "tx").Topic != otaPath+"unschedule" {
			t.Fatal(j)
		}
		f.now = f.now.Add(time.Hour)
	}
	j.Response("unschedule", "ok", "tx", f.now)
	assertRecorded(t, f.status(),
		"|Asked Zigbee2MQTT to schedule firmware 2", "|Schedule accepted; waiting for the device to check in",
		"|Schedule unused for 48 hours; asked Zigbee2MQTT to cancel it (2 times)",
		"deferred|Unused schedule canceled; retrying after 7 days")
	if len(j.History) != 4 || !j.History[3].At.Equal(f.now) || j.Active != nil {
		t.Fatal(j.History)
	}
}

func TestRecords(t *testing.T) {
	t.Parallel()
	f := newOutlookFixture(t)
	j, a, now := &f.j, f.a, f.now
	j.Releases[a.Key()] = &Release{Hold: "a: expected ON, observed OFF"}
	s := f.status()
	if s.Holds[0] != (HoldRow{a.Key(), "na: expected ON, observed OFF"}) || s.Releases[0].Outlook !=
		"Held for review: na: expected ON, observed OFF. Nothing on this firmware starts until an operator resumes it." {
		t.Fatal(s)
	}
	j.Releases[a.Key()] = &Release{Recovered: map[string]bool{"z": true}, Last: now}
	release := f.status().Releases[0]
	if release.Progress != "1 verified · 2 pending" || release.Outlook != "Observing the last verified upgrade until "+
		"2026-12-05 08:00 UTC (in 24 h). The pauses between its devices add up to at least 36 h." {
		t.Fatal(release)
	}
	for i := range historyLimit + 10 {
		j.note(now, "a", "", fmt.Sprint("event ", i))
	}
	j.note(now, "b", "", "other")
	j.note(now, "a", "", fmt.Sprint("event ", historyLimit+9))
	s = f.status()
	if len(j.History) != historyLimit || len(s.History) != 8 || len(s.Older) != historyLimit-8 ||
		s.History[0] != (HistoryRow{At: "2026-12-04 08:00", Device: "na", Text: "event 49 (2 times)"}) ||
		s.Devices[0].Last != "2026-12-04 08:00 · event 49 (2 times)" || s.Devices[1].Last != "2026-12-04 08:00 · other" {
		t.Fatal(s)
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
	j.UserCommand(&m, "x/set", nil, now)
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
	if len(j.Snapshot(&m, View{Mode: "apply", Synced: true}, now).Holds) != 1 || j.History[len(j.History)-1].Kind != held {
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
