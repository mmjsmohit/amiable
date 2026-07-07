package ws

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type MessageType string

const (
	TypeFileDiff      MessageType = "file_diff"
	TypeFileDelete    MessageType = "file_delete"
	TypeCommandOutput MessageType = "command_output"
	TypeAgentStatus   MessageType = "agent_status"
)

type Message struct {
	Type MessageType `json:"type"`
	Data interface{} `json:"data"`
}

type FileDiffData struct {
	Path      string `json:"path"`
	Operation string `json:"operation"` // "create", "modify"
	Diff      string `json:"diff"`
	Content   string `json:"content"`
	Timestamp int64  `json:"timestamp"`
}

type FileDeleteData struct {
	Path      string `json:"path"`
	Timestamp int64  `json:"timestamp"`
}

type CommandOutputData struct {
	Output    string `json:"output"`
	Stream    string `json:"stream"` // "stdout", "stderr"
	Timestamp int64  `json:"timestamp"`
}

type AgentStatusData struct {
	Status    string `json:"status"` // "thinking", "executing_tool", "complete", "error"
	Detail    string `json:"detail,omitempty"`
	Timestamp int64  `json:"timestamp"`
}

type Server struct {
	upgrader   websocket.Upgrader
	clients    map[*websocket.Conn]bool
	clientsMu  sync.RWMutex
	broadcast  chan Message
	register   chan *websocket.Conn
	unregister chan *websocket.Conn
}

func NewServer() *Server {
	return &Server{
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			CheckOrigin: func(r *http.Request) bool {
				return true // Permissive for local/prototype environments
			},
		},
		clients:    make(map[*websocket.Conn]bool),
		broadcast:  make(chan Message, 256),
		register:   make(chan *websocket.Conn),
		unregister: make(chan *websocket.Conn),
	}
}

func (s *Server) Start(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			// Close all clients on shutdown
			s.clientsMu.Lock()
			for client := range s.clients {
				client.Close()
				delete(s.clients, client)
			}
			s.clientsMu.Unlock()
			return
		case client := <-s.register:
			s.clientsMu.Lock()
			s.clients[client] = true
			s.clientsMu.Unlock()
			slog.Info("WebSocket client connected")
		case client := <-s.unregister:
			s.clientsMu.Lock()
			if _, ok := s.clients[client]; ok {
				client.Close()
				delete(s.clients, client)
				slog.Info("WebSocket client disconnected")
			}
			s.clientsMu.Unlock()
		case msg := <-s.broadcast:
			payload, err := json.Marshal(msg)
			if err != nil {
				slog.Error("failed to marshal websocket message", "error", err)
				continue
			}

			s.clientsMu.RLock()
			for client := range s.clients {
				// Send non-blocking
				go func(c *websocket.Conn, p []byte) {
					c.SetWriteDeadline(time.Now().Add(5 * time.Second))
					if err := c.WriteMessage(websocket.TextMessage, p); err != nil {
						slog.Error("failed to write to websocket client", "error", err)
						s.unregister <- c
					}
				}(client, payload)
			}
			s.clientsMu.RUnlock()
		}
	}
}

func (s *Server) Broadcast(msg Message) {
	s.broadcast <- msg
}

func (s *Server) HandleConnection(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("failed to upgrade websocket connection", "error", err)
		return
	}

	s.register <- conn

	// Keep-alive/Read pump to detect client disconnect
	go func() {
		defer func() {
			s.unregister <- conn
		}()
		for {
			_, _, err := conn.ReadMessage()
			if err != nil {
				if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
					slog.Error("websocket connection read error", "error", err)
				}
				break
			}
		}
	}()
}
