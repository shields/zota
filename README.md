<!--
Copyright © 2026 Michael Shields

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
-->

# Zota

Zota coordinates firmware updates for Zigbee2MQTT. Run it in observe mode to see which device it would choose and why. Its read-only HTTP page states what Zota is doing or waiting for, names the devices it is waiting for and gives the deadline when one applies. It lists the eligible devices in the order they would start, the progress and pacing of each firmware rollout, and Zota’s recent requests with their results. Below that it ranks devices by rollout priority, after the devices being updated or verified and any device that holds up every update. Search by name or model, or filter to available updates or eligible devices. Expand a row for all eligibility reasons, firmware versions, reported output, power, restore setting and the timing of the quiet hour. All times are UTC. The page also shows Zota’s version and held releases. A device’s bar shows the transfer percentage reported by Zigbee2MQTT. A release’s bar counts verified recoveries against verified and pending devices. Finishing a transfer does not confirm recovery. The page updates as reports arrive.

## Run locally

With a broker on localhost and the default Zigbee2MQTT base topic, run:

```sh
HTTP_ADDR=127.0.0.1:8080 make run
```

Open <http://localhost:8080/>. The listener serves device names and firmware details to anyone who can reach it. Bind it to loopback for local use or restrict access at the network boundary.

| Environment variable             | Default                 | Purpose                                                                                   |
| -------------------------------- | ----------------------- | ----------------------------------------------------------------------------------------- |
| `MQTT_URL`                       | `mqtt://localhost:1883` | MQTT 5 broker. Use `tls://` for TLS with system trust roots.                              |
| `MQTT_USERNAME`, `MQTT_PASSWORD` | empty                   | Broker credentials supplied by the runtime.                                               |
| `ZOTA_MODE`                      | `observe`               | `observe` only subscribes. `apply` can request firmware operations and persist decisions. |
| `HTTP_ADDR`                      | `:8080`                 | HTTP listen address.                                                                      |

Enable Zigbee2MQTT availability and ISO 8601 `last_seen` reporting. Use synchronized clocks. The controller discovers devices, groups and bindings from retained inventory under `zigbee2mqtt`. Shared firmware state is scoped to one bridge per broker topic namespace.

## How devices qualify

**Zota must run continuously for at least one hour before it can start or schedule a new firmware update.** It keeps each device’s quiet timer in memory and starts it when it receives that device’s first report. All quiet timers reset when Zota restarts, MQTT reconnects, bridge availability changes, or the device or group inventory changes.

- Observed use restarts the affected device’s quiet hour. Device and group commands, bound remote actions, output changes, and occupancy and contact transitions count as activity. Standalone lighting-temperature commands (including a five-second fade or a raw Zigbee move-to-temperature command) and color-temperature telemetry preserve the timer. A command that also changes power or brightness, an explicit one-second fade, or a color change in XY or hue/saturation mode counts as use. MQTT publishers can send identical commands. Zota classifies the operation from its contents. Any hour can qualify.
- A candidate must be online, advertise OTA support and report a target version newer than its installed version. An actuator must be OFF with confirmed restore-previous behavior. The exception is a mains-powered, metered switch that is ON and explicitly restores ON. Its reported load must stay between 0 and 0.5 W inclusive for an observed hour. An invalid power reading or a higher draw breaks the standby period. Preflight requires a new report of power, output and restore configuration. Change restore behavior through Zigbee2MQTT when appropriate for the load. Zigbee2MQTT checks for new firmware on its own schedule. When no device is eligible, nothing occupies the mesh and every OTA-capable device has reported, Zota also asks one online mains device that has been quiet for an hour and whose update status is unknown to check, at most once a day.
- Zota prioritizes mains devices, then the device whose last observed use was longest ago. Devices with no observed use tie for first in their power class. A shuffle based on IEEE address and a 15-minute UTC window breaks ties. Renaming a device or replaying its retained telemetry earlier leaves its rank unchanged. Actuator updates start immediately after a fresh report following a state and restore-setting read. A battery device reporting low battery waits. An eligible battery sensor gets a schedule for its next device-initiated check. After 48 hours Zota attempts to remove its own unstarted schedule, then waits seven days before retrying. An unstarted schedule also gives way to a mains device. When one becomes eligible and nothing else occupies the mesh, Zota removes the schedule and starts the mains device once Zigbee2MQTT reports the schedule gone. If the battery device has already begun its download, Zigbee2MQTT refuses the removal and the mains device waits. Zota schedules the battery device again at least one hour later, when no mains device is eligible.
- An active transfer or schedule occupies the mesh, and only Zota’s own unstarted schedule gives way. An unrelated release can proceed during another release’s observation delay. For each vendor, model and target version, the delay after the first verified recovery is 24 hours. Successive distinct devices reduce it to 12 hours, 6 hours, 3 hours, 90 minutes, then 1 hour.
- Recovery requires a fresh report from the device, online and on the target firmware, within one hour of installation, or 48 hours for a battery device. For actuators Zota waits a minute after it sees the new firmware, so a reboot’s brief output change has passed, then reads the output and restore setting again and compares each that was known before the update. An explicit on/off command updates the expected output and starts a new read. After an ambiguous command or a gap in observation the intended output is unknown, and Zota compares only the restore setting. A Zota restart, MQTT reconnect, bridge restart or inventory change during recovery restarts the recovery deadline and the readback. Zigbee2MQTT can include cached attributes in reports, and an output that changes briefly between reports can go undetected. Zota verifies an update started outside Zota the same way, even while its own update is in progress, and starts no update of its own until each one it follows is verified or ends. An update that Zigbee2MQTT reports as scheduled before it transfers stays untracked and blocks other updates only while the schedule or transfer lasts.
- Zota holds a release only for a problem it observes after installation: a wrong output or restore setting, or a device still offline, silent, on other firmware or not answering the read at the recovery deadline. A transfer still unfinished after 48 hours also holds the release when Zigbee2MQTT then reports the device offline. A refused request, a transfer that stops early (a battery device that Zota scheduled keeps its schedule), an unused schedule, a missing preflight reply or firmware not installed within 48 hours skips only that device for 7 days. A device removed from the inventory for 48 hours ends its attempt without a hold or verification. When an actuator is used while Zota transfers its firmware, or its release is held, Zota asks Zigbee2MQTT to abort the transfer and the device waits, without a cooldown, until it qualifies again: unused for a new quiet hour, or the hold resumed. The abort needs Zigbee2MQTT 2.12 or later and takes effect only while blocks are still transferring; a transfer that finishes anyway is verified as usual. A hold also cancels Zota’s unstarted schedule for that release, without a cooldown.

