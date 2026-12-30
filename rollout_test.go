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
		if snapshot.Devices[0].Name != first.Name || snapshot.Decision != first.Name+" would be next" ||
			snapshot.Detail != "Set ZOTA_MODE=apply to start updates." {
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
	if tick().Topic != "a/get" || len(status().Attempts) == 0 {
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
	j.Response("update", "ok", "id", now.Add(-settleDelay))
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
	s := f.expect("Starting na", "")
	if !slices.Equal(s.Queue, []string{
		"na · firmware 1 → 2", "nb · firmware 1 → 2 · at least 24 h after na is verified",
	}) ||
		!slices.Equal(s.Devices[1].Reasons, []string{
			"Behind 1 device", "Starts at least 24 h after na is verified",
			"Update available · quiet for 1 h or more",
		}) || s.Devices[0].Reasons[0] != "Next in line: starting now" || s.Detail != "" ||
		s.Releases[0] != (ReleaseRow{
			Name: "Example P · firmware 2", Pending: 2,
			Outlook: "2 devices eligible. Pauses total at least 24 h.",
		}) {
		t.Fatal(s)
	}

	for _, tc := range []struct {
		address, stage, headline, detail string
		foreign, uncertain               bool
	}{
		{"a", checking, "Checking na before its update", "Overdue since 07:01 UTC (59 min ago); acts at", false, false},
		{"a", sent, "Waiting for Zigbee2MQTT to install firmware 2 on na", "2026-12-06 07:00 UTC (in 47 h)", false, false},
		{"b", sent, "Waiting for Zigbee2MQTT to schedule firmware 2 on nb", "skips nb for 7 days", false, false},
		{"b", scheduled, "Waiting for nb to collect its update", "since 07:00 UTC (1 h ago); downloads", false, false},
		{"b", scheduled, "Waiting for nb to collect its update", "retries nb in 7 days", false, false},
		{"b", canceling, "Canceling the unused schedule for nb", "Cancel requested 08:00 UTC, repeated hourly", false, false},
		{"a", recovering, "Verifying na after its update", "earlier restore setting. Overdue since 08:00 UTC", false, true},
		{"a", recovering, "Verifying na after its update", "earlier output and restore setting. Overdue", false, false},
		{"b", recovering, "Verifying nb after its update", "Waiting for a fresh report. If none by", false, true},
		{"a", updating, "Updating na 42.0%", "firmware 2. Started outside Zota.", true, false},
		{"a", updating, "Updating na 42.0%", "Installing firmware 2.", false, false},
		{"gone", updating, "gone left the inventory during its update", "If still missing by", false, false},
	} {
		a.Progress = "42.0%"
		j.Active = &Attempt{
			Address: tc.address, Release: a.Key(), Stage: tc.stage, Target: 2, Since: now.Add(-time.Hour), ReadAt: now,
			Owned: !tc.foreign, Uncertain: tc.uncertain,
		}
		f.expect(tc.headline, tc.detail)
		s = f.status()
		if yields := strings.HasSuffix(s.Detail, " Yields to an eligible mains device, then is rescheduled."); yields !=
			(tc.stage == scheduled) || !strings.HasSuffix(s.Detail, ".") || strings.Contains(s.Detail, "eligible:") {
			t.Fatal(s.Detail)
		}
		pacing := "at least 24 h after n" + tc.address + " is verified"
		if tc.stage == scheduled {
			pacing = "na · firmware 1 → 2"
		}
		if row := s.Devices[0]; tc.address != "gone" && (row.Name != "n"+tc.address || row.Decision != tc.stage ||
			row.Eligibility != stageLabels[tc.stage] || row.Reasons[0] != tc.headline || s.EligibleCount() != 1 ||
			!strings.HasSuffix(s.Queue[0], pacing) ||
			!strings.HasPrefix(s.Releases[0].Outlook,
				row.Name+" in progress. 1 device eligible, queued behind it. Pauses total ")) {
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
	f.expect("Waiting for nb to collect its update", "then is rescheduled. Nothing else eligible: Quiet hour (1).")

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
	s := f.expect("Canceling the unused schedule for nb", "A mains device is eligible. Cancel requested 09:00 UTC, "+
		"repeated every minute until confirmed. nb is rescheduled at least 1 h later.")
	if s.Queue[0] != "na · firmware 1 → 2" ||
		s.Devices[1].Reasons[0] != "Next in line: starts once the schedule for nb is canceled" {
		t.Fatal(s)
	}
	j.Response("unschedule", "busy", "t1", f.now)
	f.expect("Canceling the unused schedule for nb", "1 h later. Last request refused: busy.")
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
		"|Mains device ready; asked Zigbee2MQTT to cancel the schedule (2 times)",
		"|Schedule canceled for a mains device")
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
	if !strings.HasSuffix(s.Detail, "then is rescheduled. Nothing else eligible: Quiet hour (1).") ||
		s.Releases[0].Outlook != "nb in progress. None eligible: Quiet hour (1). Pauses total at least 24 h." {
		t.Fatal(s)
	}
	b.Vendor = "Other"
	f.j.Active.Release = b.Key()
	const timed = ": Quiet hour (1). Earliest: na at 08:30 UTC (in 30 min)."
	s = f.expect(headline, "then is rescheduled. Nothing else eligible"+timed)
	if s.Releases[0].Outlook != "None eligible"+timed || s.Releases[1].Outlook != "nb in progress." {
		t.Fatal(s.Releases)
	}
	a.Online = false
	s = f.expect(headline, "then is rescheduled. Nothing else eligible: Offline (1).")
	if s.Releases[0].Outlook != "None eligible: Offline (1)." {
		t.Fatal(s.Releases)
	}
	a.Supported = false
	if s = f.status(); !strings.HasSuffix(s.Detail, "then is rescheduled.") || len(s.Releases) != 1 {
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

func TestTransferProgress(t *testing.T) {
	t.Parallel()
	d := Observation{Phase: updating}
	if d.transferPercent() != nil {
		t.Fatal("missing progress shown as zero")
	}
	for _, value := range []float64{-1, 0, 22.37, 100, 101} {
		d.Progress = fmt.Sprintf("%.1f%%", value)
		d.transferred = value
		got := d.transferPercent()
		if value < 0 || value > 100 {
			if got != nil {
				t.Fatal(value)
			}
		} else if got == nil || *got != value {
			t.Fatal(value)
		}
	}
}

func TestIdleOutlook(t *testing.T) {
	t.Parallel()
	f := newOutlookFixture(t)
	m, a, b, now := &f.m, f.a, f.b, f.now
	a.Phase, a.Available, a.Progress, a.transferred = updating, false, "42.0%", 42
	s := f.expect("Waiting for na's update", "Nothing starts until untracked updates finish or are unscheduled in "+
		"Zigbee2MQTT.")
	if s.Waiting[0] != "na · updating 42.0%, untracked" || s.Devices[0].Eligibility != "Updating" ||
		s.Devices[0].Transfer == nil || *s.Devices[0].Transfer != 42 {
		t.Fatal(s)
	}
	a.Phase, b.Reported, b.Online = scheduled, false, false
	s = f.expect("Waiting for 2 devices", "Nothing starts until every OTA-capable device reports and untracked updates "+
		"finish or are unscheduled in Zigbee2MQTT.")
	if !slices.Equal(s.Waiting, []string{
		"na · scheduled, untracked",
		"nb · no report, offline or unconfirmed",
	}) || s.Devices[0].Transfer != nil || s.Devices[0].Reasons[0] != "scheduled · blocks every other update" ||
		s.Devices[1].Reasons[0] != "no report yet · blocks every update" ||
		s.Devices[1].Eligibility != "No report" {
		t.Fatal(s)
	}
	a.Phase, a.Available = available, true
	for i := range 8 {
		f.add(fmt.Sprint("c", i), battery).Reported = false
	}
	f.view.Mode = "observe"
	s = f.expect("Waiting for 9 devices to report", "Nothing starts until every OTA-capable device reports. Observe "+
		"mode starts nothing.")
	if len(s.Waiting) != 8 || s.WaitingMore != 1 || s.Devices[9].Name != "na" {
		t.Fatal(s)
	}
	f.view.Mode = applyMode
	for i := range 8 {
		delete(m.Devices, fmt.Sprint("c", i))
	}

	b.Reported, b.Online = true, true
	a.QuietSince, b.QuietSince = now.Add(-30*time.Minute), now.Add(-10*time.Minute)
	s = f.expect("Earliest update: 08:30 UTC (in 30 min)", "First: na. Any use restarts its quiet hour.")
	row := s.Devices[0]
	if row.Next != "08:30 UTC (in 30 min)" || row.Reasons[0] != "needs one quiet hour until "+row.Next {
		t.Fatal(s)
	}
	a.Online, b.Online = false, false
	f.expect("No device can be updated yet", "Blocked with no end time: Offline (2).")
	a.Available, b.Available = false, false
	if s = f.expect("No updates available", ""); s.Detail != "" {
		t.Fatal(s.Detail)
	}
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
		"|Asked Zigbee2MQTT to schedule firmware 2", "|Schedule accepted",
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
		"Held for review." {
		t.Fatal(s)
	}
	j.Releases[a.Key()] = &Release{Recovered: map[string]bool{"z": true}, Last: now}
	release := f.status().Releases[0]
	if release.Verified != 1 || release.Pending != 2 || release.Total() != 3 ||
		release.Outlook != "Observing until 2026-12-05 08:00 UTC (in 24 h). Pauses total at least 36 h." {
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
	d.Offline = true
	stale(sent)
	tick()
	if j.Active != nil || len(j.Releases) != 0 || !j.Cooldowns["x"].After(now) {
		t.Fatal("uninstalled firmware held the release", j)
	}
	clear(j.Cooldowns)
	d.Offline = false
	stale(updating)
	tick()
	if j.Active != nil || len(j.Releases) != 0 || !j.Cooldowns["x"].After(now) {
		t.Fatal("transfer on an online device held the release", j)
	}
	clear(j.Cooldowns)
	for _, tc := range []struct {
		stage, reason string
		offline       bool
		phase         string
	}{
		{updating, "offline since its transfer", true, ""},
		{updating, "offline since its transfer", true, updating},
		{recovering, "offline since installing", true, ""},
		{recovering, "no report since installing", false, ""},
	} {
		d.Offline, d.Phase = tc.offline, tc.phase
		stale(tc.stage)
		tick()
		if hold := j.Releases["firmware"].Hold; j.Active != nil || hold != "x: "+tc.reason {
			t.Fatal(tc, hold)
		}
		delete(j.Releases, "firmware")
	}
	d.Offline, d.Phase = false, ""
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
	if j.Active != nil || len(j.Releases) != 0 ||
		j.History[len(j.History)-1].Text != "Left the inventory during its update; not verified" {
		t.Fatal("removal held the release", j)
	}
	before := *d
	d.Phase = updating
	j.Report(&m, d, before, report, now)
	if a := j.attempt(d.Address); j.Active != nil || a == nil || a.Owned {
		t.Fatal("missed manual start")
	}
	before.Phase = updating
	d.Phase = available
	j.Report(&m, d, before, report, now)
	if len(j.attempts()) != 0 {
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
	j.Tick(&m, now.Add(settleDelay), "tx")
	d.LastSeen = now.Add(settleDelay + time.Second)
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
	j.Active.ExpectedRestore = previous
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
	if len(j.attempts()) != 0 {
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

func TestUncertainRecovery(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	d := &Observation{
		Name: "sconce", Address: "a", Vendor: "Example", Model: "P", Installed: 1, Target: 2,
		Supported: true, Online: true, Reported: true, PowerSource: "Mains (single phase)",
		Actuator: true, RestoreProperty: "power_on_behavior", Restore: previous, Output: "OFF", Phase: updating,
	}
	m := Mesh{Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"a": d}}
	readback := ReportEvent{Fields: map[string]any{stateField: "OFF", d.RestoreProperty: previous}}
	installed := func(j *Journal, output, restore string) {
		t.Helper()
		before := *d
		d.Installed, d.Phase, d.Output, d.Restore = 2, idle, output, restore
		d.LastSeen = now
		j.Report(&m, d, before, readback, now)
		if j.Active.Stage != recovering || !j.Active.Since.Equal(now) {
			t.Fatal(j.Active)
		}
		now = now.Add(time.Minute)
		if req := j.Tick(&m, now, "tx"); req == nil || req.Topic != "a/get" {
			t.Fatal(req)
		}
		now = now.Add(time.Second)
		d.LastSeen = now
		j.Report(&m, d, *d, readback, now)
	}
	start := func() *Journal {
		j := new(NewJournal())
		d.Installed, d.Phase = 1, updating
		j.Active = &Attempt{
			Address: "a", Release: d.Key(), Stage: updating, Expected: "OFF", ExpectedRestore: previous, Target: 2,
			Started: now, Since: now, Owned: true,
		}
		j.Active.gap(now)
		if !j.Active.Uncertain || !j.Active.Since.Equal(now) {
			t.Fatal(j.Active)
		}
		return j
	}

	j := start()
	installed(j, "OFF", previous)
	if j.Active != nil || !j.Releases[d.Key()].Recovered["a"] || j.History[len(j.History)-1].Text !=
		"Verified on firmware 2; output OFF not compared because the intended output is unknown" {
		t.Fatal(j.Releases, j.History)
	}

	j = start()
	installed(j, "ON", previous)
	if j.Active != nil || j.Releases[d.Key()].Hold != "" || !j.Releases[d.Key()].Recovered["a"] {
		t.Fatal("unknown intent held the release", j.Releases)
	}

	j = start()
	installed(j, "OFF", "on")
	if j.Active != nil || j.Releases[d.Key()].Hold != "a: expected restore previous, observed on" {
		t.Fatal("restore mismatch verified", j.Releases)
	}

	j = new(NewJournal())
	d.Output, d.Restore = "OFF", previous
	since := now.Add(-59 * time.Minute)
	j.Active = &Attempt{
		Address: "a", Release: d.Key(), Stage: recovering, Expected: "OFF", ExpectedRestore: previous, Target: 2,
		Since: since, ReadAt: now.Add(-time.Second), ReadState: true, ReadRestore: true, Owned: true,
	}
	j.Active.gap(now)
	if a := j.Active; !a.Since.Equal(now) || !a.ReadAt.IsZero() || a.ReadState || a.ReadRestore {
		t.Fatal(a)
	}
	d.LastSeen = now.Add(time.Second)
	j.Report(&m, d, *d, ReportEvent{Fields: map[string]any{stateField: "OFF"}}, d.LastSeen)
	if j.Active == nil {
		t.Fatal("verified on readback from before the gap")
	}
	now = now.Add(30 * time.Minute)
	if req := j.Tick(&m, now, "tx"); j.Active == nil || req == nil || req.Topic != "a/get" {
		t.Fatal("unobserved time counted against recovery", j.Releases)
	}
	now = now.Add(30 * time.Minute)
	if j.Tick(&m, now, "tx"); j.Active != nil || j.Releases[d.Key()].Hold != "a: no reply to the state and restore read" {
		t.Fatal(j.Releases)
	}
}

func TestHoldPolicy(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	d := &Observation{
		Name: "lamp", Address: "a", Vendor: "Example", Model: "P", Installed: 1, Target: 2,
		Supported: true, Online: true, Reported: true, PowerSource: "Mains (single phase)",
		Actuator: true, RestoreProperty: "power_on_behavior", Restore: previous, Output: "OFF", Phase: updating,
	}
	m := Mesh{
		Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"a": d},
		routes: map[string][]string{"a": {"a"}},
	}
	readback := ReportEvent{Fields: map[string]any{stateField: "OFF", d.RestoreProperty: previous}}
	key := d.Key()
	attempt := func(stage string) *Journal {
		j := new(NewJournal())
		j.Active = &Attempt{
			Address: "a", Release: key, Stage: stage, Expected: "OFF", ExpectedRestore: previous, Target: 2,
			Since: now, Owned: true,
		}
		return j
	}

	j := attempt(updating)
	before := *d
	d.Installed, d.Target, d.Phase = 2, 3, available
	j.Report(&m, d, before, readback, now)
	if j.Active.Stage != recovering {
		t.Fatal("newer release hid the installed target", j.Active)
	}
	now = now.Add(time.Minute)
	if req := j.Tick(&m, now, "tx"); req == nil || req.Topic != "a/get" {
		t.Fatal(req)
	}
	j.UserCommand(&m, "a/set", map[string]any{stateField: "OFF"}, now)
	if a := j.Active; !a.ReadAt.IsZero() || a.ReadState || a.ReadRestore {
		t.Fatal("command kept a read sent before it", a)
	}
	now = now.Add(time.Second)
	d.LastSeen = now
	j.Report(&m, d, *d, readback, now)
	if j.Active == nil {
		t.Fatal("verified on a read sent before the command")
	}
	now = now.Add(time.Second)
	if req := j.Tick(&m, now, "tx"); req == nil || req.Topic != "a/get" {
		t.Fatal("no fresh read after the command", req)
	}
	now = now.Add(time.Second)
	d.LastSeen = now
	j.Report(&m, d, *d, readback, now)
	if j.Active != nil || !j.Releases[key].Recovered["a"] {
		t.Fatal(j.Releases)
	}

	for _, tc := range []struct {
		reason         string
		installed      uint32
		online, report bool
		actuator       bool
	}{
		{"reports firmware 1, not 2", 1, true, true, true},
		{"not verified by the recovery deadline", 2, false, true, false},
	} {
		d.Installed, d.Phase, d.Online, d.Actuator = tc.installed, idle, tc.online, tc.actuator
		j = attempt(recovering)
		d.LastSeen = now.Add(time.Second)
		if j.Tick(&m, now.Add(time.Hour), "tx"); j.Releases[key].Hold != "a: "+tc.reason {
			t.Fatal(tc, j.Releases)
		}
	}

	d.Online, d.Actuator = true, true
	j = attempt(recovering)
	j.Tick(&m, now.Add(settleDelay), "tx")
	j.UserCommand(&m, "a/set", map[string]any{"brightness": float64(10)}, now)
	if a := j.Active; a.ReadAt.IsZero() || !a.Uncertain {
		t.Fatal("ambiguous command restarted the read", a)
	}

	for _, tc := range []struct {
		output, restore, property, after string
	}{
		{"", "", "", ""},
		{"OFF", "on", "power_on_behavior", "on"},
	} {
		j = new(NewJournal())
		d.Installed, d.Target, d.Phase, d.Output, d.Restore, d.RestoreProperty = 1, 2, available, tc.output,
			tc.restore, tc.property
		d.Available = true
		before := *d
		d.Phase = updating
		j.Report(&m, d, before, ReportEvent{Fields: map[string]any{}}, now)
		d.Installed, d.Phase, d.Restore = 2, idle, tc.after
		j.Report(&m, d, before, ReportEvent{Fields: map[string]any{}}, now)
		now = now.Add(time.Minute)
		req := j.Tick(&m, now, "tx")
		if (req != nil) != (tc.property != "") {
			t.Fatal("read without anything to compare", tc, req)
		}
		now = now.Add(time.Second)
		d.LastSeen = now
		fields := map[string]any{"linkquality": float64(1)}
		if tc.property != "" {
			fields = map[string]any{stateField: tc.output, tc.property: tc.after}
		}
		j.Report(&m, d, *d, ReportEvent{Fields: fields}, now)
		if r := j.Releases[before.Key()]; len(j.attempts()) != 0 || r == nil || r.Hold != "" || !r.Recovered["a"] {
			t.Fatal("manual update without a known restore setting held", tc, j.Releases, j.Outside)
		}
	}
}

func TestOutsideUpdateLiftsOwnHold(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	for _, tc := range []struct {
		holder string
		lifted bool
	}{
		{"a", true},
		{"b", false},
	} {
		d := &Observation{
			Name: "sensor", Address: "a", Vendor: "Example", Model: "P", Installed: 1, Target: 2,
			Supported: true, Available: true, Online: true, Reported: true, PowerSource: battery, Phase: available,
		}
		m := Mesh{
			Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"a": d},
			routes: map[string][]string{"a": {"a"}},
		}
		j := new(NewJournal())
		hold := tc.holder + ": reports firmware 1, not 2"
		j.Releases[d.Key()] = &Release{Hold: hold}
		before := *d
		d.Phase = updating
		j.Report(&m, d, before, ReportEvent{Fields: map[string]any{}}, now)
		d.Installed, d.Phase = 2, idle
		j.Report(&m, d, before, ReportEvent{Fields: map[string]any{}}, now)
		d.LastSeen = now.Add(time.Second)
		j.Report(&m, d, *d, ReportEvent{Fields: map[string]any{"linkquality": float64(1)}}, d.LastSeen)
		r := j.Releases[before.Key()]
		if len(j.attempts()) != 0 || !r.Recovered["a"] {
			t.Fatal("outside update not verified", tc, j.Outside, r)
		}
		text := j.History[len(j.History)-1].Text
		if tc.lifted && (r.Hold != "" || text != "Verified on firmware 2; lifted hold: reports firmware 1, not 2") ||
			!tc.lifted && (r.Hold != hold || text != "Verified on firmware 2") {
			t.Fatal(tc, r.Hold, text)
		}
	}
}

func TestOutsideUpdatesDuringOwnAttempt(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	device := func(addr, model, power string) *Observation {
		return &Observation{
			Name: addr, Address: addr, Vendor: "Example", Model: model, Installed: 1, Target: 2,
			Supported: true, Available: true, Online: true, Reported: true, PowerSource: power, Phase: available,
			QuietSince: now.Add(-2 * time.Hour),
		}
	}
	a, b, c, e := device("a", "P", battery), device("b", "Q", "Mains"), device("c", "R", "Mains"),
		device("e", "P", "Mains")
	a.Phase = scheduled
	m := Mesh{
		Online: true, inventory: []entry{}, groups: []group{},
		Devices: map[string]*Observation{"a": a, "b": b, "c": c, "e": e},
		routes:  map[string][]string{"a": {"a"}, "b": {"b"}, "c": {"c"}, "e": {"e"}},
	}
	j := new(NewJournal())
	own := &Attempt{
		Address: "a", Release: a.Key(), Stage: scheduled, Target: 2, Owned: true,
		Started: now.Add(-2 * time.Hour), Since: now.Add(-2 * time.Hour), ReadAt: now.Add(-2 * time.Hour),
	}
	j.Active = own
	j.Releases[b.Key()] = &Release{Hold: "b: reports firmware 1, not 2"}
	for _, d := range []*Observation{b, e} {
		before := *d
		d.Phase = updating
		j.Report(&m, d, before, ReportEvent{Fields: map[string]any{}}, now)
		d.Installed, d.Phase = 2, idle
		j.Report(&m, d, before, ReportEvent{Fields: map[string]any{}}, now)
	}
	if j.Active != own || len(j.Outside) != 2 || j.Outside["b"].Stage != recovering || j.Outside["e"].Owned {
		t.Fatal("outside updates not tracked during Zota's own", j.Active, j.Outside)
	}
	if req := j.Tick(&m, now, "tx"); req != nil || own.Stage != scheduled {
		t.Fatal("schedule yielded while outside updates were unverified", req)
	}
	s := j.Snapshot(&m, View{Mode: applyMode, Synced: true}, now)
	if len(s.Attempts) != 3 || !strings.HasSuffix(s.Detail, "Also following b (verifying), e (verifying).") ||
		s.Releases[0].Outlook != "a, e in progress." || s.Releases[1].Outlook != "Held for review." ||
		s.Decision != "Waiting for a to collect its update" {
		t.Fatal(s.Attempts, s.Detail, s.Releases)
	}
	for _, row := range s.Devices[:3] {
		if row.Name != "a" && row.Eligibility != "Verifying" {
			t.Fatal(row)
		}
	}
	if strings.Contains(s.Detail, "Yields") || s.Devices[3].Reasons[0] != "Next in line: waiting for a, b, e" {
		t.Fatal(s.Detail, s.Devices[3])
	}
	j.UserCommand(&m, "b/set", map[string]any{stateField: "on"}, now)
	if j.Outside["b"].Expected != "ON" || j.Outside["e"].Expected != "" || own.Expected != "" {
		t.Fatal("command not tracked for its device's outside update", j.Outside["b"], j.Outside["e"], own)
	}
	for _, d := range []*Observation{e, b} {
		d.LastSeen = now.Add(time.Second)
		j.Report(&m, d, *d, ReportEvent{Fields: map[string]any{"linkquality": float64(1)}}, d.LastSeen)
	}
	if len(j.Outside) != 0 || j.Releases[b.Key()].Hold != "" || !j.Releases[b.Key()].Recovered["b"] ||
		!j.Releases[e.Key()].Recovered["e"] {
		t.Fatal("outside updates not verified", j.Outside, j.Releases)
	}
	if req := j.Tick(&m, now.Add(2*time.Second), "tx"); req == nil || req.Topic != otaPath+"unschedule" || !own.Yield {
		t.Fatal("schedule did not yield once outside updates were verified", req)
	}
}

func TestPausesFollowUpdatesInProgress(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	for _, tc := range []struct {
		devices, working int
		outlook, pacing  string
	}{
		{3, 2, "a, b in progress. 1 device eligible, queued behind them. Pauses total at least 12 h.", "at least 12 h"},
		{4, 3, "a, b, c in progress. 1 device eligible, queued behind them. Pauses total at least 6 h.", "at least 6 h"},
		{2, 2, "a, b in progress.", ""},
	} {
		m := Mesh{
			Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{},
			routes: map[string][]string{},
		}
		j := new(NewJournal())
		for i := range tc.devices {
			addr := string(rune('a' + i))
			d := &Observation{
				Name: addr, Address: addr, Vendor: "Example", Model: "P", Installed: 1, Target: 2,
				Supported: true, Available: true, Online: true, Reported: true, PowerSource: "Mains", Phase: available,
				QuietSince: now.Add(-2 * time.Hour),
			}
			m.Devices[addr], m.routes[addr] = d, []string{addr}
			if i < tc.working {
				before := *d
				d.Phase = updating
				j.Report(&m, d, before, ReportEvent{Fields: map[string]any{}}, now)
			}
		}
		s := j.Snapshot(&m, View{Mode: applyMode, Synced: true}, now)
		if len(s.Attempts) != tc.working || s.Releases[0].Outlook != tc.outlook ||
			len(s.Queue) != tc.devices-tc.working || tc.pacing != "" && !strings.Contains(s.Queue[0], tc.pacing+" after") {
			t.Fatal(tc, s.Attempts, s.Releases, s.Queue)
		}
	}
}

func TestOutsideAttemptsProgressBesideOwn(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	a, b := &Observation{
		Name: "a", Address: "a", Vendor: "Example", Model: "P", Installed: 1, Target: 2, Supported: true,
		Available: true, Online: true, Reported: true, PowerSource: "Mains", Phase: updating,
	}, &Observation{
		Name: "b", Address: "b", Vendor: "Example", Model: "Q", Installed: 2, Target: 2, Supported: true,
		Online: true, Reported: true, PowerSource: "Mains", Phase: idle,
	}
	m := Mesh{
		Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"a": a, "b": b},
		routes: map[string][]string{"a": {"a"}, "b": {"b"}},
	}
	j := new(NewJournal())
	own := &Attempt{Address: "a", Release: a.Key(), Stage: updating, Target: 2, Owned: true, Since: now}
	j.Active = own
	j.Outside = map[string]*Attempt{
		"b": {Address: "b", Release: b.Key(), Stage: recovering, Target: 2, Since: now.Add(-2 * time.Hour)},
		"c": {Address: "c", Release: "gone", Stage: recovering, Target: 2, Since: now.Add(-49 * time.Hour)},
	}
	if req := j.Tick(&m, now, "tx"); req != nil {
		t.Fatal(req)
	}
	if j.Active != own || len(j.Outside) != 0 || j.Releases[b.Key()].Hold != "b: no report since installing" ||
		!strings.Contains(j.History[len(j.History)-1].Text, "Left the inventory") {
		t.Fatal("outside attempts did not run beside Zota's own", j.Active, j.Outside, j.Releases, j.History)
	}
}

func TestHoldFromSeveralDevicesIsNotLifted(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	device := func(addr string) *Observation {
		return &Observation{
			Name: addr, Address: addr, Vendor: "Example", Model: "P", Installed: 1, Target: 2,
			Supported: true, Available: true, Online: true, Reported: true, PowerSource: "Mains", Phase: available,
			QuietSince: now.Add(-2 * time.Hour),
		}
	}
	a, b := device("a"), device("b")
	m := Mesh{
		Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"a": a, "b": b},
		routes: map[string][]string{"a": {"a"}, "b": {"b"}},
	}
	j := new(NewJournal())
	key := a.Key()
	j.Releases[key] = &Release{Hold: "a: reports firmware 1, not 2"}
	update := func(at time.Time) {
		before := *b
		b.Phase = updating
		j.Report(&m, b, before, ReportEvent{Fields: map[string]any{}}, at)
		b.Installed, b.Phase = 2, idle
		j.Report(&m, b, before, ReportEvent{Fields: map[string]any{}}, at)
	}
	update(now)
	j.Tick(&m, now.Add(2*time.Hour), "tx")
	r := j.Releases[key]
	if r.Hold != "b: no report since installing" || !r.Shared {
		t.Fatal("second device's hold not recorded as shared", r)
	}
	b.Installed, b.Phase = 1, available
	later := now.Add(3 * time.Hour)
	update(later)
	b.LastSeen = later.Add(time.Second)
	j.Report(&m, b, *b, ReportEvent{Fields: map[string]any{"linkquality": float64(1)}}, b.LastSeen)
	if len(j.attempts()) != 0 || r.Hold != "b: no report since installing" || !r.Recovered["b"] ||
		j.History[len(j.History)-1].Text != "Verified on firmware 2" {
		t.Fatal("one device's recovery lifted a hold two devices caused", r, j.History)
	}
}

func TestPreflightGivesWayToOutsideUpdate(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	device := func(addr, model string) *Observation {
		return &Observation{
			Name: addr, Address: addr, Vendor: "Example", Model: model, Installed: 1, Target: 2,
			Supported: true, Available: true, Online: true, Reported: true, PowerSource: "Mains", Phase: available,
			Actuator: true, Output: "OFF", Restore: previous, RestoreProperty: "power_on_behavior",
			QuietSince: now.Add(-2 * time.Hour),
		}
	}
	a, b := device("a", "P"), device("b", "Q")
	b.QuietSince = now
	m := Mesh{
		Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"a": a, "b": b},
		routes: map[string][]string{"a": {"a"}, "b": {"b"}},
	}
	j := new(NewJournal())
	if req := j.Tick(&m, now, "tx"); req == nil || req.Topic != "a/get" {
		t.Fatal(req)
	}
	before := *b
	b.Installed, b.Phase = 2, idle
	j.Report(&m, b, before, ReportEvent{Fields: map[string]any{}}, now)
	if j.Outside["b"] == nil || j.Outside["b"].Stage != recovering {
		t.Fatal("outside update not tracked during preflight", j.Outside)
	}
	now = now.Add(time.Second)
	a.LastSeen = now
	fields := map[string]any{stateField: "OFF", a.RestoreProperty: previous}
	if req := j.Report(&m, a, *a, ReportEvent{Fields: fields}, now); req != nil || j.Active != nil || len(j.Outside) != 1 {
		t.Fatal("update requested while an outside update was unverified", req, j.attempts())
	}
}

func TestHeldReleaseCancelsOwnSchedule(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	d := &Observation{
		Name: "sensor", Address: "s", Vendor: "Example", Model: "P", Installed: 1, Target: 2,
		Supported: true, Available: true, Online: true, Reported: true, PowerSource: battery, Phase: scheduled,
	}
	m := Mesh{
		Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"s": d},
		routes: map[string][]string{"s": {"s"}},
	}
	j := new(NewJournal())
	j.Active = &Attempt{
		Address: "s", Release: d.Key(), Stage: scheduled, Target: 2, Owned: true, Started: now, Since: now,
	}
	if req := j.Tick(&m, now, "tx"); req != nil {
		t.Fatal("unheld schedule canceled", req)
	}
	j.Releases[d.Key()] = &Release{Hold: "b: offline since installing"}
	req := j.Tick(&m, now, "tx")
	if req == nil || req.Topic != otaPath+"unschedule" || j.Active.Stage != canceling || j.Active.Stop != "release held" {
		t.Fatal("held release kept the schedule", req, j.Active)
	}
	if s := j.Snapshot(&m, View{Mode: applyMode, Synced: true}, now); s.Decision != "Canceling the schedule for sensor" ||
		!strings.HasPrefix(s.Detail, "Stopping: release held. Cancel requested") {
		t.Fatal(s.Decision, s.Detail)
	}
	if j.Tick(&m, now.Add(time.Second), "tx") != nil {
		t.Fatal("cancel repeated within a minute")
	}
	j.Response("unschedule", "ok", "tx", now)
	if j.Active != nil || !j.Cooldowns["s"].IsZero() ||
		j.History[len(j.History)-1].Text != "Schedule canceled: release held" {
		t.Fatal(j.Active, j.Cooldowns, j.History)
	}
}

func TestScheduleCancelRepeatsAfterHoldLifts(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	d := &Observation{
		Name: "sensor", Address: "s", Vendor: "Example", Model: "P", Installed: 1, Target: 2,
		Supported: true, Available: true, Online: true, Reported: true, PowerSource: battery, Phase: scheduled,
	}
	m := Mesh{
		Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"s": d},
		routes: map[string][]string{"s": {"s"}},
	}
	j := new(NewJournal())
	j.Active = &Attempt{
		Address: "s", Release: d.Key(), Stage: scheduled, Target: 2, Owned: true, Started: now, Since: now,
	}
	j.Releases[d.Key()] = &Release{Hold: "b: offline since installing"}
	if req := j.Tick(&m, now, "tx"); req == nil || req.Topic != otaPath+"unschedule" {
		t.Fatal("held release kept the schedule", req)
	}
	j.Response("unschedule", "error", "tx", now)
	j.Releases[d.Key()].Hold = ""
	now = now.Add(time.Minute)
	if req := j.Tick(&m, now, "again"); req == nil || req.Topic != otaPath+"unschedule" || j.Active.Stage != canceling {
		t.Fatal("refused cancellation not repeated once the hold lifted", req, j.Active)
	}
	j.Response("unschedule", "ok", "again", now)
	if j.Active != nil || !j.Cooldowns["s"].IsZero() {
		t.Fatal(j.Active, j.Cooldowns)
	}
}

