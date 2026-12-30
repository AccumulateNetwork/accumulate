// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package run

import (
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"

	"gitlab.com/accumulatenetwork/accumulate/internal/core/events"
)

// HaltController manages graceful shutdown after major blocks.
// When a halt is requested, the node will shut down after the next
// major block is committed.
type HaltController struct {
	partition     string
	haltRequested atomic.Bool
	shutdown      func()
	logger        *slog.Logger
}

// NewHaltController creates a new halt controller for a partition.
func NewHaltController(partition string, shutdown func(), logger *slog.Logger) *HaltController {
	return &HaltController{
		partition: partition,
		shutdown:  shutdown,
		logger:    logger,
	}
}

// RequestHalt sets the flag to halt after the next major block.
func (hc *HaltController) RequestHalt() {
	hc.haltRequested.Store(true)
	hc.logger.Info("Halt requested after next major block", "partition", hc.partition)
}

// CancelHalt clears the halt request.
func (hc *HaltController) CancelHalt() {
	hc.haltRequested.Store(false)
	hc.logger.Info("Halt request cancelled", "partition", hc.partition)
}

// IsHaltPending returns true if a halt has been requested.
func (hc *HaltController) IsHaltPending() bool {
	return hc.haltRequested.Load()
}

// Partition returns the partition ID this controller is for.
func (hc *HaltController) Partition() string {
	return hc.partition
}

// OnDidCommitBlock handles the DidCommitBlock event.
// If a major block was committed and halt was requested, it triggers shutdown.
func (hc *HaltController) OnDidCommitBlock(e events.DidCommitBlock) error {
	// Only halt on major blocks
	if e.Major == 0 {
		return nil
	}

	// Check if halt was requested
	if !hc.haltRequested.Load() {
		return nil
	}

	hc.logger.Info("Halting after major block as requested",
		"partition", hc.partition,
		"major", e.Major,
		"minor", e.Index,
		"time", e.Time)

	// Trigger graceful shutdown
	// Run in goroutine to not block the event handler
	go hc.shutdown()

	return nil
}

// HaltStatus represents the halt status for API responses.
type HaltStatus struct {
	Pending    bool     `json:"pending"`
	Partitions []string `json:"partitions,omitempty"`
}

// HaltResponse represents a halt API response.
type HaltResponse struct {
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// haltTarget is the part of [Instance] that [serveHalt] uses.
type haltTarget interface {
	RequestHaltAll()
	CancelHaltAll()
	GetHaltStatus() HaltStatus
}

// serveHalt handles requests to schedule, cancel or query a halt. Only a
// program on the same machine may use it.
func serveHalt(inst haltTarget, w http.ResponseWriter, r *http.Request) {
	if !isDirectLocalRequest(r) {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodPost:
		inst.RequestHaltAll()
		_ = json.NewEncoder(w).Encode(HaltResponse{
			Status:  "scheduled",
			Message: "Node will halt after next major block",
		})
	case http.MethodDelete:
		inst.CancelHaltAll()
		_ = json.NewEncoder(w).Encode(HaltResponse{
			Status:  "cancelled",
			Message: "Halt request cancelled",
		})
	case http.MethodGet:
		_ = json.NewEncoder(w).Encode(inst.GetHaltStatus())
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// isDirectLocalRequest returns true if the request came from this machine and
// was not forwarded by a proxy. A reverse proxy on this machine also connects
// over loopback, so a request that carries a forwarding header, or that names
// a host other than this machine, is not local. A proxy that adds no forwarding
// header and rewrites the host must not forward /admin/.
func isDirectLocalRequest(r *http.Request) bool {
	for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-Ip", "Via"} {
		if len(r.Header.Values(h)) > 0 {
			return false
		}
	}
	return isLoopbackHost(r.RemoteAddr) && isLoopbackHost(r.Host)
}

func isLoopbackHost(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
