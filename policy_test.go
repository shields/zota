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
	"testing"
	"time"
)

func TestRelease(t *testing.T) {
	t.Parallel()
	var release Release
	start := time.Unix(1700000000, 0)
	for i, wait := range []time.Duration{
		24 * time.Hour, 12 * time.Hour, 6 * time.Hour, 3 * time.Hour, 90 * time.Minute, time.Hour, time.Hour,
	} {
		now := start.Add(time.Duration(i) * 48 * time.Hour)
		address := string(rune('a' + i))
		release.Verify(address, now)
		release.Verify(address, now.Add(time.Hour))
		if !release.Next().Equal(now.Add(wait)) {
			t.Fatalf("recovery %d: %v", i, release.Next())
		}
	}
}

func TestEligibility(t *testing.T) {
	t.Parallel()
	now := time.Unix(1700000000, 0)
	d := Device{
		Name: "prism", Vendor: "Example", Model: "L1", Installed: 1,
		Target: 2, Available: true, Supported: true, Online: true, PowerSource: "Mains", Actuator: true,
		Restore: "previous", Output: "OFF", QuietSince: now.Add(-time.Hour),
	}
	if d.Key() != `"Example"/"L1"/2` {
		t.Fatal(d.Key())
	}
	tests := []struct {
		modify  func(*Device)
		release Release
		retry   time.Time
		reason  string
	}{
		{func(*Device) {}, Release{}, time.Time{}, ""},
		{func(d *Device) { d.Target = 1 }, Release{}, time.Time{}, "no confirmed upgrade"},
		{func(d *Device) { d.Online = false }, Release{}, time.Time{}, "offline"},
		{func(*Device) {}, Release{Hold: "recovery"}, time.Time{}, "release held"},
		{func(*Device) {}, Release{}, now.Add(time.Second), "device cooldown"},
		{func(*Device) {}, Release{Last: now, Recovered: map[string]bool{"sample": true}}, time.Time{}, "observing release"},
		{func(d *Device) { d.QuietSince = now }, Release{}, time.Time{}, "needs one quiet hour"},
		{func(d *Device) { d.PowerSource = "Battery"; d.LowBattery = true }, Release{}, time.Time{}, "low battery"},
		{func(d *Device) { d.PowerSource = "" }, Release{}, time.Time{}, "unknown power source"},
		{func(d *Device) { d.Restore = "on" }, Release{}, time.Time{}, "OFF requires restore previous"},
		{func(d *Device) { d.Output = "ON" }, Release{}, time.Time{}, "output ON"},
		{
			func(d *Device) { d.Output = "ON"; d.MeteredSwitch = true; d.Watts = new(0.0) },
			Release{},
			time.Time{},
			"ON switch requires restore ON",
		},
		{
			func(d *Device) { d.Output = "ON"; d.MeteredSwitch = true; d.Watts = new(3.2) },
			Release{},
			time.Time{},
			"load exceeds 0.5 W",
		},
		{
			func(d *Device) { d.Output = "ON"; d.MeteredSwitch = true },
			Release{},
			time.Time{},
			"standby power unknown",
		},
		{
			func(d *Device) { d.Output = "ON"; d.MeteredSwitch = true; d.Restore = "on"; d.Watts = new(3.2) },
			Release{},
			time.Time{},
			"load exceeds 0.5 W",
		},
		{
			func(d *Device) { d.Output = "ON"; d.MeteredSwitch = true; d.Restore = "on"; d.Watts = new(0.5) },
			Release{},
			time.Time{},
			"",
		},
		{func(d *Device) { d.Output = "" }, Release{}, time.Time{}, "output unknown"},
	}
	for _, tt := range tests {
		dev := d
		tt.modify(&dev)
		if got := dev.Reason(now, tt.release, tt.retry); got != tt.reason {
			t.Errorf("got %q want %q", got, tt.reason)
		}
	}
}
