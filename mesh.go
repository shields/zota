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
	"encoding/json/v2"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

type (
	expose struct {
		Type     string `json:"type"`
		Property string `json:"property"`
	}
	definition struct {
		Model   string   `json:"model"`
		Vendor  string   `json:"vendor"`
		OTA     bool     `json:"supports_ota"`
		Exposes []expose `json:"exposes"`
	}
	member struct {
		Address string `json:"ieee_address"`
		ID      int    `json:"id"`
	}
	binding struct {
		Target member `json:"target"`
	}
	endpoint struct {
		Bindings []binding `json:"bindings"`
	}
	entry struct {
		Name       string              `json:"friendly_name"`
		Address    string              `json:"ieee_address"`
		Type       string              `json:"type"`
		Disabled   bool                `json:"disabled"`
		Power      string              `json:"power_source"`
		Definition definition          `json:"definition"`
		Endpoints  map[string]endpoint `json:"endpoints"`
	}
	group struct {
		Name    string   `json:"friendly_name"`
		ID      int      `json:"id"`
		Members []member `json:"members"`
	}
)

// Observation associates Z2M telemetry with its physical device.
type Observation struct {
	Device

	Phase, RestoreProperty string
	QuietCause             string
	LastSeen               time.Time
	Progress               string
	Reported, Offline      bool
	lastUse                time.Time
	transferred            float64
	lastReport             map[string]any
	fields                 map[string]any
}

// Mesh indexes live telemetry and commands by friendly name and IEEE address.
type Mesh struct {
	Devices   map[string]*Observation
	Online    bool
	inventory []entry
	groups    []group
	routes    map[string][]string
	bound     map[string][]string
}

func (m *Mesh) rebuild(now time.Time) {
	m.Devices = map[string]*Observation{}
	m.routes = map[string][]string{}
	m.bound = map[string][]string{}
	for _, e := range m.inventory {
		if e.Type == "Coordinator" {
			continue
		}
		o := &Observation{
			Name: e.Name, Address: e.Address, Vendor: e.Definition.Vendor, Model: e.Definition.Model,
			Actuator:  strings.HasPrefix(e.Power, "Mains"),
			Supported: e.Definition.OTA && !e.Disabled, PowerSource: e.Power, QuietSince: now, fields: map[string]any{},
		}
		for _, x := range e.Definition.Exposes {
			if x.Property == stateField || strings.HasPrefix(x.Property, "state_") {
				o.Actuator = true
			}
			switch x.Type {
			case "switch":
				o.MeteredSwitch = true
				fallthrough
			case "light", "fan", "cover", "valve", "lock", "climate":
				o.Actuator = true
			default:
			}
			if x.Property == "power_on_behavior" || x.Property == "stateAfterPowerRestored" {
				o.RestoreProperty = x.Property
				o.Actuator = true
			}
		}
		m.Devices[e.Address] = o
		m.routes[e.Name] = []string{e.Address}
		m.routes[e.Address] = []string{e.Address}
	}
	for _, g := range m.groups {
		members := make([]string, 0, len(g.Members))
		for _, v := range g.Members {
			members = append(members, v.Address)
		}
		m.routes[g.Name] = members
		m.routes[strconv.Itoa(g.ID)] = members
	}
	for _, e := range m.inventory {
		for _, ep := range e.Endpoints {
			for _, b := range ep.Bindings {
				key := b.Target.Address
				if key == "" {
					key = strconv.Itoa(b.Target.ID)
				}
				m.bound[e.Address] = append(m.bound[e.Address], m.routes[key]...)
			}
		}
	}
}

// Topics returns the device and group subscriptions for the current inventory.
func (m *Mesh) Topics() []string { return slices.Sorted(maps.Keys(m.routes)) }

// Ready reports whether the bridge and both inventory snapshots are available.
func (m *Mesh) Ready() bool { return m.Online && m.inventory != nil && m.groups != nil }

// Receive returns true when retained device subscriptions must be replayed.
func (m *Mesh) Receive(topic string, payload []byte, retained bool, now time.Time) (bool, error) {
	switch topic {
	case "bridge/devices":
		var entries []entry
		if err := json.Unmarshal(payload, &entries); err != nil {
			return false, err
		}
		if reflect.DeepEqual(m.inventory, entries) {
			return false, nil
		}
		m.inventory = entries
	case "bridge/groups":
		var groups []group
		if err := json.Unmarshal(payload, &groups); err != nil {
			return false, err
		}
		if reflect.DeepEqual(m.groups, groups) {
			return false, nil
		}
		m.groups = groups
	case "bridge/state":
		var msg struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(payload, &msg); err != nil {
			return false, err
		}
		online := msg.State == "online"
		if m.Online == online {
			return false, nil
		}
		m.Online = online
	default:
		return false, m.observe(message{topic, payload, retained}, now)
	}
	m.rebuild(now)
	return m.Ready(), nil
}

func (m *Mesh) touch(addresses []string, now time.Time, cause string) {
	for _, addr := range addresses {
		if d := m.Devices[addr]; d != nil {
			d.lastUse = now
			d.QuietCause = cause
			d.QuietSince = now
		}
	}
}

type message struct {
	topic    string
	payload  []byte
	retained bool
}

func commandFields(attribute string, payload []byte) map[string]any {
	if attribute != "" {
		if attribute == "color_temp" {
			var n float64
			if json.Unmarshal(payload, &n) == nil {
				return map[string]any{attribute: n}
			}
		}
		return map[string]any{attribute: string(payload)}
	}
	var fields map[string]any
	if json.Unmarshal(payload, &fields) != nil {
		return nil
	}
	return fields
}

