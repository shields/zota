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
	aborting       = "aborting"
	otaPath        = "bridge/request/device/ota_update/"
	verified       = "verified"
	held           = "held"
	deferred       = "deferred"
	historyLimit   = 40
	preflightLimit = time.Minute
	patience       = 48 * time.Hour
	retryDelay     = 7 * 24 * time.Hour
	yieldDelay     = time.Hour
	settleDelay    = time.Minute
)

var milestones = map[string]string{
	scheduled:  "Schedule accepted",
	updating:   "Transfer started",
	recovering: "Installed; verifying",
}

// Attempt is recorded before sending any request that can start firmware transfer.
type Attempt struct {
	Address, Release, Stage, Transaction, Expected string
	Refusal, Stop                                  string
	Target                                         uint32
	Started, Since, ReadAt                         time.Time
	Owned                                          bool
	Uncertain                                      bool
	Yield                                          bool
	ReadState, ReadRestore                         bool
	ExpectedRestore                                string
	ReadPower                                      bool
}

// A recovery restarts its deadline and readback across a gap, so time Zota did not observe does not count against the
// device.
func (a *Attempt) gap(now time.Time) {
	a.Uncertain = true
	if a.Stage == recovering {
		a.Since = now
		a.reread()
	}
}

func (a *Attempt) reread() {
	a.ReadAt = time.Time{}
	a.ReadState, a.ReadRestore, a.ReadPower = false, false, false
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
	Outside           map[string]*Attempt `json:",omitempty"`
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

func (j *Journal) attempts() []*Attempt {
	var all []*Attempt
	if j.Active != nil {
		all = append(all, j.Active)
	}
	for _, address := range slices.Sorted(maps.Keys(j.Outside)) {
		all = append(all, j.Outside[address])
	}
	return all
}

func (j *Journal) attempt(address string) *Attempt {
	if j.Active != nil && j.Active.Address == address {
		return j.Active
	}
	return j.Outside[address]
}

func (j *Journal) end(a *Attempt) {
	if j.Active == a {
		j.Active = nil
		return
	}
	delete(j.Outside, a.Address)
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

func (d *Observation) runs(target uint32) bool {
	return d.Installed == target && (d.Phase == idle || d.Phase == available)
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
	if !m.Ready() || len(j.attempts()) > 0 || meshBusy(m) {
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

func (j *Journal) record(key string) *Release {
	r := j.Releases[key]
	if r == nil {
		r = &Release{}
		j.Releases[key] = r
	}
	return r
}

func (j *Journal) verify(a *Attempt, now time.Time, caveat string) {
	r := j.record(a.Release)
	r.Verify(a.Address, now)
	if holder, reason := r.holder(); holder == a.Address && !r.Shared {
		r.Hold = ""
		caveat += "; lifted hold: " + reason
	}
	j.note(now, a.Address, verified, fmt.Sprintf("Verified on firmware %d", a.Target)+caveat)
	j.end(a)
}

func (j *Journal) hold(a *Attempt, now time.Time, reason string) {
	r := j.record(a.Release)
	if holder, _ := r.holder(); r.Hold != "" && holder != a.Address {
		r.Shared = true
	}
	r.Hold = fmt.Sprintf("%s: %s", a.Address, reason)
	j.note(now, a.Address, held, "Release held: "+reason)
	j.end(a)
}

func (j *Journal) cooldown(a *Attempt, now time.Time, reason string) {
	j.note(now, a.Address, deferred, reason+"; retrying after 7 days")
	j.Cooldowns[a.Address] = now.Add(retryDelay)
	j.end(a)
}

func (j *Journal) abandon(a *Attempt, now time.Time, reason string) {
	j.note(now, a.Address, "", "Preflight stopped: "+reason)
	j.end(a)
}

func (j *Journal) yield(a *Attempt, now time.Time) {
	j.note(now, a.Address, "", "Schedule canceled for a mains device")
	j.Cooldowns[a.Address] = now.Add(yieldDelay)
	j.end(a)
}

func (j *Journal) unschedule(a *Attempt, now time.Time, tx, text string) *Request {
	a.ReadAt, a.Stage, a.Transaction = now, canceling, tx
	j.note(now, a.Address, "", text)
	return command(a, "unschedule")
}

func (j *Journal) preempted(m *Mesh, a *Attempt, now time.Time) bool {
	if len(j.attempts()) > 1 {
		return false
	}
	for _, d := range m.Devices {
		if d.Address != a.Address && (d.occupied() || d.silent()) {
			return false
		}
	}
	for _, item := range j.rankedDevices(m, now) {
		if item.device.Address != a.Address {
			return len(item.reasons) == 0 && item.device.PowerSource != battery
		}
	}
	return false
}

func (j *Journal) yielding(m *Mesh, a *Attempt, now time.Time) bool {
	return a != nil && a.Owned && (a.Yield || a.Stage == scheduled && j.preempted(m, a, now))
}

func (j *Journal) advance(a *Attempt, now time.Time, stage string) {
	a.Stage, a.Yield, a.Refusal = stage, false, ""
	if stage == recovering {
		a.Stop = ""
		a.reread()
	}
	j.note(now, a.Address, "", milestones[stage])
}

// Tick advances one operation using only observations from this connection.
func (j *Journal) Tick(m *Mesh, now time.Time, tx string) *Request {
	if !m.Ready() {
		return nil
	}
	if attempts := j.attempts(); len(attempts) > 0 {
		for _, a := range attempts {
			if req := j.progress(m, a, now, tx); req != nil {
				return req
			}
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

func (j *Journal) progress(m *Mesh, a *Attempt, now time.Time, tx string) *Request {
	d := m.Devices[a.Address]
	if d == nil {
		if now.Sub(a.Since) >= patience {
			j.note(now, a.Address, "", "Left the inventory during its update; not verified")
			j.end(a)
		}
		return nil
	}
	switch a.Stage {
	case checking:
		if now.Sub(a.Since) > preflightLimit {
			j.cooldown(a, now, "No report within a minute of preflight")
		}
	case scheduled, canceling:
		if !d.Reported {
			return nil
		}
		if now.Sub(a.Since) < patience {
			switch {
			case now.Sub(a.ReadAt) < time.Minute:
			case a.Owned && (a.Stop != "" || j.release(a.Release).Hold != ""):
				a.Stop = cmp.Or(a.Stop, releaseHeld)
				return j.unschedule(a, now, tx, "Asked Zigbee2MQTT to cancel the schedule: "+a.Stop)
			case j.yielding(m, a, now):
				a.Yield = true
				return j.unschedule(a, now, tx, "Mains device ready; asked Zigbee2MQTT to cancel the schedule")
			default:
			}
			return nil
		}
		a.Yield = false
		if d.Phase == idle && d.Installed != a.Target {
			j.cooldown(a, now, fmt.Sprintf("Schedule ended without installing firmware %d", a.Target))
			return nil
		}
		if a.Owned && (d.Phase == scheduled || d.Phase == available) && now.Sub(a.ReadAt) >= time.Hour {
			return j.unschedule(a, now, tx, "Schedule unused for 48 hours; asked Zigbee2MQTT to cancel it")
		}
	case recovering:
		if now.Sub(a.Since) >= recoveryLimit(d) {
			j.hold(a, now, a.unrecovered(d))
			return nil
		}
		if d.Actuator && a.reads(d) && d.Online && now.Sub(a.Since) >= settleDelay &&
			now.Sub(a.ReadAt) >= time.Minute {
			a.ReadAt = now
			a.ReadState, a.ReadRestore = false, false
			return read(d)
		}
	case sent, updating, aborting:
		if req := j.interrupt(a, d, now); req != nil {
			return req
		}
		switch {
		case a.Stage == aborting && d.Reported && !d.occupied() && d.Installed != a.Target:
			j.aborted(a, now)
		case now.Sub(a.Since) < patience:
		case a.Stage != sent && d.Offline:
			j.hold(a, now, "offline since its transfer")
		case d.occupied():
		default:
			j.cooldown(a, now, fmt.Sprintf("Firmware %d not installed within 48 hours", a.Target))
		}
	default:
	}
	return nil
}

// Zigbee2MQTT acknowledges an abort even when no blocks are transferring, then forgets the transfer, so a repeated
// abort cannot stop it.
func (j *Journal) interrupt(a *Attempt, d *Observation, now time.Time) *Request {
	if !a.Owned || !d.Actuator || a.Stage == aborting {
		return nil
	}
	switch {
	case a.Stop != "":
	case d.lastUse.After(a.Started):
		a.Stop = "device used"
	case j.release(a.Release).Hold != "":
		a.Stop = releaseHeld
	default:
		return nil
	}
	if d.Phase != updating || d.transferred >= 100 {
		return nil
	}
	a.Stage, a.ReadAt = aborting, now
	j.note(now, a.Address, "", "Asked Zigbee2MQTT to abort the transfer: "+a.Stop)
	return command(a, "update/abort")
}

func (j *Journal) aborted(a *Attempt, now time.Time) {
	j.note(now, a.Address, deferred, "Transfer aborted: "+a.Stop)
	j.end(a)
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
		case a.Stop != "":
			j.note(now, a.Address, "", "Schedule canceled: "+a.Stop)
			j.end(a)
		case a.Yield:
			j.yield(a, now)
		default:
			j.cooldown(a, now, "Unused schedule canceled")
		}
	case opSchedule, "update":
		if a.Stage != sent && a.Stage != updating && a.Stage != aborting {
			return
		}
		if status != "ok" && a.Stage == aborting {
			j.aborted(a, now)
			return
		}
		if status != "ok" {
			j.cooldown(a, now, "Zigbee2MQTT refused the "+op+" request ("+status+")")
			return
		}
		a.Since = now
		if op == opSchedule {
			j.advance(a, now, scheduled)
		} else {
			j.advance(a, now, recovering)
		}
	default:
	}
}

func (a *Attempt) unrecovered(d *Observation) string {
	switch {
	case d.Offline:
		return "offline since installing"
	case d.Phase != "" && d.Installed != a.Target:
		return fmt.Sprintf("reports firmware %d, not %d", d.Installed, a.Target)
	case !d.LastSeen.After(a.Since):
		return "no report since installing"
	case d.Actuator:
		return "no reply to the state and restore read"
	default:
		return "not verified by the recovery deadline"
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
	return (a.ReadState || a.Expected == "") && (a.ReadRestore || d.RestoreProperty == "")
}

func (a *Attempt) reads(d *Observation) bool { return a.Expected != "" || d.RestoreProperty != "" }

// Report advances recovery from device-originated evidence or retained bridge state.
func (j *Journal) Report(m *Mesh, d *Observation, before Observation, event ReportEvent, now time.Time) *Request {
	fields, retained := event.Fields, event.Retained
	a := j.attempt(d.Address)
	if a == nil && !retained && before.Available && before.Target > before.Installed &&
		(d.Phase == updating || d.Installed == before.Target) {
		a = &Attempt{
			Address: d.Address, Release: before.Key(), Stage: updating, Expected: before.Output,
			ExpectedRestore: before.Restore, Target: before.Target, Started: now, Since: now,
		}
		if j.Outside == nil {
			j.Outside = map[string]*Attempt{}
		}
		j.Outside[a.Address] = a
		j.note(now, a.Address, "", fmt.Sprintf("Update to firmware %d started outside Zota", a.Target))
	}
	if a == nil {
		return nil
	}
	if a.Stage == checking {
		if retained || d.LastSeen.After(now) || !d.LastSeen.After(a.Started) ||
			!a.readback(d, fields) {
			return nil
		}
		reason := d.Reason(now, j.release(a.Release), j.Cooldowns[d.Address])
		if reason != "" || meshBusy(m) || len(j.attempts()) > 1 || d.Key() != a.Release {
			j.abandon(a, now, cmp.Or(reason, "another device busy or being verified, or firmware target changed"))
			return nil
		}
		if d.Restore != cmp.Or(a.ExpectedRestore, previous) || d.Output != a.Expected {
			j.abandon(a, now, "output or restore setting changed")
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
		case d.runs(a.Target):
			j.advance(a, now, recovering)
			a.Since = now
		case d.Phase == updating:
			if a.Stage != updating && a.Stage != aborting {
				j.advance(a, now, updating)
			}
		case d.Phase == scheduled && a.Stage == sent:
			j.advance(a, now, scheduled)
		case d.Phase == scheduled && a.Stage == updating && a.Owned && d.PowerSource == battery:
			a.Stage = scheduled
			j.note(now, a.Address, "", "Transfer stopped early; the schedule remains")
		case !retained && before.Phase == updating && d.Phase == available && d.Installed != a.Target:
			switch {
			case a.Stage == aborting:
				j.aborted(a, now)
			case a.Owned && d.PowerSource == battery:
				a.Stage = scheduled
				j.note(now, a.Address, "", "Transfer stopped early; the schedule remains")
			default:
				j.cooldown(a, now, fmt.Sprintf("Transfer stopped before firmware %d was installed", a.Target))
			}
		default:
		}
		return nil
	}
	if retained || !d.Online || !d.runs(a.Target) || d.LastSeen.After(now) || !d.LastSeen.After(a.Since) {
		return nil
	}
	if d.Actuator && a.reads(d) {
		if a.ReadAt.IsZero() || !d.LastSeen.After(a.ReadAt) || !a.readback(d, fields) {
			return nil
		}
		if d.RestoreProperty != "" && a.ExpectedRestore != "" && d.Restore != a.ExpectedRestore {
			j.hold(a, now, "expected restore "+a.ExpectedRestore+", observed "+d.Restore)
			return nil
		}
		if a.Uncertain {
			j.verify(a, now, "; output "+d.Output+" not compared because the intended output is unknown")
			return nil
		}
		if a.Expected != "" && d.Output != a.Expected {
			j.hold(a, now, "expected "+a.Expected+", observed "+d.Output)
			return nil
		}
	}
	j.verify(a, now, "")
	return nil
}

// UserCommand tracks intended output while an actuator is being upgraded.
func (j *Journal) UserCommand(m *Mesh, topic string, fields map[string]any, now time.Time) {
	if temperatureOnly(fields) {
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
	for _, a := range j.attempts() {
		if slices.Contains(ids, a.Address) {
			j.intend(a, fields, now)
		}
	}
}

func (j *Journal) intend(a *Attempt, fields map[string]any, now time.Time) {
	if a.Stage == checking {
		j.abandon(a, now, "device used")
		return
	}
	state := strings.ToUpper(stringValue(fields[stateField]))
	if state != "ON" && state != "OFF" {
		a.Uncertain = true
		return
	}
	a.Expected = state
	a.Uncertain = false
	if a.Stage == recovering {
		a.reread()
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
	checking: "Checking", sent: "Requested", scheduled: "Scheduled", canceling: "Canceling", aborting: "Aborting",
	updating: "Updating", recovering: "Verifying",
}

func (m *Mesh) name(address string) string {
	if d := m.Devices[address]; d != nil {
		return cmp.Or(d.Name, address)
	}
	return address
}

func deviceCount(n int) string {
	if n == 1 {
		return "1 device"
	}
	return strconv.Itoa(n) + " devices"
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

const (
	promptly  = "acts at its next check"
	yieldNote = " Yields to an eligible mains device, then is rescheduled."
)

func expiry(now, at time.Time, condition, action, overdue string) string {
	if at.After(now) {
		return "If " + condition + " by " + when(now, at) + ", " + action + "."
	}
	return "Overdue since " + when(now, at) + "; " + overdue + "."
}

func (a *Attempt) outlook(m *Mesh, now time.Time) outlook {
	name := m.name(a.Address)
	o := outlook{brief: "waiting for " + name}
	d := m.Devices[a.Address]
	if d != nil {
		a.describe(&o, d, now)
	} else {
		o.headline = name + " left the inventory during its update"
		o.detail = "Kept open in case it returns. " +
			expiry(now, a.Since.Add(patience), "still missing", "ends the attempt unverified", promptly)
	}
	if d != nil && a.Owned && a.Stage == scheduled {
		o.detail += yieldNote
	}
	if a.Yield {
		o.brief = "starts once the schedule for " + name + " is canceled"
	}
	return o
}

func (a *Attempt) describe(o *outlook, d *Observation, now time.Time) {
	name := cmp.Or(d.Name, d.Address)
	firmware := fmt.Sprintf("firmware %d", a.Target)
	limit := a.Since.Add(patience)
	switch a.Stage {
	case checking:
		o.headline = "Checking " + name + " before its update"
		o.detail = "Asked for a fresh output and restore setting report before requesting " + firmware + ". " +
			expiry(now, a.Since.Add(preflightLimit), "none", "skips "+name+" for 7 days", promptly)
	case sent:
		operation := "install"
		if !d.Actuator {
			operation = opSchedule
		}
		o.headline = "Waiting for Zigbee2MQTT to " + operation + " " + firmware + " on " + name
		o.detail = "Requested " + clock(now, a.Since) + ". " +
			expiry(now, limit, "unconfirmed", "skips "+name+" for 7 days",
				"acts once "+name+" reports neither an update nor a schedule")
	case scheduled:
		o.headline = "Waiting for " + name + " to collect its update"
		o.detail = "Scheduled for " + firmware + " since " + when(now, a.Since) + "; downloads at its next check-in. " +
			expiry(now, limit, "not started", "cancels the schedule and retries "+name+" in 7 days",
				"acts once "+name+" reports its update status")
	case canceling:
		o.headline = "Canceling the unused schedule for " + name
		o.detail = "Not collected within 48 h. Cancel requested " + clock(now, a.ReadAt) +
			", repeated hourly until confirmed. Retries " + name + " in 7 days."
		switch {
		case a.Stop != "":
			o.headline = "Canceling the schedule for " + name
			o.detail = "Stopping: " + a.Stop + ". Cancel requested " + clock(now, a.ReadAt) +
				", repeated every minute until confirmed."
		case a.Yield:
			o.detail = "A mains device is eligible. Cancel requested " + clock(now, a.ReadAt) +
				", repeated every minute until confirmed. " + name + " is rescheduled at least 1 h later."
		default:
		}
		if a.Refusal != "" {
			o.detail += " Last request refused: " + a.Refusal + "."
		}
	case aborting:
		o.headline = "Aborting the update of " + name
		o.detail = "Stopping: " + a.Stop + ". Abort requested " + clock(now, a.ReadAt) +
			". A transfer that finishes anyway is verified as usual."
	case recovering:
		proof := "a fresh report"
		switch {
		case d.Actuator && a.Uncertain:
			proof += " showing its earlier restore setting"
		case d.Actuator:
			proof += " showing its earlier output and restore setting"
		default:
		}
		o.headline = "Verifying " + name + " after its update"
		o.detail = "Installed. Waiting for " + proof + ". " +
			expiry(now, a.Since.Add(recoveryLimit(d)), "none", "holds the release", promptly)
		if d.Actuator && a.Uncertain {
			o.detail += " Output not compared: expected output unknown after a restart, reconnect, inventory change or " +
				"ambiguous command."
		}
	default:
		o.headline = strings.TrimSpace("Updating " + name + " " + d.Progress)
		o.detail = "Installing " + firmware + "."
		if !a.Owned {
			o.detail += " Started outside Zota."
		}
	}
	if a.Stop != "" && a.Owned && d.Actuator && (a.Stage == sent || a.Stage == updating) {
		o.detail += " Stopping: " + a.Stop + "; aborts while blocks are still transferring."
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
			o.waiting = append(o.waiting, name+" · "+strings.TrimSpace("updating "+d.Progress)+", untracked")
			occupied++
		case d.Phase == scheduled:
			o.waiting = append(o.waiting, name+" · scheduled, untracked")
			occupied++
		case d.silent():
			state := ""
			if !d.Online {
				state = ", offline or unconfirmed"
			}
			o.waiting = append(o.waiting, name+" · no report"+state)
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
		o.headline = "Waiting for " + deviceCount(total) + " to report"
	case total == 1:
		o.headline = "Waiting for " + first + "'s update"
	default:
		o.headline = "Waiting for " + deviceCount(total)
	}
	o.brief = "w" + o.headline[1:]
	var needs []string
	if silent > 0 {
		needs = append(needs, "every OTA-capable device reports")
	}
	if occupied > 0 {
		needs = append(needs, "untracked updates finish or are unscheduled in Zigbee2MQTT")
	}
	o.detail = "Nothing starts until " + strings.Join(needs, " and ") + "."
	return o
}

type backlog struct {
	count  int
	labels map[string]int
	first  *Observation
	at     time.Time
}

func (b *backlog) add(item rankedDevice, now time.Time, attempts []*Attempt) {
	if b.labels == nil {
		b.labels = map[string]int{}
	}
	b.count++
	b.labels[item.reasons[0].label]++
	// A device on a tracked attempt's release also waits out a pause that starts when that attempt is verified.
	if slices.ContainsFunc(attempts, func(a *Attempt) bool { return item.device.Key() == a.Release }) {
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
		text += " Earliest: " + cmp.Or(b.first.Name, b.first.Address) + " at " + when(now, b.at) + "."
	}
	return text
}

func (j *Journal) blocked(ranked []rankedDevice, now time.Time) backlog {
	var b backlog
	for _, item := range ranked {
		d := item.device
		if !d.Supported || !d.Available || d.Target <= d.Installed || len(item.reasons) == 0 ||
			j.attempt(d.Address) != nil {
			continue
		}
		b.add(item, now, j.attempts())
	}
	return b
}

func (j *Journal) outlook(m *Mesh, v View, now time.Time, ranked []rankedDevice, queue []*Observation) outlook {
	waits := j.blocked(ranked, now)
	switch {
	case !m.Ready():
		return outlook{
			headline: "Waiting for Zigbee2MQTT", brief: "waiting for Zigbee2MQTT",
			detail: "Offline, or device and group lists not published yet. Every device then needs a new quiet hour.",
		}
	case !v.Synced:
		return outlook{
			headline: "Restoring the saved checkpoint", brief: "waiting for the saved checkpoint",
			detail: "Waiting for the broker to replay zota/state and echo zota/sync. If this lasts, check the broker's " +
				"access rules for those topics.",
		}
	case len(j.attempts()) > 0:
		attempts := j.attempts()
		o := attempts[0].outlook(m, now)
		if len(attempts) > 1 {
			names := make([]string, len(attempts))
			for i, a := range attempts {
				names[i] = m.name(a.Address)
			}
			others := make([]string, 0, len(attempts)-1)
			for i, a := range attempts[1:] {
				others = append(others, names[i+1]+" ("+strings.ToLower(cmp.Or(stageLabels[a.Stage], a.Stage))+")")
			}
			o.brief = "waiting for " + strings.Join(names, ", ")
			o.detail = strings.TrimSpace(strings.TrimSuffix(o.detail, yieldNote) +
				" Also following " + strings.Join(others, ", ") + ".")
		}
		if len(queue) == 0 {
			o.detail = strings.TrimSpace(o.detail + " " + waits.idle(now, "Nothing else eligible"))
		}
		return o
	default:
	}
	observing := ""
	if v.Mode != applyMode {
		observing = " Observe mode starts nothing."
	}
	if o := m.stalled(); o.headline != "" {
		o.detail += observing
		return o
	}
	if len(queue) > 0 && v.Mode == applyMode {
		return outlook{headline: "Starting " + queue[0].Name, brief: "starting now"}
	}
	if len(queue) > 0 {
		return outlook{
			headline: queue[0].Name + " would be next", brief: "observe mode starts nothing",
			detail: "Set ZOTA_MODE=apply to start updates.",
		}
	}
	switch {
	case waits.first != nil:
		return outlook{
			headline: "Earliest update: " + when(now, waits.at),
			detail: "First: " + cmp.Or(waits.first.Name, waits.first.Address) + ". Any use restarts its quiet hour." +
				observing,
		}
	case waits.count > 0:
		return outlook{
			headline: "No device can be updated yet",
			detail:   "Blocked with no end time: " + waits.causes() + "." + observing,
		}
	default:
		return outlook{headline: "No updates available"}
	}
}

func (e Event) describe() string {
	if e.Repeats > 0 {
		return fmt.Sprintf("%s (%d times)", e.Text, e.Repeats+1)
	}
	return e.Text
}

func (j *Journal) releases(now time.Time, ranked []rankedDevice) []ReleaseRow {
	type tally struct {
		backlog

		name              string
		working           []string
		pending, eligible int
	}
	groups := map[string]*tally{}
	for _, item := range ranked {
		d := item.device
		working := j.attempt(d.Address) != nil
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
			t.working = append(t.working, cmp.Or(d.Name, d.Address))
		case len(item.reasons) == 0:
			t.eligible++
		default:
			t.add(item, now, j.attempts())
		}
	}
	rows := make([]ReleaseRow, 0, len(groups))
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		t, r := groups[key], j.release(key)
		row := ReleaseRow{
			Name:     t.name,
			Verified: len(r.Recovered), Pending: t.pending,
		}
		total := max(0, r.Next().Sub(now))
		for done := max(len(t.working), 1); done < t.pending; done++ {
			total += pause(len(r.Recovered) + done)
		}
		slices.Sort(t.working)
		working, standing := "", " eligible."
		switch len(t.working) {
		case 0:
		case 1:
			working, standing = t.working[0]+" in progress.", " eligible, queued behind it."
		default:
			working, standing = strings.Join(t.working, ", ")+" in progress.", " eligible, queued behind them."
		}
		switch {
		case r.Hold != "":
			row.Outlook = "Held for review."
		case now.Before(r.Next()):
			row.Outlook = strings.TrimSpace(working + " Observing until " + when(now, r.Next()) + ".")
		case t.eligible > 0:
			row.Outlook = strings.TrimSpace(working + " " + deviceCount(t.eligible) + standing)
		default:
			row.Outlook = strings.TrimSpace(working + " " + t.idle(now, "None eligible"))
		}
		if total > 0 && r.Hold == "" {
			row.Outlook += " Pauses total at least " + span(total) + "."
		}
		rows = append(rows, row)
	}
	return rows
}

func holdText(m *Mesh, r Release) string {
	address, reason := r.holder()
	return strings.TrimSuffix(m.name(address)+": "+reason, ": ")
}

func (d *Observation) transferPercent() *float64 {
	if d.Phase != updating || d.Progress == "" || d.transferred < 0 || d.transferred > 100 {
		return nil
	}
	return new(d.transferred)
}

// Snapshot describes the current plans and recent actions without starting an update.
func (j *Journal) Snapshot(m *Mesh, v View, now time.Time) Status {
	s := Status{Mode: v.Mode, Ready: m.Ready() && v.Synced, Updated: now.UTC().Format(time.DateTime)}
	ranked := j.rankedDevices(m, now)
	attempts := j.attempts()
	for _, a := range attempts {
		s.Attempts = append(s.Attempts,
			m.name(a.Address)+" · "+a.Stage+" · since "+a.Since.UTC().Format(time.DateTime))
	}
	var queue []*Observation
	for _, item := range ranked {
		if len(item.reasons) == 0 && j.attempt(item.device.Address) == nil {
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
	for _, a := range attempts {
		if !j.yielding(m, a, now) {
			ahead[a.Release] = predecessor{m.name(a.Address), ahead[a.Release].count + 1}
		}
	}
	places := map[string][]string{}
	lines := make([]string, 0, len(queue))
	for i, d := range queue {
		place := "Next in line: " + o.brief
		if i > 0 {
			place = "Behind " + deviceCount(i)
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
	s.Releases = j.releases(now, ranked)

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
			Transfer:        d.transferPercent(),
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
		standing := "Update available · quiet for 1 h or more"
		if d.Output == "ON" {
			standing = "Standby load at most 0.5 W for 1 h or more"
		}
		switch {
		case j.attempt(d.Address) != nil:
			a := j.attempt(d.Address)
			row.Decision = a.Stage
			row.Eligibility = cmp.Or(stageLabels[row.Decision], row.Decision)
			row.Reasons = []string{a.outlook(m, now).headline}
			leading = append(leading, row)
			continue
		case d.Phase == updating:
			row.Decision, row.Eligibility = strings.TrimSpace("updating "+d.Progress), "Updating"
			row.Reasons = append([]string{row.Decision + " · blocks every other update"}, row.Reasons...)
		case d.Phase == scheduled:
			row.Decision, row.Eligibility = scheduled, "Scheduled"
			row.Reasons = append([]string{"scheduled · blocks every other update"}, row.Reasons...)
		case d.silent():
			row.Eligibility = "No report"
			row.Reasons = append([]string{"no report yet · blocks every update"}, row.Reasons...)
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
