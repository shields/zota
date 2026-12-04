# Copyright © 2026 Michael Shields
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -eu

broker_image='eclipse-mosquitto:2.1.4-alpine@sha256:fa12172a051310efe5bcb7a6a11b77bd5faacb82cbacd7742aa758bf024fd8e4'
broker=$(docker run -d -p 127.0.0.1::8080 "$broker_image" mosquitto)
app=''
cleanup() {
    if [ -n "$app" ]; then docker rm -f "$app" >/dev/null; fi
    docker rm -f "$broker" >/dev/null
}
trap cleanup EXIT
app=$(docker run -d --network "container:$broker" --read-only --cap-drop ALL ko.local/zota:latest)
address=$(docker port "$broker" 8080/tcp)
publish() {
    docker exec "$broker" mosquitto_pub -q 1 -r -t "zigbee2mqtt/$1" -m "$2"
}
for _ in $(seq 1 30); do
    if docker exec "$broker" mosquitto_pub -q 1 -t smoke/ready -m ready >/dev/null 2>&1; then break; fi
    sleep 1
done
publish bridge/devices '[{"friendly_name":"prism","ieee_address":"a","type":"Router","power_source":"Mains","definition":{"vendor":"Example","model":"P1","supports_ota":true}}]'
publish bridge/groups '[]'
publish bridge/state '{"state":"online"}'
for _ in $(seq 1 30); do
    if curl -fs "http://$address/readyz" >/dev/null; then break; fi
    sleep 1
done
curl -fsS "http://$address/healthz" >/dev/null
curl -fsS "http://$address/readyz" >/dev/null
page=$(curl -fsS "http://$address/")
printf '%s' "$page" | grep -q 'observe'
printf '%s' "$page" | grep -q '>prism<'
printf '%s' "$page" | grep -qF "Version $VERSION<"
metrics=$(curl -fsS "http://$address/metrics")
printf '%s\n' "$metrics" | grep -q '^zota_active_attempt 0$'
test "$(docker image inspect --format '{{.Config.User}}' ko.local/zota:latest)" = '65532'
