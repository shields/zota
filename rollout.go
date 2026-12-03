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
	"bytes"
	"cmp"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	eligibleStatus = "eligible"
	idle           = "idle"
	stateField     = "state"
	opSchedule     = "schedule"
	battery        = "Battery"
	available      = "available"
	updating       = "updating"
	scheduled      = "scheduled"
	recovering     = "recovering"
	checking       = "preflight"
	sent           = "requested"
	canceling      = "unscheduling"
	otaPath        = "bridge/request/device/ota_update/"
)

// Attempt is recorded before sending any request that can start firmware transfer.
type Attempt struct {
	Address, Release, Stage, Transaction, Expected string
	Target                                         uint32
	Started, Since, ReadAt                         time.Time
	Owned                                          bool
	Uncertain                                      bool
	ReadState, ReadRestore                         bool
	ExpectedRestore                                string
	ReadPower                                      bool
}

// Journal is the single retained checkpoint for the active writer.
type Journal struct {
	Active            *Attempt
	Releases          map[string]*Release
	Cooldowns         map[string]time.Time
	LastProbe         time.Time
	LastProbedAddress string
}

// NewJournal initializes a checkpoint for a new installation.
func NewJournal() Journal {
	return Journal{Releases: map[string]*Release{}, Cooldowns: map[string]time.Time{}}
}

// Request carries a non-retained Z2M operation after its checkpoint is acknowledged.
type Request struct {
	Topic string
	Body  map[string]any
}

func (j *Journal) release(key string) Release {
	if r := j.Releases[key]; r != nil {
		return *r
	}
	return Release{}
}

func meshBusy(m *Mesh) bool {
	for _, d := range m.Devices {
		if d.Phase == updating || d.Phase == scheduled || d.Supported && !d.Reported {
			return true
		}
	}
	return false
}

type rankedDevice struct {
	device  *Observation
	reasons []blocker
	tie     [sha256.Size]byte
}

func preferredFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	default:
		return 1
	}
}

func (j *Journal) rankedDevices(m *Mesh, now time.Time) []rankedDevice {
	devices := make([]rankedDevice, 0, len(m.Devices))
	window := strconv.FormatInt(now.Unix()/900, 10) + ":"
	for _, d := range m.Devices {
		devices = append(devices, rankedDevice{
			device: d, reasons: d.blockers(now, j.release(d.Key()), j.Cooldowns[d.Address]),
			tie: sha256.Sum256([]byte(window + d.Address)),
		})
	}
	slices.SortFunc(devices, func(a, b rankedDevice) int {
		return cmp.Or(preferredFirst(len(a.reasons) == 0, len(b.reasons) == 0),
			preferredFirst(a.device.PowerSource != battery, b.device.PowerSource != battery),
			a.device.lastUse.Compare(b.device.lastUse), bytes.Compare(a.tie[:], b.tie[:]))
	})
	return devices
}

func (j *Journal) candidate(m *Mesh, now time.Time) *Observation {
	if !m.Ready() || j.Active != nil || meshBusy(m) {
		return nil
	}
	devices := j.rankedDevices(m, now)
	if len(devices) == 0 || len(devices[0].reasons) > 0 {
		return nil
	}
	return devices[0].device
}

func command(a *Attempt, op string) *Request {
	return &Request{otaPath + op, map[string]any{"id": a.Address, "transaction": a.Transaction}}
}

func read(d *Observation) *Request {
	body := map[string]any{stateField: ""}
	if d.Output == "ON" && d.MeteredSwitch && d.Restore == "on" {
		body["power"] = ""
	}
	if d.RestoreProperty != "" {
		body[d.RestoreProperty] = ""
	}
	return &Request{d.Address + "/get", body}
}

func (j *Journal) outcome(a *Attempt, now time.Time, reason string) {
	r := j.Releases[a.Release]
	if r == nil {
		r = &Release{}
		j.Releases[a.Release] = r
	}
	if reason == "" {
		r.Verify(a.Address, now)
	} else {
		r.Hold = fmt.Sprintf("%s: %s", a.Address, reason)
	}
	j.Active = nil
}

