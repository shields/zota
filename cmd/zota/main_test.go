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

package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestServe(t *testing.T) {
	t.Setenv("HTTP_ADDR", "invalid")
	t.Setenv("MQTT_URL", "")
	t.Setenv("ZOTA_MODE", "")
	called := false
	original := exitProcess
	exitProcess = func(code int) { called = code == 1 }
	defer func() { exitProcess = original }()
	main()
	if !called {
		t.Fatal("expected error")
	}
	t.Setenv("HTTP_ADDR", "127.0.0.1:0")
	t.Setenv("ZOTA_MODE", "bad")
	if serve(t.Context()) == nil {
		t.Fatal("invalid mode")
	}
	t.Setenv("ZOTA_MODE", "observe")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := serve(ctx); shutdownError(err) != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	t.Setenv("HTTP_ADDR", addr)
	t.Setenv("MQTT_URL", "mqtt://127.0.0.1:1")
	ctx, cancel = context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- serve(ctx) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		select {
		case err := <-served:
			t.Fatal("serve exited early: ", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
		resp, getErr := http.Get("http://" + addr + "/healthz")
		if getErr == nil {
			resp.Body.Close()
			break
		}
	}
	cancel()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	t.Setenv("HTTP_ADDR", "")
	t.Setenv("MQTT_URL", "invalid")
	if serve(t.Context()) == nil {
		t.Fatal("invalid broker")
	}
	if shutdownError(http.ErrServerClosed) != nil || shutdownError(context.Canceled) != nil {
		t.Fatal("graceful shutdown")
	}
}
