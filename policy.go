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
	Name, Address, Vendor, Model, PowerSource, Output, Restore                  string
	Installed, Target                                                           uint32
	Available, Online, Supported, Actuator, MeteredSwitch, ZeroLoad, LowBattery bool
	QuietSince                                                                  time.Time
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

// Reason returns the first condition preventing an upgrade.
func (d Device) Reason(now time.Time, release Release, retry time.Time) string {
	switch {
	case !d.Supported || !d.Available || d.Target <= d.Installed || d.Model == "" || d.Vendor == "":
		return "no confirmed upgrade"
	case !d.Online:
		return "offline"
	case release.Hold != "":
		return "release held"
	case now.Before(retry):
		return "device cooldown"
	case now.Before(release.Next()):
		return "observing release"
	case d.QuietSince.IsZero() || now.Sub(d.QuietSince) < time.Hour:
		return "observing activity"
	case d.PowerSource == "Battery" && d.LowBattery:
		return "low battery"
	case d.PowerSource != "Battery" && !strings.HasPrefix(d.PowerSource, "Mains"):
		return "unknown power source"
	case d.Actuator && d.Restore != previous:
		return "restore previous unconfirmed"
	case d.Actuator && d.Output != "OFF" && (!d.MeteredSwitch || d.Output != "ON" || !d.ZeroLoad):
		return "output in use or unknown"
	default:
		return ""
	}
}
