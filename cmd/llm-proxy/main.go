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

		// Create LLM provider
		provider, err := llm.NewProvider(providerName, apiKey, req.Model, "", "")
		if err != nil {
			log.Printf("Failed to create provider: %v", err)
			http.Error(w, fmt.Sprintf(`{"error":"failed to initialize provider: %s"}`, err.Error()), http.StatusInternalServerError)
			return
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

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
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
