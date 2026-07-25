package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestMessageSerialization(t *testing.T) {
	msg := Message{
		Type: TypeFileDiff,
		Data: FileDiffData{
			Path:      "src/App.tsx",
			Operation: "modify",
			Diff:      "@@ -1 +1 @@\n-old\n+new\n",
			Content:   "new content",
			Timestamp: 1234567890,
		},
	}

	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("json.Marshal returned error: %v", err)
	}

	var roundTripped Message
	if err := json.Unmarshal(data, &roundTripped); err != nil {
		t.Fatalf("json.Unmarshal returned error: %v", err)
	}

	if roundTripped.Type != TypeFileDiff {
		t.Errorf("Type = %q, want %q", roundTripped.Type, TypeFileDiff)
	}

	// Data comes back as map[string]interface{} after generic unmarshal;
	// re-marshal/unmarshal into FileDiffData to verify field mapping.
	dataBytes, err := json.Marshal(roundTripped.Data)
	if err != nil {
		t.Fatalf("failed to re-marshal Data: %v", err)
	}
	var fd FileDiffData
	if err := json.Unmarshal(dataBytes, &fd); err != nil {
		t.Fatalf("failed to unmarshal into FileDiffData: %v", err)
	}
	if fd.Path != "src/App.tsx" {
		t.Errorf("Path = %q, want %q", fd.Path, "src/App.tsx")
	}
	if fd.Operation != "modify" {
		t.Errorf("Operation = %q, want %q", fd.Operation, "modify")
	}
	if fd.Timestamp != 1234567890 {
		t.Errorf("Timestamp = %d, want %d", fd.Timestamp, 1234567890)
	}
}

func TestFileDeleteDataSerialization(t *testing.T) {
	msg := Message{
		Type: TypeFileDelete,
		Data: FileDeleteData{Path: "old.txt", Timestamp: 42},
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("json.Marshal returned error: %v", err)
	}
	if !strings.Contains(string(data), `"file_delete"`) {
		t.Errorf("expected serialized type to include file_delete, got: %s", string(data))
	}
	if !strings.Contains(string(data), `"old.txt"`) {
		t.Errorf("expected serialized data to include path, got: %s", string(data))
	}
}

func TestNewServerInitializesChannels(t *testing.T) {
	s := NewServer()
	if s == nil {
		t.Fatal("NewServer returned nil")
	}
	if s.clients == nil {
		t.Error("clients map should be initialized")
	}
	if len(s.clients) != 0 {
		t.Errorf("clients map should start empty, got %d entries", len(s.clients))
	}
	if s.broadcast == nil {
		t.Error("broadcast channel should be initialized")
	}
	if s.register == nil {
		t.Error("register channel should be initialized")
	}
	if s.unregister == nil {
		t.Error("unregister channel should be initialized")
	}
}

// dialTestServer starts a Server's Start loop, spins up an httptest server
// wired to HandleConnection, and returns a connected client websocket plus
// a cancel func to stop the server loop and close the test server.
func dialTestServer(t *testing.T) (*Server, *websocket.Conn, context.CancelFunc, *httptest.Server) {
	t.Helper()
	s := NewServer()
	ctx, cancel := context.WithCancel(context.Background())
	go s.Start(ctx)

	httpSrv := httptest.NewServer(http.HandlerFunc(s.HandleConnection))

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		cancel()
		httpSrv.Close()
		t.Fatalf("failed to dial test websocket server: %v", err)
	}

	return s, conn, cancel, httpSrv
}

func TestHandleConnectionRegistersClient(t *testing.T) {
	s, conn, cancel, httpSrv := dialTestServer(t)
	defer cancel()
	defer httpSrv.Close()
	defer conn.Close()

	// Give the register channel time to be processed by the Start loop.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.clientsMu.RLock()
		count := len(s.clients)
		s.clientsMu.RUnlock()
		if count == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected exactly one registered client after connecting")
}

func TestDisconnectRemovesClient(t *testing.T) {
	s, conn, cancel, httpSrv := dialTestServer(t)
	defer cancel()
	defer httpSrv.Close()

	// Wait for registration first.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.clientsMu.RLock()
		count := len(s.clients)
		s.clientsMu.RUnlock()
		if count == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	conn.Close()

	// The server-side read pump should detect the close and unregister.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.clientsMu.RLock()
		count := len(s.clients)
		s.clientsMu.RUnlock()
		if count == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected client to be removed from server after disconnect")
}

func TestBroadcastDelivery(t *testing.T) {
	s := NewServer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Start(ctx)

	httpSrv := httptest.NewServer(http.HandlerFunc(s.HandleConnection))
	defer httpSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http")

	conn1, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("failed to dial client 1: %v", err)
	}
	defer conn1.Close()

	conn2, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("failed to dial client 2: %v", err)
	}
	defer conn2.Close()

	// Wait for both clients to register.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.clientsMu.RLock()
		count := len(s.clients)
		s.clientsMu.RUnlock()
		if count == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	s.Broadcast(Message{
		Type: TypeAgentStatus,
		Data: AgentStatusData{Status: "thinking", Timestamp: 99},
	})

	for _, conn := range []*websocket.Conn{conn1, conn2} {
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("expected to receive broadcast message: %v", err)
		}
		var got Message
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("failed to unmarshal broadcast message: %v", err)
		}
		if got.Type != TypeAgentStatus {
			t.Errorf("Type = %q, want %q", got.Type, TypeAgentStatus)
		}
	}
}

func TestStartShutdownClosesClients(t *testing.T) {
	s := NewServer()
	ctx, cancel := context.WithCancel(context.Background())
	go s.Start(ctx)

	httpSrv := httptest.NewServer(http.HandlerFunc(s.HandleConnection))
	defer httpSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("failed to dial: %v", err)
	}
	defer conn.Close()

	// Wait for registration.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.clientsMu.RLock()
		count := len(s.clients)
		s.clientsMu.RUnlock()
		if count == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Cancel the server context — Start() should close all client conns and
	// clear its client map.
	cancel()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.clientsMu.RLock()
		count := len(s.clients)
		s.clientsMu.RUnlock()
		if count == 0 {
			// Also verify the client-side connection observes the close
			// (server closed the underlying TCP connection).
			conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, _, readErr := conn.ReadMessage()
			if readErr == nil {
				t.Fatal("expected read error after server-side shutdown closed the connection")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected clients map to be emptied after context cancellation")
}
