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

func (d Device) blockers(now time.Time, release Release, retry time.Time) []string {
	var reasons []string
	switch {
	case !d.Supported:
		reasons = append(reasons, "OTA unavailable")
	case !d.Available || d.Target <= d.Installed || d.Model == "" || d.Vendor == "":
		reasons = append(reasons, "no confirmed upgrade")
	default:
	}
	if !d.Online {
		reasons = append(reasons, "offline")
	}
	if release.Hold != "" {
		reasons = append(reasons, "release held")
	}
	if now.Before(retry) {
		reasons = append(reasons, "device cooldown")
	}
	if now.Before(release.Next()) {
		reasons = append(reasons, "observing release")
	}
	if d.QuietSince.IsZero() || now.Sub(d.QuietSince) < time.Hour {
		reasons = append(reasons, "needs one quiet hour")
	}
	if d.PowerSource == battery && d.LowBattery {
		reasons = append(reasons, "low battery")
	}
	if d.PowerSource != battery && !strings.HasPrefix(d.PowerSource, "Mains") {
		reasons = append(reasons, "unknown power source")
	}
	if d.Actuator {
		switch d.Output {
		case "OFF":
			if d.Restore != previous {
				reasons = append(reasons, "OFF requires restore previous")
			}
		case "ON":
			switch {
			case !d.MeteredSwitch || !strings.HasPrefix(d.PowerSource, "Mains"):
				reasons = append(reasons, "output ON")
			case d.Restore != "on":
				reasons = append(reasons, "ON switch requires restore ON")
			case d.Watts == nil:
				reasons = append(reasons, "standby power unknown")
			case !d.standbyLoad():
				reasons = append(reasons, "load exceeds 0.5 W")
			default:
			}
		default:
			reasons = append(reasons, "output unknown")
		}
	}
	return reasons
}

// Reason returns the first condition preventing an upgrade.
func (d Device) Reason(now time.Time, release Release, retry time.Time) string {
	if reasons := d.blockers(now, release, retry); len(reasons) > 0 {
		return reasons[0]
	}
	return ""
}
