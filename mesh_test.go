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

const catalog = `[{"type":"Coordinator"},{"friendly_name":"exhibit/prism","ieee_address":"a","power_source":"Mains",
"definition":{"vendor":"Example","model":"P1","supports_ota":true,"exposes":[{"type":"switch"},
{"type":"enum","property":"power_on_behavior"}]}},{"friendly_name":"wand","ieee_address":"b","power_source":"Battery",
"definition":{"exposes":[{"property":"state_left"}]},
"endpoints":{"1":{"bindings":[{"target":{"id":9}},{"target":{"ieee_address":"a"}}]}}}]`

const (
	groups = `[{"id":9,"friendly_name":"exhibit/all","members":[{"ieee_address":"a"}]}]`
	report = `{"state":"OFF","power_on_behavior":"previous","last_seen":"2020-01-01T00:00:00Z",
"power":0,"update":{"state":"available","installed_version":1,"latest_version":2}}`
)

func TestStandbySwitch(t *testing.T) {
	t.Parallel()
	var m Mesh
	j := NewJournal()
	now := time.Now()
	send := func(topic, data string) {
		t.Helper()
		if _, err := m.Receive(topic, []byte(data), false, now); err != nil {
			t.Fatal(err)
		}
	}
	send("bridge/devices", catalog)
	send("bridge/groups", groups)
	send("bridge/state", `{"state":"online"}`)
	d := m.Devices["a"]
	if d.Offline {
		t.Fatal("unreported availability read as offline")
	}
	send(d.Name+"/availability", `{"state":"offline"}`)
	if !d.Offline || d.Online {
		t.Fatal(d)
	}
	send(d.Name+"/availability", `{"state":"online"}`)
	if d.Offline || !d.Online {
		t.Fatal(d)
	}
	send(d.Name, report)
	send(d.Name, `{"state":"ON","power_on_behavior":"on","power":0.2}`)
	send(d.Name, `{"power":12,"update":{"state":"idle","installed_version":2,"latest_version":2}}`)
	rows := j.Snapshot(&m, View{Mode: "observe", Synced: true}, now).Devices
	row := rows[0]
	if row.Name != d.Name {
		row = rows[1]
	}
	for _, want := range []string{"Firmware up to date|", "load exceeds 0.5 W|", "needs one quiet hour until "} {
		if !strings.Contains(strings.Join(row.Reasons, "|"), want) {
			t.Fatal(row)
		}
	}
	if row.Output != "ON" || row.Load != "12 W" || row.Restore != "on" || row.Next != "" ||
		row.QuietCause != "Standby load changed" || row.UpdateAvailable || row.Eligibility != "Up to date" {
		t.Fatal(row)
	}
	if send(d.Name, `{"update":{"state":"idle","installed_version":1,"latest_version":2}}`); !d.Available {
		t.Fatal(d)
	}
	send(d.Name, `{"update":{"state":"available","installed_version":1,"latest_version":2}}`)
	for _, sample := range []struct{ value, reason string }{
		{"null", "standby power unknown"}, {"-1", "standby power unknown"}, {"0.501", "load exceeds 0.5 W"}, {"0.5", ""},
	} {
		send(d.Name, `{"power":`+sample.value+`}`)
		now = now.Add(time.Hour)
		if got := d.Reason(now, Release{}, time.Time{}); got != sample.reason {
			t.Fatalf("%s: %q", sample.value, got)
		}
	}
	send(d.Name, `{"power":100}`)
	send(d.Name, `{"power":0.2}`)
	if j.Tick(&m, now, "early") != nil {
		t.Fatal("high load did not reset standby interval")
	}
	now = now.Add(time.Hour)
	send(d.Name, `{"power":0.4}`)
	if top := j.Snapshot(&m, View{Mode: "observe", Synced: true}, now).Devices[0]; !top.UpdateAvailable ||
		top.Decision != eligibleStatus || top.Eligibility != "Eligible" || top.Load != "0.4 W" {
		t.Fatal(top)
	}
	manual := NewJournal()
	before := *d
	d.Phase = updating
	manual.Report(&m, d, before, ReportEvent{}, now)
	if manual.Active.ExpectedRestore != "on" {
		t.Fatal(manual)
	}
	d.Phase = available
	req := j.Tick(&m, now, "check")
	if req == nil || req.Topic != "a/get" || req.Body["power"] != "" {
		t.Fatal(req)
	}
	now = now.Add(time.Second)
	d.LastSeen = now
	evidence := ReportEvent{Fields: map[string]any{"state": "ON", d.RestoreProperty: "on"}}
	changed := *j.Active
	changed.Expected = "OFF"
	other := j
	other.Active = &changed
	if other.Report(&m, d, *d, evidence, now) != nil || other.Active != nil {
		t.Fatal("output changed during preflight")
	}
	if j.Report(&m, d, *d, evidence, now) != nil {
		t.Fatal("cached watts passed preflight")
	}
	evidence.Fields = map[string]any{"power": 0.4}
	if req = j.Report(&m, d, *d, evidence, now); req == nil || req.Topic != otaPath+"update" {
		t.Fatal(req)
	}
	j.Response("update", "ok", "check", now)
	d.Installed = d.Target
	d.Phase = idle
	j.Tick(&m, now, "read")
	now = now.Add(time.Second)
	d.LastSeen = now
	evidence.Fields = map[string]any{"state": "ON", d.RestoreProperty: "on"}
	j.Report(&m, d, *d, evidence, now)
	if j.Active != nil || !j.Releases[d.Key()].Recovered[d.Address] {
		t.Fatal("missing verified restore-on recovery")
	}
}