func temperatureOnly(fields map[string]any) bool {
	if n, ok := fields["color_temp"].(float64); ok && n > 0 {
		return len(fields) == 1 || len(fields) == 2 && fields["transition"] == float64(5)
	}
	cmd, cmdOK := fields["command"].(map[string]any)
	body, bodyOK := cmd["payload"].(map[string]any)
	n, numberOK := body["colortemp"].(float64)
	return cmdOK && bodyOK && numberOK && len(fields) == 1 &&
		cmd["cluster"] == "lightingColorCtrl" && cmd["command"] == "moveToColorTemp" && n > 0
}

func (m *Mesh) observe(msg message, now time.Time) error {
	topic, payload, retained := msg.topic, msg.payload, msg.retained
	if target, attr, ok := strings.Cut(topic+"/", "/set/"); ok {
		if !retained && target != "" && !temperatureOnly(commandFields(strings.TrimSuffix(attr, "/"), payload)) {
			addresses, found := m.routes[target]
			if !found {
				before, _, ok := strings.CutLast(target, "/")
				if ok {
					addresses = m.routes[before]
				}
			}
			m.touch(addresses, now, "Control command")
		}
		return nil
	}
	name, availability := strings.CutSuffix(topic, "/availability")
	ids := m.routes[name]
	if len(ids) != 1 {
		return nil
	}
	d := m.Devices[ids[0]]
	if d == nil || name != d.Name {
		return nil
	}
	fields := map[string]any{}
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &fields); err != nil {
			return err
		}
	}
	if availability {
		online := fields[stateField] == "online"
		if d.Online != online {
			d.QuietCause = "Availability changed"
			d.QuietSince = now
		}
		d.Online = online
		d.Offline = fields[stateField] == "offline"
		return nil
	}
	if len(fields) == 0 {
		d.Reported = false
		d.Watts = nil
		d.LastSeen = time.Time{}
		d.Phase = ""
		d.Installed = 0
		d.Target = 0
		d.Available = false
		d.QuietSince = now
		d.QuietCause = "Waiting for a report"
		d.fields = map[string]any{}
		d.Restore = ""
		d.Output = ""
		return nil
	}
	mode := fields["color_mode"]
	if mode == nil {
		mode = d.fields["color_mode"]
	}
	for _, key := range []string{
		stateField, "brightness", "color", "color_mode", "effect",
		"fan_mode", "contact", "occupancy", "presence", "vibration", "water_leak",
	} {
		if (key == "color" || key == "color_mode") && mode == "color_temp" {
			continue
		}
		if value, ok := fields[key]; ok && !reflect.DeepEqual(value, d.fields[key]) {
			d.QuietCause = "Changed: " + strings.ReplaceAll(key, "_", " ")
			if _, known := d.fields[key]; known && !retained {
				d.lastUse = now
			}
			d.QuietSince = now
		}
	}
	if v, ok := fields["power"]; ok && d.MeteredSwitch {
		wasStandby := d.standbyLoad()
		d.Watts = nil
		if watts, valid := v.(float64); valid && watts >= 0 {
			d.Watts = &watts
		}
		if wasStandby != d.standbyLoad() {
			d.QuietCause = "Standby load changed"
			if _, known := d.fields["power"]; known && !retained {
				d.lastUse = now
			}
			d.QuietSince = now
		}
	}
	if v, ok := fields["action"].(string); ok && v != "" && !retained {
		d.lastUse = now
		d.QuietSince = now
		d.QuietCause = "Device action"
		m.touch(m.bound[d.Address], now, "Bound remote action")
	}
	d.lastReport = fields
	maps.Copy(d.fields, fields)
	firstReport := !d.Reported
	d.Reported = true
	d.Output = stringValue(d.fields[stateField])
	low, known := d.fields["battery_low"].(bool)
	d.LowBattery = known && low
	v := d.fields[d.RestoreProperty]
	oldRestore := d.Restore
	d.Restore = stringValue(v)
	if v == previous || (d.RestoreProperty == "stateAfterPowerRestored" && v == float64(255)) {
		d.Restore = previous
	}
	if oldRestore != d.Restore {
		d.QuietCause = "Restart setting changed"
		d.QuietSince = now
	}
	if firstReport {
		d.QuietSince = now
		d.QuietCause = "First report"
	}
	d.LastSeen = time.Time{}
	if seen, ok := fields["last_seen"].(string); ok {
		parsed, err := time.Parse(time.RFC3339Nano, seen)
		if err != nil {
			return err
		}
		d.LastSeen = parsed
	}
	if update, ok := fields["update"].(map[string]any); ok {
		d.Phase = stringValue(update[stateField])
		d.Progress, d.transferred = "", 0
		if progress, valid := update["progress"].(float64); valid && d.Phase == updating {
			d.Progress, d.transferred = strconv.FormatFloat(progress, 'f', 1, 64)+"%", progress
		}
		var installed, target bool
		d.Installed, installed = version(update["installed_version"])
		d.Target, target = version(update["latest_version"])
		// Zigbee2MQTT reports idle and keeps both versions when a schedule is removed, so a newer latest version
		// still marks an update on offer.
		d.Available = installed && target && (d.Phase == available || d.Phase == idle && d.Target > d.Installed)
	}
	return nil
}

func stringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func version(value any) (uint32, bool) {
	v, ok := value.(float64)
	if !ok || v < 0 || v > math.MaxUint32 || v != math.Trunc(v) {
		return 0, false
	}
	return uint32(v), true
}
