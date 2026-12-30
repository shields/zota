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
	"context"
	"errors"
	"html/template"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type brokenWriter struct{ http.ResponseWriter }

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }
func TestWeb(t *testing.T) {
	t.Parallel()
	w := &Web{Version: "20261203.1"}
	_, initial := w.snapshot()
	w.Set(Status{Mode: "Observe"})
	select {
	case <-initial:
	default:
		t.Fatal("initial snapshot did not wake")
	}
	h := w.Handler()
	check := func(path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, path, nil))
		if rw.Code != want {
			t.Fatalf("%s: %d", path, rw.Code)
		}
		return rw
	}
	check("/healthz", 200)
	check("/readyz", 503)
	check("/missing", 404)
	w.Set(Status{
		Mode: "observe", Ready: true, Detail: "<why>", Waiting: []string{"silent"}, WaitingMore: 2,
		Queue: []string{"first"}, QueueMore: 3, Holds: []HoldRow{{"key", "mismatch"}},
		Releases: []ReleaseRow{{Name: "Example P", Verified: 1, Pending: 2, Outlook: "Observing"}},
		History:  []HistoryRow{{"2026-12-04 08:00", "prism", "Verified", verified}},
		Older:    []HistoryRow{{At: "2026-12-03 08:00", Text: "Resumed"}},
		Devices: []DeviceRow{
			{
				Name: "<example>", Decision: eligibleStatus, Eligibility: "Eligible", Next: "09:00 UTC", Last: "Scheduled",
				UpdateAvailable: true, Reasons: []string{"Quiet for an hour"},
			},
			{
				Decision: "output ON", Eligibility: "In use", Reasons: []string{"output ON", "release held"},
				Load: "15 W", Output: "ON", Restore: previous,
			},
		},
	})
	check("/readyz", 200)
	body := check("/", 200).Body.String()
	for _, want := range []string{
		`data-name="&lt;example&gt;"`, `data-eligible="true" data-update="true"`, `data-eligible="false" data-update="false"`,
		"Version 20261203.1", "1 of 2 eligible", ">Eligible<", ">In use<", "release held", "output ON", "15 W", "+1 more",
		`<p class="detail">&lt;why&gt;</p>`, "<li>silent</li></ul><small>and 2 more",
		"<li>first</li></ol><small>and 3 more</small>",
		"<code>key</code> · mismatch", "<strong>Example P</strong> · 1 verified · 2 pending",
		`<progress aria-label="Verified devices for Example P" max="3" value="1"></progress>Observing`,
		`<li data-kind="verified"><time>2026-12-04 08:00</time><span><strong>prism</strong> · Verified</span></li>`,
		`Earlier activity (1)</summary><ol class="history"><li data-kind=""><time>2026-12-03 08:00</time><span>Resumed<`,
		"<dd>09:00 UTC</dd>", "<dt>Last action</dt><dd>Scheduled</dd>",
	} {
		if !strings.Contains(body, want) {
			t.Fatal(want)
		}
	}
	if strings.Contains(body, "Firmware transfer for") {
		t.Fatal("unexpected transfer")
	}
	w.Set(Status{Devices: []DeviceRow{{Name: "Lamp", Transfer: new(0.0)}}})
	const zero = `<progress aria-label="Firmware transfer for Lamp" max="100" value="0"></progress>`
	if !strings.Contains(check("/", 200).Body.String(), zero) {
		t.Fatal("missing zero transfer")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/events", nil)
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, req)
	if !strings.Contains(rw.Body.String(), "data: ") || !strings.Contains(rw.Body.String(), "Uptime ") ||
		!strings.Contains(rw.Body.String(), "Version 20261203.1") {
		t.Fatal(rw.Body)
	}
	w.Set(Status{Detail: "one\rtwo\r\nthree\nfour"})
	rw = httptest.NewRecorder()
	h.ServeHTTP(rw, req)
	if body := rw.Body.String(); strings.ContainsRune(body, '\r') ||
		!strings.Contains(body, "one\ndata: two\ndata: three\ndata: four") {
		t.Fatal(body)
	}
	w.Set(Status{
		Attempts: []string{"fixture", "second"}, Holds: []HoldRow{{Key: "held"}},
		Devices: []DeviceRow{{Decision: "eligible"}},
	})
	metrics := check("/metrics", 200).Body.String()
	for _, metric := range []string{"zota_eligible_devices 1", "zota_active_attempt 2", "zota_held_releases 1"} {
		if !strings.Contains(metrics, "\n"+metric+"\n") {
			t.Fatal(metrics)
		}
	}
	broken := brokenWriter{httptest.NewRecorder()}
	h.ServeHTTP(broken, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	h.ServeHTTP(broken, req)
	h.ServeHTTP(broken, httptest.NewRequest(http.MethodGet, "/", nil))
	w.stream(rw, req, template.New("invalid"))
	w.events(struct{ http.ResponseWriter }{httptest.NewRecorder()}, req)
}