func TestMesh(t *testing.T) {
	t.Parallel()
	var m Mesh
	now := time.Unix(1750000000, 0)
	send := func(topic, payload string, retained bool) bool {
		t.Helper()
		replay, err := m.Receive(topic, []byte(payload), retained, now)
		if err != nil {
			t.Fatal(err)
		}
		return replay
	}
	for _, topic := range []string{"bridge/devices", "bridge/groups", "bridge/state"} {
		if _, err := m.Receive(topic, []byte("bad"), false, now); err == nil {
			t.Fatal(topic)
		}
	}
	for _, pair := range [][2]string{
		{"bridge/devices", catalog}, {"bridge/groups", groups}, {"bridge/state", `{"state":"online"}`},
	} {
		replay := send(pair[0], pair[1], true)
		if replay != (pair[0] == "bridge/state") || send(pair[0], pair[1], true) {
			t.Fatal(pair)
		}
	}
	if !slices.Contains(m.Topics(), "exhibit/all") || !m.Ready() {
		t.Fatal(m.Topics())
	}
	const name = "exhibit/prism"
	send(name+"/availability", `{"state":"online"}`, true)
	send(name, report, true)
	d := m.Devices["a"]
	if d.Reason(now.Add(time.Hour), Release{}, time.Time{}) != "" || d.Target != 2 || !d.standbyLoad() {
		t.Fatal(d)
	}
	baseline := d.QuietSince
	now = now.Add(time.Minute)
	for _, p := range [][2]string{
		{"exhibit/all/set", `{"color_temp":235,"transition":5}`},
		{"a/1/set/color_temp", "235"},
		{"a/set", `{"command":{"cluster":"lightingColorCtrl","command":"moveToColorTemp",
 "payload":{"colortemp":240,"optionsMask":1,"optionsOverride":1,"transtime":0}}}`},
		{name, `{"color_mode":"color_temp","color_temp":240,"color":{"x":0.4}}`},
	} {
		send(p[0], p[1], false)
		if !d.QuietSince.Equal(baseline) || !d.lastUse.IsZero() {
			t.Fatal(p)
		}
	}
	for _, p := range [][2]string{
		{"a/set", `{"color_temp":245,"transition":1}`},
		{"9/set", `{"color_temp":245,"brightness":10}`},
		{"a/set/color_temp", "bad"},
		{name, `{"color_mode":"xy","color":{"x":0.1}}`},
	} {
		now = now.Add(time.Minute)
		send(p[0], p[1], false)
		if !d.QuietSince.Equal(now) {
			t.Fatal(p)
		}
	}
	for _, topic := range []string{"exhibit/all/set", "9/set/state", "a/1/set", "exhibit/prism/set", "wand"} {
		now = now.Add(time.Hour)
		send(topic, `{"action":"press"}`, false)
		if !d.QuietSince.Equal(now) {
			t.Fatal(topic)
		}
	}
	now = now.Add(time.Minute)
	send("a/set", "OFF", true)
	send(name, `{"linkquality":90}`, false)
	send("unknown", "", false)
	send("a", "", false)
	if !m.Devices["b"].lastUse.Equal(now.Add(-time.Minute)) || d.QuietSince.Equal(now) {
		t.Fatal("telemetry reset timer")
	}
	send(name, `{"state":"ON"}`, false)
	if !d.lastUse.Equal(now) {
		t.Fatal("output change was not use")
	}
	now = now.Add(time.Minute)
	send(name, `{"power":12}`, false)
	if !d.lastUse.Equal(now) {
		t.Fatal("load change was not use")
	}
	for _, payload := range []string{"bad", `{"last_seen":"bad"}`} {
		if _, err := m.Receive(name, []byte(payload), false, now); err == nil {
			t.Fatal(payload)
		}
	}
	for _, invalid := range []string{"null", "-1", "0.5"} {
		send(name, `{"update":{"state":"available","installed_version":`+invalid+`,"latest_version":2}}`, false)
		if d.Available {
			t.Fatal("upgrade with unknown installed version")
		}
	}
	send(name, `{"update":{"state":"updating","progress":22.37}}`, false)
	if d.Progress == nil || *d.Progress != 22.37 || d.transferText() != " 22.4%" {
		t.Fatal(d.Progress)
	}
	for _, value := range []string{"-1", "101", "null"} {
		send(name, `{"update":{"state":"updating","progress":`+value+`}}`, false)
		if d.Progress != nil || d.transferText() != "" {
			t.Fatal(value)
		}
	}
	send(name, `{"update":{"state":"updating","progress":0}}`, false)
	if d.Progress == nil || *d.Progress != 0 {
		t.Fatal(d.Progress)
	}
	send(name, `{"update":{"state":"idle","progress":30}}`, false)
	if d.Progress != nil {
		t.Fatal(d.Progress)
	}
	send(name, `{"update":{"state":"updating","progress":100}}`, false)
	if d.Progress == nil || *d.Progress != 100 {
		t.Fatal(d.Progress)
	}
	send(name, "", true)
	if d.Available || d.Reported || d.Progress != nil {
		t.Fatal(d)
	}
	if _, valid := version(-1); valid || stringValue(nil) != "" {
		t.Fatal("invalid values")
	}
}
