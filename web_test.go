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
	w := new(Web)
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
	w.Set(Status{Mode: "Observe", Ready: true, Devices: []DeviceRow{{Name: "<example>"}}})
	check("/readyz", 200)
	if !strings.Contains(check("/", 200).Body.String(), "&lt;example&gt;") {
		t.Fatal("unsafe name")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/events", nil)
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, req)
	if !strings.Contains(rw.Body.String(), "data: ") || !strings.Contains(rw.Body.String(), "Uptime ") {
		t.Fatal(rw.Body)
	}
	w.Set(Status{Attempt: "fixture", Holds: []string{"held"}, Devices: []DeviceRow{{Decision: "eligible"}}})
	metrics := check("/metrics", 200).Body.String()
	for _, metric := range []string{"zota_eligible_devices 1", "zota_active_attempt 1", "zota_held_releases 1"} {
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