func (j *Journal) cooldown(now time.Time) {
	j.Cooldowns[j.Active.Address] = now.Add(7 * 24 * time.Hour)
	j.Active = nil
}

// Tick advances one operation using only observations from this connection.
func (j *Journal) Tick(m *Mesh, now time.Time, tx string) *Request {
	if !m.Ready() {
		return nil
	}
	if a := j.Active; a != nil {
		d := m.Devices[a.Address]
		if d == nil {
			if now.Sub(a.Since) >= 48*time.Hour {
				j.outcome(a, now, "device removed from inventory")
			}
			return nil
		}
		switch a.Stage {
		case checking:
			if now.Sub(a.Since) > time.Minute {
				j.cooldown(now)
			}
		case scheduled, canceling:
			if !d.Reported || now.Sub(a.Since) < 48*time.Hour {
				return nil
			}
			if d.Phase == idle && d.Installed != a.Target {
				j.cooldown(now)
				return nil
			}
			if a.Owned && (d.Phase == scheduled || d.Phase == available) && now.Sub(a.ReadAt) >= time.Hour {
				a.ReadAt = now
				a.Stage = canceling
				a.Transaction = tx
				return command(a, "unschedule")
			}
		case recovering:
			limit := time.Hour
			if d.PowerSource == battery {
				limit = 48 * time.Hour
			}
			if now.Sub(a.Since) >= limit {
				j.outcome(a, now, "recovery deadline expired")
				return nil
			}
			if d.Actuator && d.Online && now.Sub(a.ReadAt) >= time.Minute {
				a.ReadAt = now
				a.ReadState, a.ReadRestore = false, false
				return read(d)
			}
		case sent, updating:
			if now.Sub(a.Since) >= 48*time.Hour && d.Phase != scheduled && d.Phase != updating {
				j.outcome(a, now, "unconfirmed operation")
			}
		default:
		}
		return nil
	}
	d := j.candidate(m, now)
	if d == nil {
		if !meshBusy(m) && now.Sub(j.LastProbe) >= 24*time.Hour {
			addresses := slices.Sorted(maps.Keys(m.Devices))
			start := sort.Search(len(addresses), func(i int) bool { return addresses[i] > j.LastProbedAddress })
			for i := range addresses {
				addr := addresses[(start+i)%len(addresses)]
				p := m.Devices[addr]
				if p.Supported && p.Online && strings.HasPrefix(p.PowerSource, "Mains") && p.Reported &&
					p.Phase == "" && now.Sub(p.QuietSince) >= time.Hour {
					j.LastProbe = now
					j.LastProbedAddress = addr
					return command(&Attempt{Address: addr, Transaction: tx}, "check")
				}
			}
		}
		return nil
	}
	a := &Attempt{
		Address: d.Address, Release: d.Key(), Stage: checking, Transaction: tx,
		Expected: d.Output, ExpectedRestore: d.Restore, Target: d.Target,
		Started: now, Since: now, Owned: true,
	}
	j.Active = a
	if d.Actuator {
		return read(d)
	}
	a.Stage = sent
	return command(a, opSchedule)
}

// Response handles only replies belonging to the outstanding transaction.
func (j *Journal) Response(op, status, tx string, now time.Time) {
	a := j.Active
	if a == nil || !a.Owned || tx != a.Transaction {
		return
	}
	switch op {
	case "unschedule":
		if a.Stage == canceling && status == "ok" {
			j.cooldown(now)
		}
	case opSchedule, "update":
		if a.Stage != sent && a.Stage != updating {
			return
		}
		if status != "ok" {
			j.cooldown(now)
			return
		}
		a.Since = now
		if op == opSchedule {
			a.Stage = scheduled
		} else {
			a.Stage = recovering
		}
	default:
	}
}

// ReportEvent describes a single device publication.
type ReportEvent struct {
	Fields   map[string]any
	Retained bool
}

