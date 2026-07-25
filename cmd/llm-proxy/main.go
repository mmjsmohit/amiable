package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mmjsmohit/amiable/internal/llm"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8090" // Listen on 8090 to avoid conflict with Primary Backend (8000) or Router (8080)
	}

	apiKey := os.Getenv("LLM_API_KEY")
	providerName := os.Getenv("LLM_PROVIDER")
	if providerName == "" {
		providerName = "gemini"
	}
	defaultModel := os.Getenv("LLM_MODEL")

	if apiKey == "" {
		log.Fatal("LLM_API_KEY environment variable is required")
	}

	// Build the provider ONCE at startup and share it across requests. It is
	// stateless and safe for concurrent use; constructing it per request threw
	// away any connection reuse and turned a config error into a 500 on every
	// call instead of a startup failure. Per-request model overrides still
	// work: ChatRequest.Model takes precedence inside the provider.
	provider, err := llm.NewProvider(providerName, apiKey, defaultModel, "", "")
	if err != nil {
		log.Fatalf("failed to create LLM provider: %v", err)
	}

	mux := http.NewServeMux()

	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		// Log project ID for auditing/rate limiting
		projectID := r.Header.Get("X-Project-ID")
		log.Printf("Received LLM completion request for project: %s", projectID)

		var req llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
			return
		}

		// Use configured model if not specified in request
		if req.Model == "" {
			req.Model = defaultModel
		}

		resp, err := provider.ChatCompletion(r.Context(), req)
		if err != nil {
			log.Printf("LLM provider error: %v", err)
			http.Error(w, fmt.Sprintf(`{"error":"LLM execution failed: %s"}`, err.Error()), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})

	// GET /healthz -> liveness: the process is up and serving.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})

	// GET /readyz -> readiness. The proxy is ready as soon as it is listening:
	// the provider is built at startup (a failure there exits the process), so
	// there is no post-start initialization to wait on.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("READY"))
	})

	server := &http.Server{
		Addr:    ":" + port,
		Handler: mux,
	}

	go func() {
		log.Printf("LLM Proxy listening on :%s...\n", port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("LLM Proxy listen: %v", err)
		}
	}()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	log.Println("Shutting down LLM Proxy gracefully...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server.Shutdown(ctx)
	log.Println("LLM Proxy exited cleanly.")
}
