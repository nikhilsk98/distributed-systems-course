package main

import (
	"context"
	"database/sql"
	"net/http"
	"runtime"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
)

// Debug endpoints, only registered when DEBUG_ENDPOINTS=true. They exist
// for the HW8 experiments: watching the connection pool from inside the
// app, resizing it without a redeploy, and probing DynamoDB read
// consistency with no HTTP hop between the write and the read. On AWS the
// security group only lets in the test runner and my own IP.

type poolStatter interface {
	PoolStats() sql.DBStats
	SetPool(maxOpen, maxIdle int)
	ServerStatus(ctx context.Context) (map[string]string, error)
}

type retryCounter interface {
	Counters() (retries, throttles int64)
}

type prober interface {
	Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error)
}

func (s *server) debugRoutes(r *gin.Engine) {
	r.GET("/debug/pool", s.debugPool)
	r.POST("/debug/pool", s.debugSetPool)
	r.GET("/debug/mysql-status", s.debugMySQLStatus)
	r.POST("/debug/consistency-probe", s.debugProbe)
}

// processCPUSeconds is user+system CPU time of this process, so a sampler
// can work out how busy the 0.25 vCPU task was between two samples.
func processCPUSeconds() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return -1
	}
	tv := func(t syscall.Timeval) float64 { return float64(t.Sec) + float64(t.Usec)/1e6 }
	return tv(ru.Utime) + tv(ru.Stime)
}

// GET /debug/pool: db.Stats() for MySQL, SDK retry counters for DynamoDB,
// plus goroutines and CPU time for every backend. Never touches the DB, so
// it answers even when the pool is fully checked out.
func (s *server) debugPool(c *gin.Context) {
	out := gin.H{
		"backend":     s.store.Name(),
		"ts":          time.Now().UTC().Format(time.RFC3339Nano),
		"goroutines":  runtime.NumGoroutine(),
		"cpu_seconds": processCPUSeconds(),
	}
	if p, ok := s.store.(poolStatter); ok {
		st := p.PoolStats()
		out["max_open"] = st.MaxOpenConnections
		out["open"] = st.OpenConnections
		out["in_use"] = st.InUse
		out["idle"] = st.Idle
		out["wait_count"] = st.WaitCount
		out["wait_duration_ms"] = float64(st.WaitDuration.Microseconds()) / 1000
		out["max_idle_closed"] = st.MaxIdleClosed
		out["max_idle_time_closed"] = st.MaxIdleTimeClosed
		out["max_lifetime_closed"] = st.MaxLifetimeClosed
	}
	if r, ok := s.store.(retryCounter); ok {
		out["sdk_retries"], out["sdk_throttle_retries"] = r.Counters()
	}
	c.JSON(http.StatusOK, out)
}

// POST /debug/pool {"max_open": 40, "max_idle": 20}
func (s *server) debugSetPool(c *gin.Context) {
	p, ok := s.store.(poolStatter)
	if !ok {
		c.JSON(http.StatusNotImplemented, APIError{Error: "NOT_SUPPORTED", Message: "backend has no SQL pool"})
		return
	}
	var req struct {
		MaxOpen int `json:"max_open"`
		MaxIdle int `json:"max_idle"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.MaxOpen < 1 || req.MaxOpen > 200 {
		badRequest(c, "max_open must be between 1 and 200", "")
		return
	}
	if req.MaxIdle <= 0 || req.MaxIdle > req.MaxOpen {
		req.MaxIdle = req.MaxOpen / 2
	}
	p.SetPool(req.MaxOpen, req.MaxIdle)
	c.JSON(http.StatusOK, gin.H{"max_open": req.MaxOpen, "max_idle": req.MaxIdle})
}

// GET /debug/mysql-status: max_connections and Threads_* from the server.
func (s *server) debugMySQLStatus(c *gin.Context) {
	p, ok := s.store.(poolStatter)
	if !ok {
		c.JSON(http.StatusNotImplemented, APIError{Error: "NOT_SUPPORTED", Message: "not a MySQL backend"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	st, err := p.ServerStatus(ctx)
	if err != nil {
		s.storeError(c, "mysql status", err)
		return
	}
	c.JSON(http.StatusOK, st)
}

// POST /debug/consistency-probe {"iterations":3000,"consistent":false,"kind":"update"}
func (s *server) debugProbe(c *gin.Context) {
	p, ok := s.store.(prober)
	if !ok {
		c.JSON(http.StatusNotImplemented, APIError{Error: "NOT_SUPPORTED", Message: "probe is DynamoDB only"})
		return
	}
	var req ProbeRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.Iterations < 1 || req.Iterations > 20000 {
		badRequest(c, "iterations must be between 1 and 20000", "")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Minute)
	defer cancel()
	res, err := p.Probe(ctx, req)
	if err != nil {
		badRequest(c, "probe failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, res)
}
