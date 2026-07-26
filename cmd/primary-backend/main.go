package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mmjsmohit/amiable/internal/config"
	"github.com/mmjsmohit/amiable/internal/database"
	apihttp "github.com/mmjsmohit/amiable/internal/http"
	"github.com/mmjsmohit/amiable/internal/middleware"
	"github.com/mmjsmohit/amiable/internal/s3"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"
)

var (
	scheme = runtime.NewScheme()
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(sandboxv1beta1.AddToScheme(scheme))
	utilruntime.Must(extensionsv1beta1.AddToScheme(scheme))
}

func main() {
	ctx := context.Background()

	// 1. Load config
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	// 2. Connect to database
	store, err := database.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("failed to connect to database: %v", err)
	}
	defer store.Close()

	// 3. Initialize Kubernetes client using standard kubeconfig or in-cluster config
	log.Println("Connecting to Kubernetes API...")
	k8sCfg, err := ctrlconfig.GetConfig()
	if err != nil {
		log.Fatalf("failed to get kubernetes config: %v", err)
	}

	k8sClient, err := client.New(k8sCfg, client.Options{Scheme: scheme})
	if err != nil {
		log.Fatalf("failed to create kubernetes client: %v", err)
	}

	// 4. Initialize Sandbox client
	sandboxClient, err := sandbox.NewClient(ctx, sandbox.Options{
		APIURL:       cfg.GatewayURL,
		WarmPoolName: cfg.WarmpoolName,
	})
	if err != nil {
		log.Fatalf("failed to initialize sandbox client SDK: %v", err)
	}

	// 4.5. Initialize S3 client for workspace lifecycle. Optional: without
	// credentials the client is left nil and S3 cleanup on project deletion
	// is skipped (the handler guards on nil).
	var s3Client *s3.Client
	if cfg.S3AccessKeyID != "" && cfg.S3SecretAccessKey != "" {
		if c, s3Err := s3.NewClient(ctx, s3.Config{
			Bucket:    cfg.S3BucketName,
			Region:    cfg.S3RegionName,
			Endpoint:  cfg.S3EndpointURL,
			AccessKey: cfg.S3AccessKeyID,
			SecretKey: cfg.S3SecretAccessKey,
		}); s3Err != nil {
			log.Printf("WARNING: failed to initialize S3 client, workspace cleanup on project deletion disabled: %v", s3Err)
		} else {
			s3Client = c
		}
	} else {
		log.Printf("S3 credentials not configured; workspace cleanup on project deletion disabled")
	}

	// 5. Initialize Handlers
	handlers := apihttp.NewHandlers(store, cfg, k8sClient, sandboxClient, s3Client)

	// 6. Start Heartbeat Monitor
	go handlers.StartHeartbeatMonitor(ctx)

	// 7. Initialize Router & Middlewares
	// The CORS allow-list comes from cfg (FRONTEND_URL) so it is validated and
	// logged alongside the rest of the configuration; an empty value keeps the
	// permissive "*" development default.
	router := apihttp.NewRouter(handlers, cfg.JWTSecret)
	corsOrigins := middleware.ParseOrigins(cfg.FrontendURL)
	handler := middleware.Recover(middleware.Logging(middleware.CORSWithOrigins(corsOrigins, router)))

	// 8. Server start & graceful shutdown
	server := &http.Server{
		Addr:    ":" + cfg.Port,
		Handler: handler,
	}

	go func() {
		log.Printf("Primary Backend listening on :%s...\n", cfg.Port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %s\n", err)
		}
	}()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	log.Println("Shutting down server gracefully...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("Server forced to shutdown: %v\n", err)
	}

	// Orphaned-claim cleanup runs detached from the request that triggered it, so
	// it can still be mid-delete (or mid-retry-sleep) after the handlers have
	// drained. Exiting now would abandon it and leak the very SandboxClaim the
	// cleanup exists to release — permanently removing a member from the warm
	// pool. Wait for it under its own budget, generous enough to cover the retry
	// schedule but bounded so a wedged API server cannot block termination.
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancelCleanup()
	if !handlers.ShutdownClaimCleanup(cleanupCtx) {
		log.Println("WARNING: orphaned SandboxClaim cleanup did not finish before shutdown; see the error log for claims to delete manually")
	}

	log.Println("Server exited cleanly.")
}