## State and operation

Run one apply instance with broker persistence enabled. Zota records its attempt, the updates started outside Zota that it follows, release history, holds, device cooldowns and its 40 most recent actions in the QoS 1 retained message `zota/state`. An observe instance shows the recent actions of the apply instance from that message. It waits for the broker's checkpoint acknowledgement before sending a non-retained OTA request. On reconnect it restores the checkpoint and resubscribes to inventory, device reports and commands. A lost acknowledgement can leave an uncertain attempt visible until its deadline. Include the broker’s retained database in backups.

Observe mode needs read access to `zota/state`, the bridge state, devices and groups, and the discovered device and group topic trees (including commands and availability). Apply mode also needs:

| Operation      | MQTT topics                                                                                                            |
| -------------- | ---------------------------------------------------------------------------------------------------------------------- |
| Read and write | `zota/state`, `zota/sync`                                                                                              |
| Read           | `zota/resume` and `zigbee2mqtt/bridge/response/device/ota_update/{update,schedule,unschedule}`                         |
| Write          | `zigbee2mqtt/+/get` and `zigbee2mqtt/bridge/request/device/ota_update/{check,update,update/abort,schedule,unschedule}` |

Each brace-delimited operation above represents a separate topic in a broker ACL. The controller addresses reads by IEEE address. Its account needs no device `/set` permission. Verify read access to the checkpoint and device traffic when commissioning the broker. Some brokers silently filter subscriptions.

After investigating a release hold, an operator can publish the exact release key shown on the status page as a plain, non-retained payload to `zota/resume`. Give this permission to a separate operator account. Resuming clears the release’s history so pacing starts with a new first recovery. A hold also ends without an operator when Zota later verifies the device that caused it on the held firmware, such as after an update from the Zigbee2MQTT frontend. The release keeps its history, including that recovery. A hold that more than one device caused stays until an operator resumes the release.

`GET /healthz` checks the HTTP process. `GET /readyz` returns 200 once bridge inventory and group metadata are available and checkpoint synchronization is complete in apply mode. `GET /metrics` exposes gauges for held releases, eligible devices and the number of updates Zota follows (`zota_active_attempt`), its own and any started outside Zota. `GET /events` streams updates for the status page.

## Development

Use the Go version in `go.mod`. The test suite starts a disposable local Mosquitto broker and needs `mosquitto` and `mosquitto_pub` on PATH. Install npm and GitHub CLI with the actions-lock extension. `make install` installs Prettier from the lockfile in `tools/format`.

```sh
make install
make lint test build
make test-image
```

The image test uses Docker. It builds a non-root Distroless image with ko, starts it with a disposable broker and synthetic inventory, and exercises the status and monitoring endpoints. `make image` loads `ko.local/zota:latest` into the local Docker daemon. For each revision on `main`, CI builds the multi-platform image once, runs the image test against its amd64 variant and copies the image and its SBOMs unchanged to GHCR.

Licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE).
