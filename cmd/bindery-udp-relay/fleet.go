package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/relay"
	"github.com/bayleafwalker/bindery-core/internal/relayfleet"
)

// lingerAfterFailure keeps a relay whose drain ran out answering its control
// plane, so the sessions it cuts off are recorded with that reason and not as
// an unexplained loss.
const lingerAfterFailure = 10 * time.Second

// runFleetRelay serves sessions a control plane places here. SIGTERM drains:
// the process ends when its last session does, or at the drain deadline.
func runFleetRelay(config relay.Config, logger *slog.Logger) error {
	relayID := os.Getenv("BINDERY_RELAY_ID")
	if relayID == "" {
		return errors.New("BINDERY_RELAY_ID is required with BINDERY_RELAY_CONTROL_ADDR")
	}
	if os.Getenv("BINDERY_RELAY_ALLOCATION_ID") != "" || os.Getenv("BINDERY_RELAY_CLIENTS") != "" {
		return errors.New("a fleet relay takes its allocations from the control plane, not from the environment")
	}
	config.MaxAllocations = envInt("BINDERY_RELAY_MAX_ALLOCATIONS", 64)
	if config.MaxAllocations > relayfleet.MaxAllocations {
		return fmt.Errorf("BINDERY_RELAY_MAX_ALLOCATIONS is over %d", relayfleet.MaxAllocations)
	}
	config.MaxClients = relayfleet.MaxClients
	drainWithin := time.Duration(envInt("BINDERY_RELAY_DRAIN_SECONDS", 3600)) * time.Second
	tlsConfig, err := relayfleet.TLSFiles{
		Cert: os.Getenv("BINDERY_RELAY_CONTROL_TLS_CERT"),
		Key:  os.Getenv("BINDERY_RELAY_CONTROL_TLS_KEY"),
		CA:   os.Getenv("BINDERY_RELAY_CONTROL_TLS_CA"),
	}.ServerTLS()
	if err != nil {
		return err
	}
	address := os.Getenv("BINDERY_RELAY_ADDR")
	if address == "" {
		address = ":40000"
	}
	bind, err := net.ResolveUDPAddr("udp", address)
	if err != nil {
		return fmt.Errorf("udp address: %w", err)
	}
	connection, err := net.ListenUDP("udp", bind)
	if err != nil {
		return fmt.Errorf("udp listen: %w", err)
	}
	defer connection.Close()
	service := relay.New(config)
	if err := service.Start(); err != nil {
		return err
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	control := &http.Server{
		Addr:              os.Getenv("BINDERY_RELAY_CONTROL_ADDR"),
		Handler:           relayfleet.NewHandler(relayID, service, config, time.Now),
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	stopped := make(chan error, 1)
	go func() { stopped <- control.ListenAndServeTLS("", "") }()
	go serveAdmin(service, os.Getenv("BINDERY_RELAY_ADMIN_ADDR"), false)
	go service.Serve(connection, logger)
	logger.Info("fleet relay serving", "relay_id", relayID, "udp", connection.LocalAddr().String(), "control", control.Addr, "max_allocations", config.MaxAllocations)

	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	terminating := false
	var failedAt time.Time
	for {
		select {
		case err := <-stopped:
			return fmt.Errorf("control channel: %w", err)
		case <-stop:
			terminating = true
			if err := service.DrainBy(time.Now().Add(drainWithin)); err != nil {
				logger.Warn("drain", "error", err)
			}
			logger.Info("fleet relay draining", "within", drainWithin.String())
		case now := <-ticker.C:
			service.Tick(now)
			state, failure, allocations := service.Table()
			if state == relay.Failed && failedAt.IsZero() {
				failedAt = now
				logger.Error("fleet relay failed", "reason", failure, "allocations", len(allocations))
			}
			switch {
			// A relay that failed on its own has nothing left to serve either.
			case state == relay.Failed && (len(allocations) == 0 || now.Sub(failedAt) >= lingerAfterFailure) && (terminating || failure != relay.DrainDeadlineExceeded):
				return fmt.Errorf("relay failed: %s", failure)
			case state == relay.Empty && terminating:
				if err := service.MarkTerminating(); err != nil {
					return err
				}
				logger.Info("fleet relay empty, stopping")
				return nil
			}
		}
	}
}
