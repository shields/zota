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
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

const (
	applyMode   = "apply"
	stateTopic  = "zota/state"
	syncTopic   = "zota/sync"
	resumeTopic = "zota/resume"
	responses   = "bridge/response/device/ota_update/"
	root        = "zigbee2mqtt/"
)

var errCheckpoint = errors.New("invalid retained Zota checkpoint")

// Broker provides acknowledged subscriptions and QoS 1 publications.
type Broker interface {
	Subscribe(ctx context.Context, topics []string) error
	Publish(ctx context.Context, topic string, data []byte, retained bool) error
}

// Packet carries one MQTT delivery.
type Packet struct {
	Topic    string
	Data     []byte
	Retained bool
}

// Service owns the single-writer checkpoint and the current connection's observations.
type Service struct {
	Mesh       Mesh
	Journal    Journal
	Apply      bool
	Synced     bool
	Token      string
	broker     Broker
	web        *Web
	lastStatus time.Time
}

func encode(v any) []byte {
	data, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		panic(err)
	}
	return data
}

// Start subscribes before issuing a synchronization marker on the same broker connection.
func Start(ctx context.Context, b Broker, w *Web, mode, token string) (*Service, error) {
	s := &Service{Apply: mode == applyMode, Token: token, broker: b, web: w, Journal: NewJournal()}
	topics := []string{root + "bridge/state", root + "bridge/devices", root + "bridge/groups", stateTopic}
	if s.Apply {
		topics = append(topics, syncTopic, resumeTopic)
		for _, op := range []string{"update", opSchedule, "unschedule"} {
			topics = append(topics, root+responses+op)
		}
	}
	if err := b.Subscribe(ctx, topics); err != nil {
		return nil, err
	}
	if s.Apply {
		if err := b.Publish(ctx, syncTopic, []byte(token), false); err != nil {
			return nil, err
		}
	} else {
		s.Synced = true
	}
	return s, nil
}

func (s *Service) save(ctx context.Context, prior []byte, req *Request) error {
	data := encode(s.Journal)
	if !bytes.Equal(prior, data) {
		if err := s.broker.Publish(ctx, stateTopic, data, true); err != nil {
			return err
		}
	}
	if req != nil {
		return s.broker.Publish(ctx, root+req.Topic, encode(req.Body), false)
	}
	return nil
}

// Handle processes messages in broker order.
func (s *Service) Handle(ctx context.Context, p Packet, now time.Time) error {
	switch p.Topic {
	case stateTopic:
		if !s.Apply || (!s.Synced && p.Retained) {
			var j Journal
			if err := json.Unmarshal(p.Data, &j); err != nil {
				return err
			}
			if j.Releases == nil || j.Cooldowns == nil {
				return errCheckpoint
			}
			for _, r := range j.Releases {
				if r == nil {
					return errCheckpoint
				}
			}
			for address, a := range j.Outside {
				if a == nil || a.Address != address || a.Owned || j.Active != nil && j.Active.Address == address {
					return errCheckpoint
				}
			}
			for _, a := range j.attempts() {
				if a.Address == "" || a.Release == "" {
					return errCheckpoint
				}
				if s.Apply {
					a.gap(now)
				}
			}
			s.Journal = j
		}
		return nil
	case syncTopic:
		if s.Apply && !p.Retained && string(p.Data) == s.Token {
			s.Synced = true
		}
		return nil
	case resumeTopic:
		if s.Apply && s.Synced && !p.Retained {
			key := string(p.Data)
			if r := s.Journal.Releases[key]; r != nil && r.Hold != "" {
				prior := encode(s.Journal)
				delete(s.Journal.Releases, key)
				s.Journal.note(now, "", "", "Operator resumed "+key)
				return s.save(ctx, prior, nil)
			}
		}
		return nil
	}
	topic, ok := strings.CutPrefix(p.Topic, root)
	if !ok {
		return nil
	}
	var before Observation
	if ids := s.Mesh.routes[topic]; len(ids) == 1 {
		if d := s.Mesh.Devices[ids[0]]; d != nil && d.Name == topic {
			before = *d
		}
	}
	replay, err := s.Mesh.Receive(topic, p.Data, p.Retained, now)
	if err != nil {
		return err
	}
	if replay {
		topics := s.Mesh.Topics()
		for i := range topics {
			topics[i] = root + topics[i] + "/#"
		}
		if len(topics) > 0 {
			if err := s.broker.Subscribe(ctx, topics); err != nil {
				return err
			}
		}
	}
	if !s.Apply || !s.Synced {
		return nil
	}
	prior := encode(s.Journal)
	var req *Request
	switch {
	case strings.HasPrefix(topic, responses) && !p.Retained:
		// Other clients may use numeric transaction IDs.
		var envelope map[string]any
		if err := json.Unmarshal(p.Data, &envelope); err != nil {
			return err
		}
		status := stringValue(envelope["status"])
		if failure := []rune(stringValue(envelope["error"])); status != "ok" && len(failure) > 0 {
			status = string(failure[:min(len(failure), 160)])
		}
		tx := stringValue(envelope["transaction"])
		s.Journal.Response(strings.TrimPrefix(topic, responses), status, tx, now)
	case before.Address != "" && len(p.Data) > 0:
		d := s.Mesh.Devices[before.Address]
		req = s.Journal.Report(&s.Mesh, d, before, ReportEvent{d.lastReport, p.Retained}, now)
	case !p.Retained && strings.Contains(topic, "/set"):
		_, attr, _ := strings.Cut(topic+"/", "/set/")
		s.Journal.UserCommand(&s.Mesh, topic, commandFields(strings.TrimSuffix(attr, "/"), p.Data), now)
	case replay:
		for _, a := range s.Journal.attempts() {
			a.gap(now)
		}
	default:
	}
	return s.save(ctx, prior, req)
}

// Step reevaluates deadlines even if devices send no new telemetry.
func (s *Service) Step(ctx context.Context, now time.Time) error {
	mode := "observe"
	if s.Apply {
		mode = applyMode
		if s.Synced {
			prior := encode(s.Journal)
			req := s.Journal.Tick(&s.Mesh, now, s.Token+"-"+strconv.FormatInt(now.UnixNano(), 36))
			if err := s.save(ctx, prior, req); err != nil {
				return err
			}
		}
	}
	if now.Sub(s.lastStatus) >= 5*time.Second {
		snapshot := s.Journal.Snapshot(&s.Mesh, View{Mode: mode, Synced: s.Synced}, now)
		s.web.Set(snapshot)
		if s.lastStatus.IsZero() || now.Unix()/900 != s.lastStatus.Unix()/900 {
			slog.Info("rollout decision", "mode", mode, "decision", snapshot.Decision, "attempts", snapshot.Attempts)
		}
		s.lastStatus = now
	}
	return nil
}
