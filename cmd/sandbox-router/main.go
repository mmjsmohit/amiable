package main

import (
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
)

const (
	defaultClusterDomain = "cluster.local"
	defaultNamespace     = "default"
	defaultPort          = "5000" // Default to secondary backend agent API
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	http.HandleFunc("/healthz", healthHandler)
	http.HandleFunc("/", proxyHandler)

	log.Printf("Go Sandbox Router listening on :%s...\n", port)
	log.Fatal(http.ListenAndServe(":"+port, nil))
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
}

func proxyHandler(w http.ResponseWriter, r *http.Request) {
	// 1. Extract routing headers
	sandboxID := r.Header.Get("X-Sandbox-ID")
	if sandboxID == "" {
		log.Println("Rejecting request: X-Sandbox-ID header is missing")
		http.Error(w, "X-Sandbox-ID header is required", http.StatusBadRequest)
		return
	}

	namespace := r.Header.Get("X-Sandbox-Namespace")
	if namespace == "" {
		namespace = defaultNamespace
	}

	sandboxPort := r.Header.Get("X-Sandbox-Port")
	if sandboxPort == "" {
		sandboxPort = defaultPort
	}

	// 2. Resolve target FQDN using internal Kubernetes DNS
	clusterDomain := os.Getenv("CLUSTER_DOMAIN")
	if clusterDomain == "" {
		clusterDomain = defaultClusterDomain
	}

	targetHost := fmt.Sprintf("%s.%s.svc.%s:%s", sandboxID, namespace, clusterDomain, sandboxPort)
	targetURL, err := url.Parse(fmt.Sprintf("http://%s", targetHost))
	if err != nil {
		log.Printf("Error parsing target host url %q: %v\n", targetHost, err)
		http.Error(w, "Invalid target host configuration", http.StatusInternalServerError)
		return
	}

	log.Printf("Proxying request for sandbox %q (%s) -> %s %s\n", sandboxID, sandboxPort, r.Method, r.URL.Path)

	// 3. Configure the Reverse Proxy
	proxy := httputil.NewSingleHostReverseProxy(targetURL)

	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		
		// Set host headers so the target server knows the original host
		req.Header.Set("X-Forwarded-Host", req.Header.Get("Host"))
		req.Host = targetURL.Host

		// Strip sensitive internal authorization header before forwarding to sandbox
		req.Header.Del("Authorization")
	}

	// Error handler to catch connection failure to the sandbox
	proxy.ErrorHandler = func(w http.ResponseWriter, req *http.Request, err error) {
		log.Printf("Proxy error for sandbox %q: %v\n", sandboxID, err)
		if strings.Contains(err.Error(), "connection refused") {
			http.Error(w, fmt.Sprintf("Could not connect to sandbox %q on port %s. Is the server running?", sandboxID, sandboxPort), http.StatusBadGateway)
		} else {
			http.Error(w, fmt.Sprintf("Proxy error: %v", err), http.StatusBadGateway)
		}
	}

	proxy.ServeHTTP(w, r)
}