func (a *Attempt) readback(d *Observation, fields map[string]any) bool {
	a.ReadPower = a.ReadPower || fields["power"] != nil
	a.ReadState = a.ReadState || fields[stateField] != nil
	a.ReadRestore = a.ReadRestore || fields[d.RestoreProperty] != nil
	return a.ReadState && a.ReadRestore
}

// Report advances recovery from device-originated evidence or retained bridge state.
func (j *Journal) Report(m *Mesh, d *Observation, before Observation, event ReportEvent, now time.Time) *Request {
	fields, retained := event.Fields, event.Retained
	a := j.Active
	if a == nil && !retained && before.Available && before.Target > before.Installed &&
		(d.Phase == updating || d.Installed == before.Target) {
		a = &Attempt{
			Address: d.Address, Release: before.Key(), Stage: updating, Expected: before.Output, ExpectedRestore: previous,
			Target: before.Target, Started: now, Since: now,
		}
		if before.Output == "ON" && before.Restore == "on" && before.MeteredSwitch && before.standbyLoad() &&
			strings.HasPrefix(before.PowerSource, "Mains") {
			a.ExpectedRestore = "on"
		}
		j.Active = a
	}
	if a == nil || a.Address != d.Address {
		return nil
	}
	if a.Stage == checking {
		if retained || d.LastSeen.After(now) || !d.LastSeen.After(a.Started) ||
			!a.readback(d, fields) {
			return nil
		}
		if d.Reason(now, j.release(a.Release), j.Cooldowns[d.Address]) != "" || meshBusy(m) || d.Key() != a.Release {
			j.Active = nil
			return nil
		}
		if d.Restore != cmp.Or(a.ExpectedRestore, previous) || d.Output != a.Expected {
			j.Active = nil
			return nil
		}
		if a.Expected == "ON" && !a.ReadPower {
			return nil
		}
		a.Stage = sent
		a.Since = now
		return command(a, "update")
	}
	if a.Stage != recovering {
		switch {
		case d.Installed == a.Target && d.Phase == idle:
			a.Stage = recovering
			a.Since = now
		case d.Phase == updating:
			a.Stage = updating
		case d.Phase == scheduled && a.Stage == sent:
			a.Stage = scheduled
		case !retained && before.Phase == updating && d.Phase == available && d.Installed != a.Target:
			if a.Owned && d.PowerSource == battery {
				a.Stage = scheduled
			} else {
				j.cooldown(now)
			}
		default:
		}
		return nil
	}
	if retained || !d.Online || d.Phase != idle || d.Installed != a.Target || d.LastSeen.After(now) ||
		!d.LastSeen.After(a.Since) || (d.Actuator && a.Uncertain) {
		return nil
	}
	if d.Actuator {
		if a.ReadAt.IsZero() || !d.LastSeen.After(a.ReadAt) || !a.readback(d, fields) {
			return nil
		}
		expectedRestore := cmp.Or(a.ExpectedRestore, previous)
		if d.Restore != expectedRestore {
			j.outcome(a, now, "expected restore "+expectedRestore+", observed "+d.Restore)
			return nil
		}
		if d.Output != a.Expected {
			j.outcome(a, now, "expected "+a.Expected+", observed "+d.Output)
			return nil
		}
	}
	j.outcome(a, now, "")
	return nil
}

// UserCommand tracks intended output while an actuator is being upgraded.
func (j *Journal) UserCommand(m *Mesh, topic string, fields map[string]any) {
	a := j.Active
	if a == nil || temperatureOnly(fields) {
		return
	}
	target, _, ok := strings.Cut(topic+"/", "/set/")
	if !ok {
		return
	}
	ids, found := m.routes[target]
	if !found {
		prefix, _, _ := strings.CutLast(target, "/")
		ids = m.routes[prefix]
	}
	if !slices.Contains(ids, a.Address) {
		return
	}
	if a.Stage == checking {
		j.Active = nil
		return
	}
	state := stringValue(fields[stateField])
	if state == "ON" || state == "OFF" {
		a.Expected = state
		a.Uncertain = false
	} else {
		a.Uncertain = true
	}
}