func TestRecoveryReadWaitsToSettle(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	d := &Observation{
		Name: "dimmer", Address: "a", Vendor: "Example", Model: "P", Installed: 2, Target: 2, Phase: idle,
		Supported: true, Online: true, Reported: true, PowerSource: "Mains", Actuator: true, Output: "OFF",
		RestoreProperty: "power_on_behavior", Restore: previous,
	}
	m := Mesh{
		Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"a": d},
		routes: map[string][]string{"a": {"a"}},
	}
	j := new(NewJournal())
	j.Active = &Attempt{
		Address: "a", Release: d.Key(), Stage: recovering, Expected: "OFF", ExpectedRestore: previous, Target: 2,
		Since: now, Owned: true,
	}
	if req := j.Tick(&m, now.Add(settleDelay-time.Second), "tx"); req != nil {
		t.Fatal("read before the device settled", req)
	}
	d.LastSeen = now
	if j.Report(&m, d, *d, ReportEvent{Fields: map[string]any{stateField: "OFF"}}, now); j.Active == nil {
		t.Fatal("verified on a report from before the installation")
	}
	if req := j.Tick(&m, now.Add(settleDelay), "tx"); req == nil || req.Topic != "a/get" {
		t.Fatal("no read after the device settled", req)
	}
}

func TestAbortOnUse(t *testing.T) {
	t.Parallel()
	now := time.Unix(1750000000, 0)
	setup := func(stage string) (*Journal, *Mesh, *Observation) {
		d := &Observation{
			Name: "dimmer", Address: "a", Vendor: "Example", Model: "P", Installed: 1, Target: 2, Phase: updating,
			Supported: true, Online: true, Reported: true, PowerSource: "Mains", Actuator: true, Output: "OFF",
			RestoreProperty: "power_on_behavior", Restore: previous, transferred: 40,
		}
		m := &Mesh{
			Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"a": d},
			routes: map[string][]string{"a": {"a"}},
		}
		j := new(NewJournal())
		j.Active = &Attempt{
			Address: "a", Release: d.Key(), Stage: stage, Expected: "OFF", ExpectedRestore: previous, Target: 2,
			Started: now.Add(-time.Minute), Since: now.Add(-time.Minute), Transaction: "tx", Owned: true,
		}
		return j, m, d
	}
	abort := func(j *Journal, m *Mesh, reason string) {
		t.Helper()
		req := j.Tick(m, now, "next")
		if req == nil || req.Topic != otaPath+"update/abort" || req.Body["transaction"] != "tx" ||
			j.Active.Stage != aborting || j.Active.Stop != reason {
			t.Fatal("no abort", req, j.Active)
		}
		if j.Tick(m, now.Add(time.Minute), "later") != nil {
			t.Fatal("abort repeated")
		}
	}
	ended := func(j *Journal, reason string) {
		t.Helper()
		last := j.History[len(j.History)-1]
		if j.Active != nil || len(j.Cooldowns) != 0 || last.Kind != deferred || last.Text != "Transfer aborted: "+reason {
			t.Fatal(j.Active, j.Cooldowns, last)
		}
	}

	j, m, d := setup(updating)
	if j.Tick(m, now, "next") != nil {
		t.Fatal("unused device aborted")
	}
	d.lastUse = now
	abort(j, m, "device used")
	if s := j.Snapshot(m, View{Mode: applyMode, Synced: true}, now); s.Decision != "Aborting the update of dimmer" ||
		!strings.HasPrefix(s.Detail, "Stopping: device used. Abort requested") || s.Devices[0].Eligibility != "Aborting" {
		t.Fatal(s.Decision, s.Detail, s.Devices[0])
	}
	before := *d
	d.Phase = available
	j.Report(m, d, before, ReportEvent{Fields: map[string]any{}}, now)
	ended(j, "device used")

	j, m, d = setup(updating)
	d.lastUse = now
	abort(j, m, "device used")
	j.Response("update", "OTA update of 'dimmer' failed (OTA for device a was aborted)", "tx", now)
	ended(j, "device used")

	j, m, d = setup(updating)
	d.lastUse = now
	abort(j, m, "device used")
	j.Response("update", "ok", "tx", now)
	if a := j.Active; a == nil || a.Stage != recovering || a.Stop != "" || !a.ReadAt.IsZero() {
		t.Fatal("abort that came too late stopped verification or counted as the readback", a)
	}

	j, m, d = setup(updating)
	d.lastUse = now
	abort(j, m, "device used")
	d.Phase, d.transferred = available, 0
	if j.Tick(m, now.Add(time.Second), "later") != nil {
		t.Fatal("request after the transfer ended")
	}
	ended(j, "device used")

	j, m, d = setup(sent)
	d.Phase, d.lastUse = available, now
	if j.Tick(m, now, "next") != nil || j.Active.Stop != "device used" {
		t.Fatal("abort sent before the transfer began", j.Active)
	}
	if s := j.Snapshot(m, View{Mode: applyMode, Synced: true}, now); !strings.HasSuffix(s.Detail,
		"Stopping: device used; aborts while blocks are still transferring.") {
		t.Fatal(s.Detail)
	}
	before = *d
	d.Phase = updating
	j.Report(m, d, before, ReportEvent{Fields: map[string]any{}}, now)
	if j.Active.Stage != updating || j.Active.Stop != "device used" {
		t.Fatal(j.Active)
	}
	abort(j, m, "device used")

	j, m, d = setup(updating)
	d.lastUse, d.transferred = now, 100
	if j.Tick(m, now, "next") != nil || j.Active.Stage != updating {
		t.Fatal("abort sent after the transfer finished", j.Active)
	}

	j, m, _ = setup(updating)
	j.Releases[j.Active.Release] = &Release{Hold: "b: offline since installing"}
	abort(j, m, "release held")

	j, m, d = setup(updating)
	j.Active.Owned = false
	d.lastUse = now
	if j.Tick(m, now, "next") != nil || j.Active.Stop != "" {
		t.Fatal("aborted an update started outside Zota", j.Active)
	}
}

func TestLowercaseCommand(t *testing.T) {
	t.Parallel()
	m := Mesh{routes: map[string][]string{"a": {"a"}}}
	j := NewJournal()
	j.Active = &Attempt{Address: "a", Stage: updating, Expected: "ON", Uncertain: true}
	j.UserCommand(&m, "a/set", map[string]any{stateField: "off"}, time.Unix(1750000000, 0))
	if j.Active.Expected != "OFF" || j.Active.Uncertain {
		t.Fatal("lowercase command read as ambiguous", j.Active)
	}
}
