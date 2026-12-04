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
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"
)

var (
	errDenied = errors.New("broker refused MQTT operation")
	errLost   = errors.New("MQTT connection interrupted")
	errMode   = errors.New("mode must be observe or apply")
	errURL    = errors.New("broker must be an mqtt or tls URL without embedded credentials")
)

type transport struct{ manager mqttManager }

type mqttManager interface {
	Publish(ctx context.Context, p *paho.Publish) (*paho.PublishResponse, error)
	Subscribe(ctx context.Context, s *paho.Subscribe) (*paho.Suback, error)
}

func (t transport) Subscribe(ctx context.Context, topics []string) error {
	opts := make([]paho.SubscribeOptions, 0, len(topics))
	for _, topic := range topics {
		opts = append(opts, paho.SubscribeOptions{Topic: topic, QoS: 1})
	}
	ack, err := t.manager.Subscribe(ctx, &paho.Subscribe{Subscriptions: opts})
	if err != nil {
		return err
	}
	for _, reason := range ack.Reasons {
		if reason >= 128 {
			return fmt.Errorf("%w: SUBACK %d", errDenied, reason)
		}
	}
	return nil
}

func (t transport) Publish(ctx context.Context, topic string, data []byte, retained bool) error {
	ack, err := t.manager.Publish(ctx, &paho.Publish{Topic: topic, Payload: data, QoS: 1, Retain: retained})
	if err != nil {
		return err
	}
	if ack.ReasonCode >= 128 {
		return fmt.Errorf("%w: PUBACK %d", errDenied, ack.ReasonCode)
	}
	return nil
}

// Config selects the broker and operating mode.
type Config struct{ BrokerURL, Username, Password, Mode string }

func (c Config) clientConfig(ctx context.Context, incoming chan<- Packet) (autopaho.ClientConfig, error) {
	var cfg autopaho.ClientConfig
	if c.Mode != "observe" && c.Mode != applyMode {
		return cfg, errMode
	}
	brokerURL, err := url.Parse(c.BrokerURL)
	if err != nil || brokerURL.Host == "" || brokerURL.User != nil ||
		(brokerURL.Scheme != "mqtt" && brokerURL.Scheme != "tls") {
		return cfg, errURL
	}
	cfg.ServerUrls = []*url.URL{brokerURL}
	cfg.KeepAlive = 30
	cfg.CleanStartOnInitialConnection = true
	cfg.ConnectUsername = c.Username
	cfg.ConnectPassword = []byte(c.Password)
	cfg.ClientID = "zota-" + c.Mode
	cfg.OnConnectionDown = func() bool { return false }
	cfg.OnConnectError = func(err error) { slog.Error("MQTT connection failed", "error", err) }
	cfg.OnPublishReceived = []func(paho.PublishReceived) (bool, error){func(r paho.PublishReceived) (bool, error) {
		p := r.Packet
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case incoming <- Packet{p.Topic, p.Payload, p.Retain}:
			return true, nil
		}
	}}
	return cfg, nil
}

// Run restores subscriptions and observation history on each connection.
func Run(ctx context.Context, w *Web, c Config) error {
	for ctx.Err() == nil {
		w.Set(Status{
			Mode: c.Mode, Decision: "Connecting to MQTT", Updated: time.Now().UTC().Format(time.DateTime),
			Detail: "Zota has no broker connection, so it sees no devices and starts nothing. Every device needs a " +
				"new quiet hour once it reconnects.",
		})
		err := session(ctx, w, c)
		if !errors.Is(err, errLost) {
			return err
		}
		slog.Warn("MQTT disconnected; restarting observation")
	}
	return nil
}

func session(ctx context.Context, w *Web, c Config) error {
	return connectedSession(ctx, w, c, autopaho.NewConnection)
}

func connectedSession(ctx context.Context, w *Web, c Config,
	connect func(context.Context, autopaho.ClientConfig) (*autopaho.ConnectionManager, error),
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	incoming := make(chan Packet, 512)
	cfg, err := c.clientConfig(ctx, incoming)
	if err != nil {
		return err
	}
	manager, err := connect(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { cancel(); <-manager.Done() }()
	if err = manager.AwaitConnection(ctx); err != nil {
		return cmp.Or(ctx.Err(), err)
	}
	return runConnected(ctx, transport{manager}, w, c.Mode, manager.Done(), incoming)
}

func runConnected(ctx context.Context, b Broker, w *Web, mode string,
	done <-chan struct{}, incoming <-chan Packet,
) error {
	var nonce [16]byte
	rand.Read(nonce[:])
	s, err := Start(ctx, b, w, mode, hex.EncodeToString(nonce[:]))
	if err != nil {
		return err
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	return s.loop(ctx, done, incoming, tick.C)
}

func (s *Service) loop(ctx context.Context, done <-chan struct{}, incoming <-chan Packet,
	ticks <-chan time.Time,
) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-done:
			return errLost
		case p := <-incoming:
			if err := s.Handle(ctx, p, time.Now()); err != nil {
				return err
			}
		case now := <-ticks:
			if err := s.Step(ctx, now); err != nil {
				return err
			}
		}
	}
}
