package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
)

// defaultConsistentRead is the read mode GET uses when the client doesn't
// send X-Consistent-Read. Only DynamoDB looks at it.
var defaultConsistentRead = os.Getenv("DDB_CONSISTENT_READ") == "true"

func main() {
	backend := getenv("DB_BACKEND", "memory")

	var store Store
	var err error
	switch backend {
	case "memory":
		store = NewMemoryStore()
	case "mysql":
		store, err = NewMySQLStore(mysqlConfigFromEnv())
	case "dynamodb":
		store, err = NewDynamoStore(context.Background(), dynamoConfigFromEnv())
	default:
		log.Fatalf("unknown DB_BACKEND %q (want memory|mysql|dynamodb)", backend)
	}
	if err != nil {
		log.Fatalf("init %s backend: %v", backend, err)
	}
	defer store.Close()
	log.Printf("starting with DB_BACKEND=%s DDB_CONSISTENT_READ=%v", backend, defaultConsistentRead)

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.CustomRecovery(func(c *gin.Context, recovered any) {
		log.Printf("panic: %v", recovered)
		c.AbortWithStatusJSON(http.StatusInternalServerError, APIError{
			Error: "INTERNAL_SERVER_ERROR", Message: "An unexpected server error occurred",
		})
	}))
	// Tag responses with the backend so test output can be sanity-checked.
	r.Use(func(c *gin.Context) {
		c.Header("X-Backend", store.Name())
		c.Next()
	})
	srvHandlers := &server{store: store}
	srvHandlers.routes(r)
	if os.Getenv("DEBUG_ENDPOINTS") == "true" {
		srvHandlers.debugRoutes(r)
		log.Printf("debug endpoints enabled")
	}

	srv := &http.Server{
		Addr:              ":" + getenv("PORT", "8080"),
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
