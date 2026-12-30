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
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"sync"
	"time"
)

//go:embed status.html
var assets embed.FS

var processStart = time.Now()

var page = template.Must(template.ParseFS(assets, "status.html"))

// DeviceRow describes the current decision for a device.
type DeviceRow struct {
	Name, Model, Version, Decision, Eligibility, QuietSince, Next string
	QuietCause, PowerSource, Output, Restore, Load, Last          string
	Online, UpdateAvailable                                       bool
	Reasons                                                       []string
	Transfer                                                      *float64
}

// HoldRow names a held release by the key that resumes it.
type HoldRow struct{ Key, Reason string }

// ReleaseRow summarizes the rollout of one firmware version.
type ReleaseRow struct {
	Name, Outlook     string
	Verified, Pending int
}

// Total counts only devices verified or pending for this release. The inventory can change during a rollout.
func (r ReleaseRow) Total() int {
	return r.Verified + r.Pending
}

// HistoryRow describes one recorded action.
type HistoryRow struct{ At, Device, Text, Kind string }

// Status is an immutable snapshot for HTTP readers.
type Status struct {
	Mode, Decision, Detail, Attempt, Updated, Version string
	Ready                                             bool
	Waiting, Queue                                    []string
	WaitingMore, QueueMore                            int
	Devices                                           []DeviceRow
	Holds                                             []HoldRow
	Releases                                          []ReleaseRow
	History, Older                                    []HistoryRow
	Uptime                                            time.Duration
}

// Web serves the latest snapshot and signals connected browsers on changes.
type Web struct {
	Version string
	mu      sync.Mutex
	status  Status
	changed chan struct{}
}

// Set publishes a complete snapshot.
func (w *Web) Set(s Status) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status = s
	if w.changed != nil {
		close(w.changed)
	}
	w.changed = make(chan struct{})
}

func (w *Web) snapshot() (Status, <-chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.changed == nil {
		w.changed = make(chan struct{})
	}
	s := w.status
	s.Uptime = time.Since(processStart).Truncate(time.Second)
	s.Version = w.Version
	return s, w.changed
}

// Handler exposes the status, event stream, and probes on the same listener.
func (w *Web) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(rw http.ResponseWriter, _ *http.Request) {
		s, _ := w.snapshot()
		rw.Header().Set("Content-Type", "text/html; charset=utf-8")
		rw.Header().Set("Cache-Control", "no-store")
		if err := page.ExecuteTemplate(rw, "status.html", s); err != nil {
			return
		}
	})
	mux.HandleFunc("GET /healthz", func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(rw http.ResponseWriter, _ *http.Request) {
		s, _ := w.snapshot()
		if !s.Ready {
			rw.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	mux.HandleFunc("GET /metrics", w.metrics)
	mux.HandleFunc("GET /events", w.events)
	return mux
}

// EligibleCount counts devices that satisfy the rollout policy.
func (s Status) EligibleCount() int {
	eligible := 0
	for _, d := range s.Devices {
		if d.Decision == eligibleStatus {
			eligible++
		}
	}
	return eligible
}

func (w *Web) metrics(rw http.ResponseWriter, _ *http.Request) {
	s, _ := w.snapshot()
	active := 0
	if s.Attempt != "" {
		active = 1
	}
	rw.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, err := fmt.Fprintf(rw, "# TYPE zota_held_releases gauge\nzota_held_releases %d\n"+
		"# TYPE zota_active_attempt gauge\nzota_active_attempt %d\n"+
		"# TYPE zota_eligible_devices gauge\nzota_eligible_devices %d\n", len(s.Holds), active, s.EligibleCount())
	if err != nil {
		return
	}
}

// Event streams end a line at CR, LF or CRLF, so each one needs its own data prefix.
var eventLines = strings.NewReplacer("\r\n", "\ndata: ", "\r", "\ndata: ", "\n", "\ndata: ")

func (w *Web) events(rw http.ResponseWriter, r *http.Request) { w.stream(rw, r, page) }

func (w *Web) stream(rw http.ResponseWriter, r *http.Request, view *template.Template) {
	rw.Header().Set("Content-Type", "text/event-stream")
	rw.Header().Set("Cache-Control", "no-store")
	for {
		s, changed := w.snapshot()
		var b strings.Builder
		if err := view.ExecuteTemplate(&b, "panel", s); err != nil {
			http.Error(rw, "Status unavailable", http.StatusInternalServerError)
			return
		}
		if _, err := rw.Write([]byte("data: " + eventLines.Replace(b.String()) + "\n\n")); err != nil {
			return
		}
		if err := http.NewResponseController(rw).Flush(); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		}
	}
}
