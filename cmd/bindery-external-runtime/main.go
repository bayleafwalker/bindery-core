package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/externalruntime"
)

const convergeInterval = 15 * time.Second

func main() {
	addr := os.Getenv("BINDERY_EXTERNAL_RUNTIME_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// Without an allocator the service admits sessions with no placement, so
	// clients never receive a relay endpoint and no live match can happen.
	config, err := allocatorConfigFromEnv()
	if err != nil {
		logger.Error("placement allocator is not configured", "error", err)
		os.Exit(2)
	}
	statePath := os.Getenv("BINDERY_STATE_PATH")
	store, err := externalruntime.NewFileStateStore(statePath)
	if err != nil {
		logger.Error("durable control state is not configured", "error", err)
		os.Exit(2)
	}
	identity, claim, err := claimState(statePath)
	if err != nil {
		logger.Error("control state is not available to this process", "error", err)
		os.Exit(2)
	}
	defer claim.Close()
	allocator := newRelayAllocator(config)
	var fleet *servedFleet
	if config.Fleet != "" {
		if fleet, err = newServedFleet(config, identity, logger); err != nil {
			logger.Error("relay fleet is not configured", "error", err)
			os.Exit(2)
		}
		allocator = fleet.allocator()
	}
	service, err := externalruntime.OpenPersistentService(allocator, store)
	if err != nil {
		logger.Error("durable control state could not be restored", "error", err)
		os.Exit(2)
	}

	if fleet != nil {
		// The relays kept running. Ask them what they hold before serving.
		service.SetRelayAdmitter(fleet.admitter())
		service.SetRelayReleaser(fleet.releaser())
		fleet.logRound(fleet.startRound(service))
		go fleet.run(service)
	} else {
		// No in-process allocation survives a restart, whichever provider is
		// configured now, so sessions restored onto that relay cannot be
		// carried. This runs before the server accepts anything that would
		// converge leases.
		lost, err := service.FailSessionsWithLostRelay(binderyNativeProviderID)
		if err != nil {
			logger.Error("sessions that lost their relay could not be failed", "error", err)
			os.Exit(2)
		}
		for _, sessionID := range lost {
			logger.Warn("session failed: relay allocation did not survive restart", "session_id", sessionID)
		}
	}

	// The native provider is the only one this process can admit clients to.
	// For cncnet-private the tunnel is operated out of band, so the placement
	// record names it and nothing here registers against it.
	if config.Provider == binderyNativeProviderID && fleet == nil {
		native := newNativeRelay(config, logger)
		if err := native.start(); err != nil {
			logger.Error("native relay could not start", "error", err)
			os.Exit(2)
		}
		bind, err := listenAddress(config.Endpoint)
		if err != nil {
			logger.Error("native relay listen address is invalid", "error", err)
			os.Exit(2)
		}
		connection, err := net.ListenUDP("udp", bind)
		if err != nil {
			logger.Error("native relay udp listen failed", "addr", bind.String(), "error", err)
			os.Exit(2)
		}
		defer connection.Close()
		// Installed before the HTTP server accepts a request. An enrollment
		// served without the admitter would discard a transport key that can
		// never be recovered, leaving that client permanently unable to reach
		// the relay its own placement names.
		service.SetRelayAdmitter(native.admitter())
		service.SetRelayReleaser(native.releaser())
		go native.serve(connection)
		logger.Info("native relay listening", "addr", bind.String(), "advertised_endpoint", config.Endpoint)
	}

	go service.RunReleases(context.Background())

	// Requests converge expired leases as they arrive. A session whose players
	// all vanished sends none, so without this its allocation would stay open.
	go func() {
		for range time.Tick(convergeInterval) {
			if err := service.Converge(time.Now()); err != nil {
				logger.Error("lease convergence failed", "error", err)
			}
		}
	}()

	server := &http.Server{Addr: addr, Handler: externalruntime.NewHandler(service)}
	logger.Info("bindery external-runtime reference service listening",
		"addr", addr,
		"relay_provider", config.Provider,
		"relay_endpoint", config.Endpoint,
		"relay_fleet", config.Fleet,
		"region", config.Region,
		"policy_version", config.PolicyVersion,
		"allocator_revision", config.Revision,
		"allocator_config_digest", config.ConfigDigest,
		"state_path", statePath)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
