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
	"fmt"
	"io"
	"net"
	"os/exec"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"
)

type fakeManager struct {
	failure error
	code    byte
}

func (f fakeManager) Publish(context.Context, *paho.Publish) (*paho.PublishResponse, error) {
	return &paho.PublishResponse{ReasonCode: f.code}, f.failure
}

func (f fakeManager) Subscribe(context.Context, *paho.Subscribe) (*paho.Suback, error) {
	return &paho.Suback{Reasons: []byte{f.code}}, f.failure
}

func TestMQTTFailures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, f := range []fakeManager{{errDenied, 0}, {nil, 128}, {nil, 0}} {
		b := transport{f}
		bad := f.failure != nil || f.code >= 128
		if (b.Subscribe(ctx, []string{"fixture"}) != nil) != bad || (b.Publish(ctx, "fixture", nil, false) != nil) != bad {
			t.Fatal(f)
		}
	}
	c := Config{Mode: "unknown"}
	w := new(Web)
	if !errors.Is(Run(ctx, w, c), errMode) {
		t.Fatal("mode accepted")
	}
	c.Mode = "apply"
	if !errors.Is(Run(ctx, w, c), errURL) {
		t.Fatal("URL accepted")
	}
	c.BrokerURL = "mqtt://localhost"
	fail := func(context.Context, autopaho.ClientConfig) (*autopaho.ConnectionManager, error) {
		return nil, errDenied
	}
	if !errors.Is(connectedSession(ctx, w, c, fail), errDenied) {
		t.Fatal("connect error lost")
	}
	if !errors.Is(runConnected(ctx, &fakeBroker{errSub: errDenied}, w, c.Mode, nil, nil), errDenied) {
		t.Fatal("subscription failure")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := Run(canceled, w, c); err != nil {
		t.Fatal(err)
	}
	cfg, _ := c.clientConfig(canceled, nil)
	cfg.OnConnectError(errDenied)
	if cfg.OnConnectionDown() {
		t.Fatal("old session reused")
	}
	if _, err := cfg.OnPublishReceived[0](paho.PublishReceived{Packet: &paho.Publish{}}); err == nil {
		t.Fatal("late callback")
	}
	s := &Service{web: w, broker: &fakeBroker{errPub: errDenied}, Apply: true, Synced: true, Journal: NewJournal()}
	if err := s.loop(canceled, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	if !errors.Is(s.loop(ctx, done, nil, nil), errLost) {
		t.Fatal("missing loss")
	}
	incoming := make(chan Packet, 1)
	incoming <- Packet{Topic: root + "bridge/groups", Data: []byte("bad")}
	if s.loop(ctx, nil, incoming, nil) == nil {
		t.Fatal("invalid message ignored")
	}
	now := time.Now()
	s.Mesh = Mesh{Online: true, inventory: []entry{}, groups: []group{}, Devices: map[string]*Observation{"a": {}}}
	s.Journal.Active = &Attempt{Address: "a", Stage: checking, Since: now.Add(-time.Hour)}
	ticks := make(chan time.Time, 1)
	ticks <- now
	if s.loop(ctx, nil, nil, ticks) == nil {
		t.Fatal("checkpoint error ignored")
	}
}

func TestBroker(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	listener.Close()
	cmd := exec.CommandContext(ctx, "mosquitto", "-p", port)
	cmd.Stdout = io.Discard
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("broker startup timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
	publish := func(topic, data string) {
		t.Helper()
		pub := exec.CommandContext(ctx, "mosquitto_pub", "-h", "127.0.0.1", "-p", port,
			"-t", root+topic, "-m", data, "-r", "-q", "1")
		if err := pub.Run(); err != nil {
			t.Fatal(err)
		}
	}
	publish("bridge/devices", catalog)
	publish("bridge/groups", groups)
	publish("bridge/state", `{"state":"online"}`)
	publish("exhibit/prism", report)
	publish("exhibit/prism/availability", `{"state":"online"}`)
	w := new(Web)
	result := make(chan error, 1)
	go func() { result <- Run(ctx, w, Config{Mode: "apply", BrokerURL: "mqtt://127.0.0.1:" + port}) }()
	for {
		s, ch := w.snapshot()
		if s.Ready && len(s.Devices) == 2 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("snapshot timeout")
		case err := <-result:
			t.Fatalf("worker stopped: %v", err)
		case <-ch:
		case <-time.After(25 * time.Millisecond):
		}
	}
	cmd.Process.Kill()
	cmd.Wait()
	for {
		s, _ := w.snapshot()
		if !s.Ready {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("stale readiness")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(fmt.Errorf("shutdown: %w", err))
	}
}
