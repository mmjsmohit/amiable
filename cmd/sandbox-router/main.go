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
	http.HandleFunc("/", corsMiddleware(proxyHandler))

	log.Printf("Go Sandbox Router listening on :%s...\n", port)
	log.Fatal(http.ListenAndServe(":"+port, nil))
}

func corsMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Sandbox-ID, X-Sandbox-Port")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
}

func proxyHandler(w http.ResponseWriter, r *http.Request) {
	var sandboxID, namespace, sandboxPort string

	// 1. Try headers first
	sandboxID = r.Header.Get("X-Sandbox-ID")
	namespace = r.Header.Get("X-Sandbox-Namespace")
	sandboxPort = r.Header.Get("X-Sandbox-Port")

	// 2. Fall back to Host/Subdomain parsing
	if sandboxID == "" {
		host := r.Host
		if idx := strings.Index(host, ":"); idx != -1 {
			host = host[:idx]
		}

		routerDomain := os.Getenv("ROUTER_DOMAIN") // e.g. "preview.amiable.dev"
		if routerDomain == "" {
			if idx := strings.Index(host, ".nip.io"); idx != -1 {
				parts := strings.Split(host[:idx], ".")
				if len(parts) >= 4 {
					ipParts := parts[len(parts)-4:]
					routerDomain = strings.Join(ipParts, ".") + ".nip.io"
				}
			}
		}

		if routerDomain != "" && strings.HasSuffix(host, "."+routerDomain) {
			subdomain := strings.TrimSuffix(host, "."+routerDomain)
			parts := strings.Split(subdomain, ".")
			// Expected subdomain formats:
			// - [sandbox-id] -> use default port (5000)
			// - [sandbox-id].[port]
			// - [sandbox-id].[port].[namespace]
			if len(parts) >= 1 {
				sandboxID = parts[0]
			}
			if len(parts) >= 2 {
				sandboxPort = parts[1]
			}
			if len(parts) >= 3 {
				namespace = parts[2]
			}
		}
	}

	if sandboxID == "" {
		log.Println("Rejecting request: sandbox ID could not be determined from headers or Host")
		http.Error(w, "Sandbox ID is required (via X-Sandbox-ID header or subdomain)", http.StatusBadRequest)
		return
	}

	if namespace == "" {
		namespace = defaultNamespace
	}

	if sandboxPort == "" {
		sandboxPort = defaultPort
	}

	// 3. Resolve target FQDN using internal Kubernetes DNS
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

	// 4. Configure the Reverse Proxy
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
