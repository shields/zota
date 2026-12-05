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
	verified       = "verified"
	held           = "held"
	deferred       = "deferred"
	historyLimit   = 40
	preflightLimit = time.Minute
	patience       = 48 * time.Hour
	retryDelay     = 7 * 24 * time.Hour
	yieldDelay     = time.Hour
)

var milestones = map[string]string{
	scheduled:  "Schedule accepted; waiting for the device to check in",
	updating:   "Firmware transfer started",
	recovering: "New firmware installed; verifying that the device came back",
}

// Attempt is recorded before sending any request that can start firmware transfer.
type Attempt struct {
	Address, Release, Stage, Transaction, Expected string
	Refusal                                        string
	Target                                         uint32
	Started, Since, ReadAt                         time.Time
	Owned                                          bool
	Uncertain                                      bool
	Yield                                          bool
	ReadState, ReadRestore                         bool
	ExpectedRestore                                string
	ReadPower                                      bool
}

// Event records one action or outcome so the status page can show recent activity.
type Event struct {
	At                  time.Time
	Address, Kind, Text string
	Repeats             int
}

// Journal is the single retained checkpoint for the active writer.
type Journal struct {
	Active            *Attempt
	Releases          map[string]*Release
	Cooldowns         map[string]time.Time
	LastProbe         time.Time
	LastProbedAddress string
	History           []Event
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

func (j *Journal) note(now time.Time, address, kind, text string) {
	event := Event{At: now.UTC().Truncate(time.Second), Address: address, Kind: kind, Text: text}
	for i, prior := range slices.Backward(j.History) {
		if prior.Address != address {
			continue
		}
		if prior.Text == text {
			event.Repeats = prior.Repeats + 1
			j.History = slices.Delete(j.History, i, i+1)
		}
		break
	}
	j.History = append(j.History, event)
	j.History = j.History[max(0, len(j.History)-historyLimit):]
}

func (d *Observation) occupied() bool { return d.Phase == updating || d.Phase == scheduled }

func (d *Observation) silent() bool { return d.Supported && !d.Reported }

func meshBusy(m *Mesh) bool {
	for _, d := range m.Devices {
		if d.occupied() || d.silent() {
			return true
		}
	}
	return false
}

func recoveryLimit(d *Observation) time.Duration {
	if d.PowerSource == battery {
		return patience
	}
	return time.Hour
}

type rankedDevice struct {
	device  *Observation
	reasons []blocker
	tie     [sha256.Size]byte
}

// earliest is zero unless every blocker ends at a known time.
func (r rankedDevice) earliest() time.Time {
	var at time.Time
	for _, b := range r.reasons {
		if !b.timed() {
			return time.Time{}
		}
		if b.until.After(at) {
			at = b.until
		}
	}
	return at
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
		reasons := d.blockers(now, j.release(d.Key()), j.Cooldowns[d.Address])
		slices.SortStableFunc(reasons, func(a, b blocker) int { return preferredFirst(!a.timed(), !b.timed()) })
		devices = append(devices, rankedDevice{
			device: d, reasons: reasons, tie: sha256.Sum256([]byte(window + d.Address)),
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
		j.note(now, a.Address, verified, fmt.Sprintf("Verified on firmware %d", a.Target))
	} else {
		r.Hold = fmt.Sprintf("%s: %s", a.Address, reason)
		j.note(now, a.Address, held, "Release held: "+reason)
	}
	j.Active = nil
}

func (j *Journal) cooldown(now time.Time, reason string) {
	j.note(now, j.Active.Address, deferred, reason+"; retrying after 7 days")
	j.Cooldowns[j.Active.Address] = now.Add(retryDelay)
	j.Active = nil
}

func (j *Journal) abandon(now time.Time, reason string) {
	j.note(now, j.Active.Address, "", "Preflight stopped: "+reason)
	j.Active = nil
}

func (j *Journal) yield(now time.Time) {
	j.note(now, j.Active.Address, "", "Schedule canceled to make way for a mains-powered device")
	j.Cooldowns[j.Active.Address] = now.Add(yieldDelay)
	j.Active = nil
}

func (j *Journal) unschedule(now time.Time, tx, text string) *Request {
	a := j.Active
	a.ReadAt, a.Stage, a.Transaction = now, canceling, tx
	j.note(now, a.Address, "", text)
	return command(a, "unschedule")
}

func (j *Journal) preempted(m *Mesh, now time.Time) bool {
	for _, d := range m.Devices {
		if d.Address != j.Active.Address && (d.occupied() || d.silent()) {
			return false
		}
	}
	for _, item := range j.rankedDevices(m, now) {
		if item.device.Address != j.Active.Address {
			return len(item.reasons) == 0 && item.device.PowerSource != battery
		}
	}
	return false
}

func (j *Journal) yielding(m *Mesh, now time.Time) bool {
	a := j.Active
	return a != nil && a.Owned && (a.Yield || a.Stage == scheduled && j.preempted(m, now))
}

func (j *Journal) advance(now time.Time, stage string) {
	j.Active.Stage, j.Active.Yield, j.Active.Refusal = stage, false, ""
	j.note(now, j.Active.Address, "", milestones[stage])
}

// Tick advances one operation using only observations from this connection.
func (j *Journal) Tick(m *Mesh, now time.Time, tx string) *Request {
	if !m.Ready() {
		return nil
	}
	if a := j.Active; a != nil {
		d := m.Devices[a.Address]
		if d == nil {
			if now.Sub(a.Since) >= patience {
				j.outcome(a, now, "device removed from inventory")
			}
			return nil
		}
		switch a.Stage {
		case checking:
			if now.Sub(a.Since) > preflightLimit {
				j.cooldown(now, "No fresh report within a minute of the preflight request")
			}
		case scheduled, canceling:
			if !d.Reported {
				return nil
			}
			if now.Sub(a.Since) < patience {
				if j.yielding(m, now) && now.Sub(a.ReadAt) >= time.Minute {
					a.Yield = true
					return j.unschedule(now, tx, "A mains-powered device is ready; asked Zigbee2MQTT to cancel the schedule")
				}
				return nil
			}
			a.Yield = false
			if d.Phase == idle && d.Installed != a.Target {
				j.cooldown(now, fmt.Sprintf("Schedule ended without installing firmware %d", a.Target))
				return nil
			}
			if a.Owned && (d.Phase == scheduled || d.Phase == available) && now.Sub(a.ReadAt) >= time.Hour {
				return j.unschedule(now, tx, "Schedule unused for 48 hours; asked Zigbee2MQTT to cancel it")
			}
		case recovering:
			if now.Sub(a.Since) >= recoveryLimit(d) {
				j.outcome(a, now, "recovery deadline expired")
				return nil
			}
			if d.Actuator && d.Online && now.Sub(a.ReadAt) >= time.Minute {
				a.ReadAt = now
				a.ReadState, a.ReadRestore = false, false
				return read(d)
			}
		case sent, updating:
			if now.Sub(a.Since) >= patience && !d.occupied() {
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
					j.note(now, addr, "", "Asked the device to check for new firmware")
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
	j.note(now, a.Address, "", fmt.Sprintf("Asked Zigbee2MQTT to schedule firmware %d", a.Target))
	return command(a, opSchedule)
}

// Response handles only replies belonging to the outstanding transaction. A status other than "ok" describes the
// failure.
func (j *Journal) Response(op, status, tx string, now time.Time) {
	a := j.Active
	if a == nil || !a.Owned || tx != a.Transaction {
		return
	}
	switch op {
	case "unschedule":
		switch {
		case a.Stage != canceling:
		case status != "ok":
			a.Refusal = status
		case a.Yield:
			j.yield(now)
		default:
			j.cooldown(now, "Unused schedule canceled")
		}
	case opSchedule, "update":
		if a.Stage != sent && a.Stage != updating {
			return
		}
		if status != "ok" {
			j.cooldown(now, "Zigbee2MQTT refused the "+op+" request ("+status+")")
			return
		}
		a.Since = now
		if op == opSchedule {
			j.advance(now, scheduled)
		} else {
			j.advance(now, recovering)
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
		j.note(now, a.Address, "", fmt.Sprintf("Update to firmware %d started outside Zota", a.Target))
	}
	if a == nil || a.Address != d.Address {
		return nil
	}
	if a.Stage == checking {
		if retained || d.LastSeen.After(now) || !d.LastSeen.After(a.Started) ||
			!a.readback(d, fields) {
			return nil
		}
		reason := d.Reason(now, j.release(a.Release), j.Cooldowns[d.Address])
		if reason != "" || meshBusy(m) || d.Key() != a.Release {
			j.abandon(now, cmp.Or(reason, "another device became busy or the firmware target changed"))
			return nil
		}
		if d.Restore != cmp.Or(a.ExpectedRestore, previous) || d.Output != a.Expected {
			j.abandon(now, "the output or restart setting changed during the check")
			return nil
		}
		if a.Expected == "ON" && !a.ReadPower {
			return nil
		}
		a.Stage = sent
		a.Since = now
		j.note(now, a.Address, "", fmt.Sprintf("Preflight passed; asked Zigbee2MQTT to install firmware %d", a.Target))
		return command(a, "update")
	}
	if a.Stage != recovering {
		switch {
		case d.Installed == a.Target && d.Phase == idle:
			j.advance(now, recovering)
			a.Since = now
		case d.Phase == updating:
			if a.Stage != updating {
				j.advance(now, updating)
			}
		case d.Phase == scheduled && a.Stage == sent:
			j.advance(now, scheduled)
		case d.Phase == scheduled && a.Stage == updating && a.Owned && d.PowerSource == battery:
			a.Stage = scheduled
			j.note(now, a.Address, "", "Transfer stopped early; the schedule remains")
		case !retained && before.Phase == updating && d.Phase == available && d.Installed != a.Target:
			if a.Owned && d.PowerSource == battery {
				a.Stage = scheduled
				j.note(now, a.Address, "", "Transfer stopped early; the schedule remains")
			} else {
				j.cooldown(now, fmt.Sprintf("Transfer stopped before firmware %d was installed", a.Target))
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
func (j *Journal) UserCommand(m *Mesh, topic string, fields map[string]any, now time.Time) {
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
		j.abandon(now, "the device was used during the check")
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

// View identifies the instance whose plans a snapshot describes.
type View struct {
	Mode   string
	Synced bool
}

type outlook struct {
	headline, detail, brief string
	waiting                 []string
}

var stageLabels = map[string]string{
	checking: "Checking", sent: "Requested", scheduled: "Scheduled", canceling: "Canceling",
	updating: "Updating", recovering: "Verifying",
}

func (m *Mesh) name(address string) string {
	if d := m.Devices[address]; d != nil {
		return cmp.Or(d.Name, address)
	}
	return address
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

func clip(items []string, limit int) ([]string, int) {
	if len(items) <= limit {
		return items, 0
	}
	return items[:limit], len(items) - limit
}

func clock(now, t time.Time) string {
	now, t = now.UTC(), t.UTC()
	if now.Format(time.DateOnly) == t.Format(time.DateOnly) {
		return t.Format("15:04 UTC")
	}
	return t.Format("2006-01-02 15:04 UTC")
}

func span(d time.Duration) string {
	minutes := int(d.Round(time.Minute) / time.Minute)
	hours, days := minutes/60, minutes/(24*60)
	switch {
	case minutes < 1:
		return "under a minute"
	case hours < 1:
		return strconv.Itoa(minutes) + " min"
	case days < 2 && minutes%60 == 0:
		return strconv.Itoa(hours) + " h"
	case days < 2:
		return fmt.Sprintf("%d h %d min", hours, minutes%60)
	case hours%24 == 0:
		return strconv.Itoa(days) + " d"
	default:
		return fmt.Sprintf("%d d %d h", days, hours%24)
	}
}

func when(now, t time.Time) string {
	if t.After(now) {
		return clock(now, t) + " (in " + span(t.Sub(now)) + ")"
	}
	return clock(now, t) + " (" + span(now.Sub(t)) + " ago)"
}

const promptly = "Zota acts at its next check"

func expiry(now, at time.Time, condition, action, overdue string) string {
	if at.After(now) {
		return "If " + condition + " by " + when(now, at) + ", Zota " + action + "."
	}
	return "The deadline passed at " + when(now, at) + "; " + overdue + "."
}

func (a *Attempt) outlook(m *Mesh, now time.Time) outlook {
	name := m.name(a.Address)
	o := outlook{brief: "waiting for " + name}
	d := m.Devices[a.Address]
	if d != nil {
		a.describe(&o, d, now)
	} else {
		o.headline = name + " left the inventory during its update"
		o.detail = "Zota keeps the operation open in case the device returns. " +
			expiry(now, a.Since.Add(patience), "it is still missing", "holds the release for review and moves on", promptly)
	}
	if d != nil && a.Owned && a.Stage == scheduled {
		o.detail += " Zota updates one device at a time, but an unused schedule gives way: when a mains-powered " +
			"device is eligible and no other device is updating, scheduled or still unreported, Zota cancels this " +
			"schedule, updates that device and schedules " + name + " again later."
		return o
	}
	if a.Yield {
		o.brief = "starts once the schedule for " + name + " is canceled"
	}
	o.detail += " Zota updates one device at a time, so nothing else starts until this is settled."
	return o
}

func (a *Attempt) describe(o *outlook, d *Observation, now time.Time) {
	name := cmp.Or(d.Name, d.Address)
	firmware := fmt.Sprintf("firmware %d", a.Target)
	limit := a.Since.Add(patience)
	switch a.Stage {
	case checking:
		o.headline = "Checking " + name + " before its update"
		o.detail = "Zota asked " + name + " for a fresh report of its output and restart setting, and requests " +
			firmware + " when it arrives. " +
			expiry(now, a.Since.Add(preflightLimit), "no report arrives", "leaves "+name+" alone for 7 days", promptly)
	case sent:
		operation := "install"
		if !d.Actuator {
			operation = opSchedule
		}
		o.headline = "Waiting for Zigbee2MQTT to " + operation + " " + firmware + " on " + name
		o.detail = "Zota sent the request at " + clock(now, a.Since) + ". " +
			expiry(now, limit, "nothing is confirmed", "holds the release for review",
				"Zota holds the release once "+name+" reports neither an update in progress nor a schedule")
	case scheduled:
		o.headline = "Waiting for " + name + " to collect its update"
		o.detail = name + " has been scheduled for " + firmware + " since " + when(now, a.Since) +
			" and downloads it the next time it checks in, which Zota cannot predict. " +
			expiry(now, limit, "the download has not started", "cancels the schedule and retries "+name+" after 7 days",
				"Zota acts once "+name+" reports its update status")
	case canceling:
		o.headline = "Canceling the unused schedule for " + name
		o.detail = name + " did not collect " + firmware + " within 48 hours. Zota asked Zigbee2MQTT to remove the " +
			"schedule at " + clock(now, a.ReadAt) + " and repeats the request every hour until it is confirmed. " +
			name + " is then retried after 7 days."
		if a.Yield {
			o.detail = "A mains-powered device became eligible, so Zota asked Zigbee2MQTT to remove the schedule at " +
				clock(now, a.ReadAt) + " and repeats the request every minute until it is confirmed. The " +
				"mains-powered device starts once " + name + " reports the schedule gone, and " + name +
				" is scheduled again later, no sooner than an hour after the cancellation."
		}
		if a.Refusal != "" {
			o.detail += " Zigbee2MQTT refused the last request: " + a.Refusal + "."
		}
	case recovering:
		proof := "a fresh report from " + name
		if d.Actuator {
			proof += " that shows its output and restart setting as they were"
		}
		o.headline = "Verifying " + name + " after its update"
		o.detail = "The new firmware is installed. Zota is waiting for " + proof + ". " +
			expiry(now, a.Since.Add(recoveryLimit(d)), "that has not arrived", "holds the release for review", promptly)
		if d.Actuator && a.Uncertain {
			o.detail += " Zota reconnected or saw a command without an explicit ON or OFF, so it no longer knows which " +
				"output " + name + " should have. It can verify only after " + name +
				" receives an explicit ON or OFF command."
		}
	default:
		origin := ""
		if !a.Owned {
			origin = "This update started outside Zota. "
		}
		o.headline = strings.TrimSpace("Updating " + name + " " + d.Progress)
		o.detail = "The transfer of " + firmware + " is under way and can take from minutes to hours. " + origin +
			"Zota then verifies that " + name + " came back."
	}
}

func (m *Mesh) stalled() outlook {
	var o outlook
	var first string
	silent, occupied := 0, 0
	devices := slices.SortedFunc(maps.Values(m.Devices), func(a, b *Observation) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Address, b.Address))
	})
	for _, d := range devices {
		name := cmp.Or(d.Name, d.Address)
		switch {
		case d.Phase == updating:
			o.waiting = append(o.waiting, name+" · "+strings.TrimSpace("updating "+d.Progress)+", not tracked by Zota")
			occupied++
		case d.Phase == scheduled:
			o.waiting = append(o.waiting, name+" · has a scheduled update that Zota is not tracking")
			occupied++
		case d.silent():
			state := ""
			if !d.Online {
				state = ", and is offline or unconfirmed"
			}
			o.waiting = append(o.waiting, name+" · has not reported on this connection"+state)
			silent++
		default:
			continue
		}
		first = cmp.Or(first, name)
	}
	switch total := silent + occupied; {
	case total == 0:
		return o
	case occupied == 0 && total == 1:
		o.headline = "Waiting for " + first + " to report"
	case occupied == 0:
		o.headline = "Waiting for " + plural(total, "device") + " to report"
	case total == 1:
		o.headline = "Waiting for " + first + "'s update"
	default:
		o.headline = "Waiting for " + plural(total, "device")
	}
	o.brief = "w" + o.headline[1:]
	if silent > 0 {
		o.detail = "Zota starts nothing until every OTA-capable device has reported its state on this connection, " +
			"so that it cannot overlap an update it has not seen. Zigbee2MQTT publishes a device's state when the " +
			"device reports or changes, so no time can be predicted, and a device that stays silent blocks every update."
	}
	if occupied > 0 {
		o.detail = strings.TrimSpace(o.detail + " Zota starts nothing while any device is updating or has a " +
			"scheduled update. It resumes when that device reports that it has finished or its schedule is removed " +
			"in Zigbee2MQTT. No time can be predicted.")
	}
	return o
}

type backlog struct {
	count  int
	labels map[string]int
	first  *Observation
	at     time.Time
}

func (b *backlog) add(item rankedDevice, now time.Time, active *Attempt) {
	if b.labels == nil {
		b.labels = map[string]int{}
	}
	b.count++
	b.labels[item.reasons[0].label]++
	// A device on the active attempt's release also waits out a pause that starts when that attempt is verified.
	if active != nil && item.device.Key() == active.Release {
		return
	}
	if at := item.earliest(); at.After(now) && (b.first == nil || at.Before(b.at)) {
		b.at, b.first = at, item.device
	}
}

func (b *backlog) causes() string {
	causes := make([]string, 0, len(b.labels))
	for _, label := range slices.Sorted(maps.Keys(b.labels)) {
		causes = append(causes, fmt.Sprintf("%s (%d)", label, b.labels[label]))
	}
	return strings.Join(causes, ", ")
}

func (b *backlog) idle(now time.Time, subject string) string {
	if b.count == 0 {
		return ""
	}
	text := subject + ": " + b.causes() + "."
	if b.first != nil {
		text += " The first, " + cmp.Or(b.first.Name, b.first.Address) + ", is eligible no earlier than " +
			when(now, b.at) + "."
	}
	return text
}

func (j *Journal) blocked(ranked []rankedDevice, now time.Time) backlog {
	var b backlog
	for _, item := range ranked {
		d := item.device
		if !d.Supported || !d.Available || d.Target <= d.Installed || len(item.reasons) == 0 ||
			(j.Active != nil && d.Address == j.Active.Address) {
			continue
		}
		b.add(item, now, j.Active)
	}
	return b
}

func (j *Journal) outlook(m *Mesh, v View, now time.Time, ranked []rankedDevice, queue []*Observation) outlook {
	waits := j.blocked(ranked, now)
	switch {
	case !m.Ready():
		return outlook{
			headline: "Waiting for Zigbee2MQTT", brief: "waiting for Zigbee2MQTT",
			detail: "Zigbee2MQTT is offline or has not published its device and group lists. Zota starts nothing " +
				"until it has, and each device then needs a new quiet hour. No time can be predicted.",
		}
	case !v.Synced:
		return outlook{
			headline: "Restoring the saved checkpoint", brief: "waiting for the saved checkpoint",
			detail: "Apply mode starts nothing until the broker has replayed zota/state and echoed Zota's marker on " +
				"zota/sync. This normally takes seconds. If it lasts, check the broker's access rules for those topics.",
		}
	case j.Active != nil:
		o := j.Active.outlook(m, now)
		behind := waits.idle(now, "No other device is eligible now")
		if len(queue) > 0 {
			behind = "Behind it: " + plural(len(queue), "eligible device") + ", listed under Up next."
		}
		o.detail = strings.TrimSpace(o.detail + " " + behind)
		return o
	default:
	}
	observing := ""
	if v.Mode != applyMode {
		observing = " This instance is in observe mode and starts nothing itself."
	}
	if o := m.stalled(); o.headline != "" {
		o.detail += observing
		return o
	}
	if len(queue) > 0 && v.Mode == applyMode {
		return outlook{
			headline: "Starting " + queue[0].Name, brief: "starting within a second",
			detail: "Nothing is in the way. Zota requests the update at its next check, within a second.",
		}
	}
	if len(queue) > 0 {
		return outlook{
			headline: "Observe mode: " + queue[0].Name + " would be next", brief: "observe mode starts nothing",
			detail: "This instance only watches and never starts an update. Run Zota with ZOTA_MODE=apply to update the " +
				plural(len(queue), "eligible device") + ".",
		}
	}
	switch {
	case waits.first != nil:
		return outlook{
			headline: "Next update no earlier than " + when(now, waits.at),
			detail: cmp.Or(waits.first.Name, waits.first.Address) + " is the first device whose waits end, unless it " +
				"is used before then: any use restarts its quiet hour." + observing,
		}
	case waits.count > 0:
		return outlook{
			headline: "No device can be updated yet",
			detail: "Updates are available for " + plural(waits.count, "device") + ", but each is blocked by something " +
				"Zota cannot time: " + waits.causes() + ". Expand a device below to see what it needs." + observing,
		}
	default:
		return outlook{
			headline: "No updates available",
			detail: "No device reports firmware newer than what it runs. Zigbee2MQTT checks for new firmware on its " +
				"own schedule, and once a day Zota asks one mains-powered device whose update status is unknown." + observing,
		}
	}
}

func (e Event) describe() string {
	if e.Repeats > 0 {
		return fmt.Sprintf("%s (%d times)", e.Text, e.Repeats+1)
	}
	return e.Text
}

func (j *Journal) releases(m *Mesh, now time.Time, ranked []rankedDevice) []ReleaseRow {
	type tally struct {
		backlog

		name, working     string
		pending, eligible int
	}
	groups := map[string]*tally{}
	for _, item := range ranked {
		d := item.device
		working := j.Active != nil && d.Address == j.Active.Address
		if !working && (!d.Supported || !d.Available || d.Target <= d.Installed) {
			continue
		}
		t := groups[d.Key()]
		if t == nil {
			t = &tally{name: fmt.Sprintf("%s · firmware %d", strings.TrimSpace(d.Vendor+" "+d.Model), d.Target)}
			groups[d.Key()] = t
		}
		t.pending++
		switch {
		case working:
			t.working = cmp.Or(d.Name, d.Address) + " is in progress."
		case len(item.reasons) == 0:
			t.eligible++
		default:
			t.add(item, now, j.Active)
		}
	}
	rows := make([]ReleaseRow, 0, len(groups))
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		t, r := groups[key], j.release(key)
		row := ReleaseRow{
			Name:     t.name,
			Progress: fmt.Sprintf("%d verified · %d pending", len(r.Recovered), t.pending),
		}
		total := max(0, r.Next().Sub(now))
		for done := 1; done < t.pending; done++ {
			total += pause(len(r.Recovered) + done)
		}
		switch {
		case r.Hold != "":
			row.Outlook = "Held for review: " + holdText(m, r) + ". Nothing on this firmware starts until an operator " +
				"resumes it."
		case now.Before(r.Next()):
			row.Outlook = strings.TrimSpace(t.working + " Observing the last verified upgrade until " +
				when(now, r.Next()) + ".")
		case t.eligible > 0:
			standing := " eligible now."
			if t.working != "" {
				standing = " eligible and in line behind it."
			}
			row.Outlook = strings.TrimSpace(t.working + " " + plural(t.eligible, "device") + standing)
		default:
			row.Outlook = strings.TrimSpace(t.working + " " + t.idle(now, "None eligible now"))
		}
		if total > 0 && r.Hold == "" {
			row.Outlook += " The pauses between its devices add up to at least " + span(total) + "."
		}
		rows = append(rows, row)
	}
	return rows
}

func holdText(m *Mesh, r Release) string {
	address, reason, _ := strings.Cut(r.Hold, ": ")
	return strings.TrimSuffix(m.name(address)+": "+reason, ": ")
}

// Snapshot describes the current plans and recent actions without starting an update.
func (j *Journal) Snapshot(m *Mesh, v View, now time.Time) Status {
	s := Status{Mode: v.Mode, Ready: m.Ready() && v.Synced, Updated: now.UTC().Format(time.DateTime)}
	ranked := j.rankedDevices(m, now)
	a := j.Active
	var operation string
	if a != nil {
		s.Attempt = m.name(a.Address) + " · " + a.Stage + " · since " + a.Since.UTC().Format(time.DateTime)
		operation = a.outlook(m, now).headline
	}
	var queue []*Observation
	for _, item := range ranked {
		if len(item.reasons) == 0 && (a == nil || item.device.Address != a.Address) {
			queue = append(queue, item.device)
		}
	}
	o := j.outlook(m, v, now, ranked, queue)
	s.Decision, s.Detail = o.headline, o.detail
	s.Waiting, s.WaitingMore = clip(o.waiting, 8)

	type predecessor struct {
		name  string
		count int
	}
	ahead := map[string]predecessor{}
	if a != nil && !j.yielding(m, now) {
		ahead[a.Release] = predecessor{m.name(a.Address), 1}
	}
	places := map[string][]string{}
	lines := make([]string, 0, len(queue))
	for i, d := range queue {
		place := "Next in line: " + o.brief
		if i > 0 {
			place = "In line behind " + plural(i, "eligible device")
		}
		places[d.Address] = []string{place}
		line := fmt.Sprintf("%s · firmware %d → %d", d.Name, d.Installed, d.Target)
		prior, paced := ahead[d.Key()]
		if paced {
			pacing := "at least " + span(pause(len(j.release(d.Key()).Recovered)+prior.count)) + " after " +
				prior.name + " is verified"
			line += " · " + pacing
			places[d.Address] = append(places[d.Address], "Starts "+pacing)
		}
		ahead[d.Key()] = predecessor{d.Name, prior.count + 1}
		lines = append(lines, line)
	}
	s.Queue, s.QueueMore = clip(lines, 8)

	for _, key := range slices.Sorted(maps.Keys(j.Releases)) {
		if r := j.Releases[key]; r.Hold != "" {
			s.Holds = append(s.Holds, HoldRow{Key: key, Reason: holdText(m, *r)})
		}
	}
	s.Releases = j.releases(m, now, ranked)

	latest := map[string]string{}
	for _, e := range slices.Backward(j.History) {
		at := e.At.UTC().Format("2006-01-02 15:04")
		row := HistoryRow{At: at, Text: e.describe(), Kind: e.Kind}
		if e.Address != "" {
			row.Device = m.name(e.Address)
			latest[e.Address] = cmp.Or(latest[e.Address], at+" · "+row.Text)
		}
		s.History = append(s.History, row)
	}
	s.History, s.Older = s.History[:min(len(s.History), 8)], s.History[min(len(s.History), 8):]

	var leading, blocking, rest []DeviceRow
	for _, item := range ranked {
		d := item.device
		row := DeviceRow{
			Name: d.Name, Model: d.Model, Decision: eligibleStatus, Eligibility: "Eligible", Version: "—",
			QuietCause: d.QuietCause, Online: d.Online, PowerSource: d.PowerSource, Last: latest[d.Address],
			UpdateAvailable: d.Available && d.Target > d.Installed,
		}
		for _, b := range item.reasons {
			reason := b.detail
			if d.Reported && b.until.After(now) {
				reason += " until " + when(now, b.until)
			}
			row.Reasons = append(row.Reasons, reason)
		}
		if at := item.earliest(); at.After(now) {
			row.Next = when(now, at)
		}
		if d.Phase != "" {
			row.Version = strconv.FormatUint(uint64(d.Installed), 10)
			if d.Target > d.Installed {
				row.Version = fmt.Sprintf("%d → %d", d.Installed, d.Target)
			}
		}
		if d.Reported {
			row.QuietSince = d.QuietSince.UTC().Format(time.DateTime)
		}
		if d.Actuator {
			row.Output = cmp.Or(d.Output, "Unknown")
			row.Restore = cmp.Or(d.Restore, "unknown")
		}
		if d.Watts != nil {
			row.Load = strconv.FormatFloat(*d.Watts, 'f', -1, 64) + " W"
		}
		if len(item.reasons) > 0 {
			first := item.reasons[0]
			row.Decision, row.Eligibility = first.detail, first.label
			if first.detail == "no confirmed upgrade" && d.Phase == idle && d.Installed > 0 && d.Installed == d.Target {
				row.Eligibility, row.Reasons[0] = "Up to date", "Firmware up to date"
			}
		}
		standing := "Update available · quiet for at least 1h"
		if d.Output == "ON" {
			standing = "Metered standby at or below 0.5 W for at least 1h"
		}
		switch {
		case a != nil && d.Address == a.Address:
			row.Decision = a.Stage
			row.Eligibility = cmp.Or(stageLabels[row.Decision], row.Decision)
			row.Reasons = []string{operation}
			leading = append(leading, row)
			continue
		case d.Phase == updating:
			row.Decision, row.Eligibility = strings.TrimSpace("updating "+d.Progress), "Updating"
			row.Reasons = append([]string{row.Decision + " · every other update waits until it finishes"}, row.Reasons...)
		case d.Phase == scheduled:
			row.Decision, row.Eligibility = scheduled, "Scheduled"
			row.Reasons = append([]string{"scheduled · every other update waits until it finishes"}, row.Reasons...)
		case d.silent():
			row.Eligibility = "No report"
			row.Reasons = append([]string{"no report on this connection · every update waits until it reports"},
				row.Reasons...)
		case len(item.reasons) == 0:
			row.Reasons = slices.Concat(places[d.Address], []string{standing})
		default:
		}
		if d.occupied() || d.silent() {
			blocking = append(blocking, row)
		} else {
			rest = append(rest, row)
		}
	}
	s.Devices = slices.Concat(leading, blocking, rest)
	return s
}
