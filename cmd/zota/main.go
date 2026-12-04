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

// Command zota runs a Zigbee2MQTT firmware coordinator.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"msrl.dev/zota"
)

var version = "dev"

func serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	broker := os.Getenv("MQTT_URL")
	if broker == "" {
		broker = "mqtt://localhost:1883"
	}
	mode := os.Getenv("ZOTA_MODE")
	if mode == "" {
		mode = "observe"
	}
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	web := &zota.Web{Version: version}
	server := &http.Server{
		Handler: web.Handler(), ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	result := make(chan error, 2)
	go func() { result <- server.Serve(listener) }()
	go func() {
		result <- zota.Run(ctx, web, zota.Config{
			BrokerURL: broker, Username: os.Getenv("MQTT_USERNAME"),
			Password: os.Getenv("MQTT_PASSWORD"), Mode: mode,
		})
	}()
	first := <-result
	cancel()
	closeErr := server.Close()
	second := <-result
	return errors.Join(shutdownError(first), shutdownError(second), closeErr)
}

func shutdownError(err error) error {
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

var exitProcess = os.Exit

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := serve(ctx)
	stop()
	if err != nil {
		slog.Error("Zota stopped", "error", err)
		exitProcess(1)
	}
}
