package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

var (
	scheme = runtime.NewScheme()
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(sandboxv1beta1.AddToScheme(scheme))
	utilruntime.Must(extensionsv1beta1.AddToScheme(scheme))
}

type Session struct {
	ID            string    `json:"session_id"`
	SandboxID     string    `json:"sandbox_id"`
	ClaimName     string    `json:"claim_name"`
	Namespace     string    `json:"namespace"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
	Status        string    `json:"status"` // "running", "suspended"
}

type PrimaryBackend struct {
	k8sClient     client.Client
	sandboxClient *sandbox.Client
	sessions      map[string]*Session
	mu            sync.RWMutex
	gatewayURL    string
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8000"
	}

	gatewayURL := os.Getenv("GATEWAY_URL")
	if gatewayURL == "" {
		gatewayURL = "http://sandbox-router-svc.default.svc.cluster.local:8080"
	}

	ctx := context.Background()

	// 1. Initialize Kubernetes client using standard kubeconfig or in-cluster config
	log.Println("Connecting to Kubernetes API...")
	cfg, err := config.GetConfig()
	if err != nil {
		log.Fatalf("failed to get kubernetes config: %v", err)
	}

	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		log.Fatalf("failed to create kubernetes client: %v", err)
	}

	// 2. Initialize the agent-sandbox Go client SDK
	sandboxClient, err := sandbox.NewClient(ctx, sandbox.Options{
		APIURL:       gatewayURL,
		WarmPoolName: "react-agent-warm-pool",
	})
	if err != nil {
		log.Fatalf("failed to initialize sandbox client SDK: %v", err)
	}

	backend := &PrimaryBackend{
		k8sClient:     k8sClient,
		sandboxClient: sandboxClient,
		sessions:      make(map[string]*Session),
		gatewayURL:    gatewayURL,
	}

	// 3. Start background heartbeat monitor
	go backend.startHeartbeatMonitor(ctx)

	// 4. Define API routes
	mux := http.NewServeMux()
	mux.HandleFunc("/api/sessions", backend.handleSessions)
	mux.HandleFunc("/api/sessions/heartbeat", backend.handleHeartbeat)
	mux.HandleFunc("/api/sessions/resume", backend.handleResume)

	log.Printf("Primary Backend listening on :%s...\n", port)
	log.Fatal(http.ListenAndServe(":"+port, mux))
}

// POST /api/sessions - Claims a sandbox from the warm pool
func (b *PrimaryBackend) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	log.Println("Claiming a new sandbox from the warm pool...")

	// Claim a sandbox from the pre-warmed pool
	sb, err := b.sandboxClient.CreateSandbox(ctx, "react-agent-warm-pool", "default")
	if err != nil {
		log.Printf("Failed to create sandbox: %v\n", err)
		http.Error(w, fmt.Sprintf("Failed to provision sandbox: %v", err), http.StatusInternalServerError)
		return
	}

	sessionID := fmt.Sprintf("sess-%d", time.Now().UnixNano())
	session := &Session{
		ID:            sessionID,
		SandboxID:     sb.SandboxName(),
		ClaimName:     sb.ClaimName(),
		Namespace:     "default",
		LastHeartbeat: time.Now(),
		Status:        "running",
	}

	b.mu.Lock()
	b.sessions[sessionID] = session
	b.mu.Unlock()

	log.Printf("Session %s created. Assigned Sandbox: %s, Claim: %s\n", sessionID, sb.SandboxName(), sb.ClaimName())

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"session_id":  session.ID,
		"sandbox_id":  session.SandboxID,
		"gateway_url": b.gatewayURL,
	})
}

// POST /api/sessions/heartbeat - Updates the last active timestamp
func (b *PrimaryBackend) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	b.mu.Lock()
	session, exists := b.sessions[req.SessionID]
	if exists {
		session.LastHeartbeat = time.Now()
		// If the session was suspended, we don't automatically resume on heartbeat,
		// we expect the client to explicitly call /resume.
	}
	b.mu.Unlock()

	if !exists {
		http.Error(w, "Session not found", http.StatusNotFound)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`))
}

// POST /api/sessions/resume - Resumes a suspended sandbox
func (b *PrimaryBackend) handleResume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	b.mu.Lock()
	session, exists := b.sessions[req.SessionID]
	b.mu.Unlock()

	if !exists {
		http.Error(w, "Session not found", http.StatusNotFound)
		return
	}

	ctx := r.Context()
	log.Printf("Resuming sandbox %s for session %s...\n", session.SandboxID, session.ID)

	// Patch operatingMode to Running
	err := b.setSandboxOperatingMode(ctx, session.SandboxID, session.Namespace, sandboxv1beta1.SandboxOperatingModeRunning)
	if err != nil {
		log.Printf("Failed to resume sandbox %s: %v\n", session.SandboxID, err)
		http.Error(w, fmt.Sprintf("Failed to resume sandbox: %v", err), http.StatusInternalServerError)
		return
	}

	b.mu.Lock()
	session.Status = "running"
	session.LastHeartbeat = time.Now()
	b.mu.Unlock()

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"resumed"}`))
}

// Helper to patch the Sandbox operatingMode
func (b *PrimaryBackend) setSandboxOperatingMode(ctx context.Context, name, namespace string, mode sandboxv1beta1.SandboxOperatingMode) error {
	sb := &sandboxv1beta1.Sandbox{}
	err := b.k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, sb)
	if err != nil {
		return fmt.Errorf("failed to get sandbox: %w", err)
	}

	patch := client.MergeFrom(sb.DeepCopy())
	sb.Spec.OperatingMode = mode

	err = b.k8sClient.Patch(ctx, sb, patch)
	if err != nil {
		return fmt.Errorf("failed to patch sandbox operatingMode to %s: %w", mode, err)
	}

	log.Printf("Successfully patched sandbox %q operatingMode to %s\n", name, mode)
	return nil
}

// Background worker to monitor heartbeats and suspend idle sandboxes
func (b *PrimaryBackend) startHeartbeatMonitor(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	idleTimeout := 10 * time.Minute

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.mu.Lock()
			for _, session := range b.sessions {
				if session.Status == "running" && time.Since(session.LastHeartbeat) > idleTimeout {
					log.Printf("Session %s has been idle for > %v. Suspending sandbox %s...\n", session.ID, idleTimeout, session.SandboxID)

					// Trigger suspension (destroys Pod, retains PVC)
					err := b.setSandboxOperatingMode(ctx, session.SandboxID, session.Namespace, sandboxv1beta1.SandboxOperatingModeSuspended)
					if err != nil {
						log.Printf("Error suspending sandbox %s: %v\n", session.SandboxID, err)
					} else {
						session.Status = "suspended"
					}
				}
			}
			b.mu.Unlock()
		}
	}
}
