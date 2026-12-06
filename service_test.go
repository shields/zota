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
	"strings"
	"testing"
	"time"
)

type fakeBroker struct {
	errSub, errPub error
	sent           []Packet
}

func (b *fakeBroker) Subscribe(context.Context, []string) error { return b.errSub }
func (b *fakeBroker) Publish(_ context.Context, topic string, data []byte, retained bool) error {
	b.sent = append(b.sent, Packet{topic, data, retained})
	return b.errPub
}

func TestService(t *testing.T) {
	t.Parallel()
	now := time.Now()
	b := new(fakeBroker)
	ctx := t.Context()
	web := new(Web)
	failure := errors.New("unavailable")
	b.errSub = failure
	if _, err := Start(ctx, b, web, "apply", "z"); err == nil {
		t.Fatal("subscribe")
	}
	b.errSub = nil
	b.errPub = failure
	if _, err := Start(ctx, b, web, "apply", "z"); err == nil {
		t.Fatal("fence")
	}
	b.errPub = nil
	s, err := Start(ctx, b, web, "apply", "z")
	if err != nil {
		t.Fatal(err)
	}
	handle := func(topic, payload string, retained bool) error {
		return s.Handle(ctx, Packet{topic, []byte(payload), retained}, now)
	}
	send := func(topic, payload string, retained bool) {
		t.Helper()
		if handleErr := handle(topic, payload, retained); handleErr != nil {
			t.Fatal(handleErr)
		}
	}
	for _, bad := range []string{
		"bad", "{}", `{"Releases":{"x":null},"Cooldowns":{}}`,
		`{"Releases":{},"Cooldowns":{},"Active":{}}`,
	} {
		if handle(stateTopic, bad, true) == nil {
			t.Fatal(bad)
		}
	}
	j := NewJournal()
	j.Active = &Attempt{Address: "a", Release: "P", Stage: sent}
	j.Releases["P"] = &Release{Hold: "expired"}
	send(stateTopic, string(encode(j)), true)
	if !s.Journal.Active.Uncertain {
		t.Fatal("missed gap")
	}
	send(syncTopic, "z", false)
	send(resumeTopic, "P", true)
	send(resumeTopic, "P", false)
	send(resumeTopic, "P", false)
	if len(s.Journal.Releases) != 0 {
		t.Fatal("resume")
	}
	send("other", "", false)
	send(root+"bridge/devices", catalog, true)
	send(root+"bridge/groups", groups, true)
	b.errSub = failure
	if handle(root+"bridge/state", `{"state":"online"}`, true) == nil {
		t.Fatal("resubscribe")
	}
	b.errSub = nil
	send(root+"bridge/state", `{"state":"offline"}`, false)
	send(root+"bridge/state", `{"state":"online"}`, false)
	send(root+"bridge/groups", "[]", true)
	if handle(root+"bridge/groups", "bad", false) == nil || handle(root+responses+"update", "bad", false) == nil {
		t.Fatal("invalid JSON")
	}
	send(root+responses+"schedule", `{"transaction":123,"status":"ok"}`, false)
	send(root+"a/set/state", "ON", false)
	send(root+"a/set", "bad", false)
	s.Journal.Active = nil
	send(root+"exhibit/prism", report, true)
	send(root+"exhibit/prism/availability", `{"state":"online"}`, true)
	send(root+"wand", `{"contact":false}`, true)
	now = now.Add(time.Hour)
	b.errPub = failure
	if s.Step(ctx, now) == nil {
		t.Fatal("checkpoint not saved")
	}
	b.errPub = nil
	s.Journal.Active = nil
	if stepErr := s.Step(ctx, now); stepErr != nil {
		t.Fatal(stepErr)
	}
	n := len(b.sent)
	if !b.sent[n-2].Retained || b.sent[n-1].Topic != root+"a/get" {
		t.Fatal(b.sent[n-2:])
	}
	now = now.Add(time.Second)
	fresh := strings.Replace(report, "2020-01-01T00:00:00Z", now.UTC().Format(time.RFC3339Nano), 1)
	send(root+"exhibit/prism", fresh, false)
	n = len(b.sent)
	checkpoint := b.sent[n-2]
	if checkpoint.Topic != stateTopic || b.sent[n-1].Topic != root+otaPath+"update" {
		t.Fatal("unsafe ordering")
	}
	send(root+responses+"update", `{"transaction":"`+s.Journal.Active.Transaction+`","status":"error","error":"no route"}`,
		false)
	if last := s.Journal.History[len(s.Journal.History)-1]; s.Journal.Active != nil || last.Kind != deferred ||
		last.Text != "Zigbee2MQTT refused the update request (no route); retrying after 7 days" {
		t.Fatal(last)
	}
	s, err = Start(ctx, b, web, "apply", "other")
	if err != nil {
		t.Fatal(err)
	}
	send(stateTopic, string(checkpoint.Data), true)
	send(syncTopic, "other", false)
	if s.Journal.Active.Stage != sent {
		t.Fatal("lost pending update")
	}
	s, err = Start(ctx, b, web, "observe", "o")
	if err != nil {
		t.Fatal(err)
	}
	n = len(b.sent)
	send(stateTopic, string(checkpoint.Data), true)
	if s.Journal.Active.Stage != sent {
		t.Fatal("observer lost active attempt")
	}
	send(root+"bridge/state", `{"state":"online"}`, true)
	if err := s.Step(ctx, now); err != nil || len(b.sent) != n {
		t.Fatal("observer wrote")
	}
}

func TestEncodeRejectsUnsupported(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Error("invalid value encoded")
		}
	}()
	encode(make(chan int))
}

func TestRestoreRestartsRecovery(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ctx := t.Context()
	j := NewJournal()
	j.Active = &Attempt{
		Address: "a", Release: "P", Stage: recovering, Since: now.Add(-59 * time.Minute), ReadAt: now.Add(-time.Second),
		ReadState: true, ReadRestore: true,
	}
	for _, mode := range []string{"apply", "observe"} {
		s, err := Start(ctx, new(fakeBroker), new(Web), mode, "z")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Handle(ctx, Packet{stateTopic, encode(j), true}, now); err != nil {
			t.Fatal(err)
		}
		a := s.Journal.Active
		restarted := a.Since.Equal(now) && a.ReadAt.IsZero() && !a.ReadState && !a.ReadRestore && a.Uncertain
		if restarted != (mode == "apply") {
			t.Fatal(mode, a)
		}
	}
}

func TestReplayRestartsRecovery(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ctx := t.Context()
	s, err := Start(ctx, new(fakeBroker), new(Web), applyMode, "z")
	if err != nil {
		t.Fatal(err)
	}
	s.Synced = true
	s.Journal.Active = &Attempt{
		Address: "a", Release: "P", Stage: recovering, Since: now.Add(-59 * time.Minute), ReadAt: now.Add(-time.Second),
		ReadState: true, ReadRestore: true,
	}
	for i, p := range []Packet{
		{root + "bridge/state", []byte(`{"state":"online"}`), true},
		{root + "bridge/devices", []byte(catalog), true},
		{root + "bridge/groups", []byte(groups), true},
	} {
		if err := s.Handle(ctx, p, now); err != nil {
			t.Fatal(err)
		}
		a := s.Journal.Active
		restarted := a.Since.Equal(now) && a.ReadAt.IsZero() && !a.ReadState && !a.ReadRestore && a.Uncertain
		if restarted != (i == 2) {
			t.Fatal(p.Topic, a)
		}
	}
}
