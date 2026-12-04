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
	"strings"
	"time"
)

const previous = "previous"

// Device holds the observations used to select one firmware recipient.
type Device struct {
	Name, Address, Vendor, Model, PowerSource, Output, Restore        string
	Installed, Target                                                 uint32
	Available, Online, Supported, Actuator, MeteredSwitch, LowBattery bool
	Watts                                                             *float64
	QuietSince                                                        time.Time
}

// Release identifies firmware whose recovery evidence can be shared.
type Release struct {
	Recovered map[string]bool
	Last      time.Time
	Hold      string
}

// Key returns an unambiguous key even for names containing separators.
func (d Device) Key() string { return fmt.Sprintf("%q/%q/%d", d.Vendor, d.Model, d.Target) }

// Verify records one recovery per physical device.
func (r *Release) Verify(address string, now time.Time) {
	if r.Recovered == nil {
		r.Recovered = map[string]bool{}
	}
	if !r.Recovered[address] {
		r.Recovered[address] = true
		r.Last = now
	}
}

// Next permits shorter waits as more distinct devices recover.
func (r *Release) Next() time.Time {
	delays := [...]time.Duration{
		0, 24 * time.Hour, 12 * time.Hour, 6 * time.Hour, 3 * time.Hour, 90 * time.Minute, time.Hour,
	}
	return r.Last.Add(delays[min(len(r.Recovered), len(delays)-1)])
}

func (d Device) standbyLoad() bool {
	return d.Watts != nil && *d.Watts >= 0 && *d.Watts <= 0.5
}

type blocker struct {
	label, detail string
	timed         bool
}

func (d Device) blockers(now time.Time, release Release, retry time.Time) []blocker {
	var reasons []blocker
	switch {
	case !d.Supported:
		reasons = append(reasons, blocker{label: "Unsupported", detail: "OTA unavailable"})
	case !d.Available || d.Target <= d.Installed || d.Model == "" || d.Vendor == "":
		reasons = append(reasons, blocker{label: "Unconfirmed", detail: "no confirmed upgrade"})
	default:
	}
	if !d.Online {
		reasons = append(reasons, blocker{label: "Offline", detail: "offline"})
	}
	if release.Hold != "" {
		reasons = append(reasons, blocker{label: "On hold", detail: "release held"})
	}
	if now.Before(retry) {
		reasons = append(reasons, blocker{label: "Cooldown", detail: "device cooldown", timed: true})
	}
	if now.Before(release.Next()) {
		reasons = append(reasons, blocker{label: "Rollout wait", detail: "observing release", timed: true})
	}
	if d.QuietSince.IsZero() || now.Sub(d.QuietSince) < time.Hour {
		reasons = append(reasons, blocker{label: "Quiet hour", detail: "needs one quiet hour", timed: true})
	}
	if d.PowerSource == battery && d.LowBattery {
		reasons = append(reasons, blocker{label: "Low battery", detail: "low battery"})
	}
	if d.PowerSource != battery && !strings.HasPrefix(d.PowerSource, "Mains") {
		reasons = append(reasons, blocker{label: "Power unknown", detail: "unknown power source"})
	}
	if d.Actuator {
		switch d.Output {
		case "OFF":
			if d.Restore != previous {
				reasons = append(reasons, blocker{label: "Restore setting", detail: "OFF requires restore previous"})
			}
		case "ON":
			if !d.MeteredSwitch || !strings.HasPrefix(d.PowerSource, "Mains") {
				reasons = append(reasons, blocker{label: "In use", detail: "output ON"})
			} else {
				switch {
				case d.Watts == nil:
					reasons = append(reasons, blocker{label: "Load unknown", detail: "standby power unknown"})
				case !d.standbyLoad():
					reasons = append(reasons, blocker{label: "In use", detail: "load exceeds 0.5 W"})
				default:
				}
				if d.Restore != "on" {
					reasons = append(reasons, blocker{label: "Restore setting", detail: "ON switch requires restore ON"})
				}
			}
		default:
			reasons = append(reasons, blocker{label: "State unknown", detail: "output unknown"})
		}
	}
	return reasons
}

// Reason returns the first condition preventing an upgrade.
func (d Device) Reason(now time.Time, release Release, retry time.Time) string {
	if reasons := d.blockers(now, release, retry); len(reasons) > 0 {
		return reasons[0].detail
	}
	return ""
}
