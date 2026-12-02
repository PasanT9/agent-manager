// Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
//
// Choreo Labs licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package websocket

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// registerGateway connects a loopback WebSocket and registers its server side with the manager as
// the connection of gatewayID; the returned client is the gateway's end.
func registerGateway(t *testing.T, m *Manager, gatewayID string) (*Connection, *websocket.Conn) {
	t.Helper()
	serverConns := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		serverConns <- c
	}))
	t.Cleanup(srv.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	server := <-serverConns
	t.Cleanup(func() { _ = server.Close() })
	conn, err := m.Register(gatewayID, NewWebSocketTransport(server), "")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	return conn, client
}

// A reply goes to the connection of the gateway that sent the message and to no other one.
func TestConnection_SendJSONAnswersOnlyTheSendingConnection(t *testing.T) {
	m := NewManager(DefaultManagerConfig(), nil)
	t.Cleanup(m.Shutdown)
	connA, clientA := registerGateway(t, m, "gateway-a")
	_, clientB := registerGateway(t, m, "gateway-b")

	ack := map[string]any{"type": "cost.ack", "payload": map[string]any{"source": "s", "seq": 3, "status": "applied"}}
	if err := connA.SendJSON(ack); err != nil {
		t.Fatalf("SendJSON: %v", err)
	}

	_ = clientA.SetReadDeadline(time.Now().Add(5 * time.Second))
	var got map[string]any
	if err := clientA.ReadJSON(&got); err != nil {
		t.Fatalf("the sending gateway got no reply: %v", err)
	}
	if got["type"] != "cost.ack" || got["payload"].(map[string]any)["status"] != "applied" {
		t.Fatalf("unexpected reply %v", got)
	}
	_ = clientB.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, msg, err := clientB.ReadMessage(); err == nil {
		t.Fatalf("another gateway received %s", msg)
	}
}

// A reply on a connection that is closed fails with an error and never panics.
func TestConnection_SendJSONOnAClosedConnectionFails(t *testing.T) {
	m := NewManager(DefaultManagerConfig(), nil)
	t.Cleanup(m.Shutdown)
	conn, _ := registerGateway(t, m, "gateway-a")
	_ = conn.Close(websocket.CloseNormalClosure, "bye")

	if err := conn.SendJSON(map[string]string{"type": "cost.ack"}); !errors.Is(err, ErrConnectionClosed) {
		t.Fatalf("expected ErrConnectionClosed, got %v", err)
	}
}

// A message that cannot be encoded is an error, not a write.
func TestConnection_SendJSONRejectsAnUnencodableMessage(t *testing.T) {
	m := NewManager(DefaultManagerConfig(), nil)
	t.Cleanup(m.Shutdown)
	conn, _ := registerGateway(t, m, "gateway-a")

	if err := conn.SendJSON(make(chan int)); err == nil {
		t.Fatal("expected an encoding error")
	}
}