// Snapshot describes the current queue without starting an update.
func (j *Journal) Snapshot(m *Mesh, mode string, now time.Time) Status {
	s := Status{Mode: mode, Ready: m.Ready(), Updated: now.UTC().Format(time.DateTime)}
	devices := j.rankedDevices(m, now)
	switch {
	case !s.Ready:
		s.Decision = "Waiting for Zigbee2MQTT"
	case meshBusy(m):
		s.Decision = "Waiting for device reports or an existing OTA operation"
	case len(devices) > 0 && len(devices[0].reasons) == 0:
		s.Decision = "Next device: " + devices[0].device.Name
	default:
		s.Decision = "Waiting for an eligible device"
	}
	if a := j.Active; a != nil {
		name := a.Address
		if device := m.Devices[a.Address]; device != nil {
			name = device.Name
		}
		s.Attempt = name + " · " + a.Stage + " · since " + a.Since.UTC().Format(time.DateTime)
		s.Decision = "Monitoring firmware operation"
	}
	for _, key := range slices.Sorted(maps.Keys(j.Releases)) {
		if r := j.Releases[key]; r.Hold != "" {
			s.Holds = append(s.Holds, key+" · "+r.Hold)
		}
	}
	for _, item := range devices {
		d := item.device
		r := j.release(d.Key())
		retry := j.Cooldowns[d.Address]
		reason := eligibleStatus
		label := "Eligible"
		var reasons []string
		if len(item.reasons) > 0 {
			reason = item.reasons[0].detail
			slices.SortStableFunc(item.reasons, func(a, b blocker) int {
				return preferredFirst(!a.timed, !b.timed)
			})
			first := &item.reasons[0]
			if first.detail == "no confirmed upgrade" && d.Phase == idle && d.Installed > 0 && d.Installed == d.Target {
				*first = blocker{label: "Up to date", detail: "Firmware up to date"}
			}
			label = first.label
			for _, b := range item.reasons {
				reasons = append(reasons, b.detail)
			}
		}
		next := r.Next()
		if retry.After(next) {
			next = retry
		}
		if quietEnd := d.QuietSince.Add(time.Hour); quietEnd.After(next) && d.Reported {
			next = quietEnd
		}
		nextText := ""
		if next.After(now) {
			nextText = next.UTC().Format(time.DateTime)
		}
		firmware := "—"
		if d.Phase != "" {
			firmware = strconv.FormatUint(uint64(d.Installed), 10)
			if d.Target > d.Installed {
				firmware = fmt.Sprintf("%d → %d", d.Installed, d.Target)
			}
		}
		switch d.Phase {
		case updating:
			reason = strings.TrimSpace("updating " + d.Progress)
			label = "Updating"
		case scheduled:
			reason = scheduled
			label = "Scheduled"
		default:
		}
		quietSince := ""
		if d.Reported {
			quietSince = d.QuietSince.UTC().Format(time.DateTime)
		}
		row := DeviceRow{
			Name: d.Name, Model: d.Model, Version: firmware, Decision: reason, Eligibility: label,
			QuietSince: quietSince, Next: nextText, QuietCause: d.QuietCause, Reasons: reasons, Online: d.Online,
			PowerSource: d.PowerSource, UpdateAvailable: d.Available && d.Target > d.Installed,
		}
		if d.Actuator {
			row.Output = cmp.Or(d.Output, "Unknown")
			row.Restore = cmp.Or(d.Restore, "unknown")
		}
		if d.Watts != nil {
			row.Load = strconv.FormatFloat(*d.Watts, 'f', -1, 64) + " W"
		}
		switch {
		case reason == eligibleStatus && d.Output == "ON":
			row.Reasons = []string{"Metered standby at or below 0.5 W for at least 1h"}
		case reason == eligibleStatus:
			row.Reasons = []string{"Update available · quiet for at least 1h"}
		case d.Phase == updating || d.Phase == scheduled:
			row.Reasons = append([]string{reason}, row.Reasons...)
		default:
		}
		s.Devices = append(s.Devices, row)
	}
	return s
}
