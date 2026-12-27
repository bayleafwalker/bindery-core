package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/externalruntime"
	"github.com/bayleafwalker/bindery-core/internal/relay"
	"github.com/bayleafwalker/bindery-core/internal/relayfleet"
)

// servedFleet joins the relay fleet to the session service. Relays are separate
// cmd/bindery-udp-relay processes; this process carries no datagrams, so
// matches go on while it restarts.
type servedFleet struct {
	*relayfleet.Fleet
	config   allocatorConfig
	logger   *slog.Logger
	interval time.Duration
	listed   []byte
}

func newServedFleet(config allocatorConfig, identity string, logger *slog.Logger) (*servedFleet, error) {
	tlsConfig, err := relayfleet.TLSFiles{
		Cert: os.Getenv("BINDERY_RELAY_CONTROL_TLS_CERT"),
		Key:  os.Getenv("BINDERY_RELAY_CONTROL_TLS_KEY"),
		CA:   os.Getenv("BINDERY_RELAY_CONTROL_TLS_CA"),
	}.ClientTLS()
	if err != nil {
		return nil, err
	}
	seconds := func(name string, fallback int) time.Duration {
		return time.Duration(envInt(name, fallback)) * time.Second
	}
	fleet := &servedFleet{
		Fleet: relayfleet.New(relayfleet.Options{
			ProviderID:  binderyNativeProviderID,
			Lease:       seconds("BINDERY_RELAY_LEASE_SECONDS", 86400),
			CallTimeout: time.Second,
			PlaceWithin: 3 * time.Second,
			LossAfter:   seconds("BINDERY_RELAY_LOSS_SECONDS", 10),
			DrainWithin: seconds("BINDERY_RELAY_DRAIN_SECONDS", 3600),
			Headroom:    envInt("BINDERY_RELAY_HEADROOM", 1),
			Clock:       time.Now,
			Logger:      logger,
		}, func(spec relayfleet.Spec) relayfleet.Control {
			return relayfleet.Dial(spec.ControlURL, identity, relayfleet.NewHTTPClient(tlsConfig))
		}),
		config:   config,
		logger:   logger,
		interval: seconds("BINDERY_RELAY_POLL_SECONDS", 2),
	}
	return fleet, fleet.readList()
}

// readList applies the relay list if it changed. The file is the whole scaling
// interface: whatever adds or removes relays edits it.
func (f *servedFleet) readList() error {
	encoded, err := os.ReadFile(f.config.Fleet)
	if err != nil {
		return fmt.Errorf("relay list: %w", err)
	}
	if bytes.Equal(encoded, f.listed) {
		return nil
	}
	specs, err := relayfleet.ParseSpecs(encoded)
	if err != nil {
		return err
	}
	f.SetRelays(specs)
	f.listed = encoded
	f.logger.Info("relay list applied", "relays", len(specs))
	return nil
}

func (f *servedFleet) allocator() externalruntime.PlacementAllocator {
	return func(intent externalruntime.PlacementIntent) (externalruntime.PublicPlacement, error) {
		allocationID, err := newUUIDv4()
		if err != nil {
			return externalruntime.PublicPlacement{}, err
		}
		// Clients enroll after placement, so no participant has a probe yet.
		placed, err := f.Allocate(allocationID, relay.PlacementRequest{AllowedRegions: intent.AllowedRegions, LatencyP95MS: intent.LatencyP95MS})
		if err != nil {
			f.logger.Warn("relay placement refused", "decision", placed.Decision, "error", err)
			return externalruntime.PublicPlacement{}, err
		}
		f.logger.Info("relay placement", "allocation_id", allocationID, "decision", placed.Decision)
		eligible := 0
		for _, input := range placed.Decision.Inputs {
			if input.Exclusion == "" {
				eligible++
			}
		}
		return externalruntime.PublicPlacement{
			Region:            placed.Decision.Region,
			RelayProviderID:   binderyNativeProviderID,
			RelayAllocationID: allocationID,
			RelayEndpoint:     placed.Endpoint,
			PolicyVersion:     placed.Decision.PolicyVersion,
			DecisionSummary:   fmt.Sprintf("relay %s in %s; %d of %d relays eligible; p95 intent %dms not checked, no probes at placement", placed.Decision.RelayID, placed.Decision.Region, eligible, len(placed.Decision.Inputs), intent.LatencyP95MS),
			Allocator: externalruntime.ImplementationIdentity{
				Implementation: binderyNativeProviderID,
				Repository:     allocatorRepository,
				Revision:       f.config.Revision,
				ConfigDigest:   placed.ConfigDigest,
			},
		}, nil
	}
}

func (f *servedFleet) admitter() externalruntime.RelayAdmitter {
	return func(admission externalruntime.RelayAdmission) error {
		err := f.Admit(admission.RelayEndpoint, admission.RelayAllocationID, admission.ClientID, admission.TransportKey)
		if err != nil {
			f.logger.Error("relay admission failed", "allocation_id", admission.RelayAllocationID, "client_id", admission.ClientID, "error", err)
		}
		return err
	}
}

func (f *servedFleet) releaser() externalruntime.RelayReleaser {
	return func(_ context.Context, release externalruntime.RelayRelease) error {
		f.Release(release.RelayAllocationID)
		return nil
	}
}

// startRound begins a round with every relay and returns how to wait for it.
func (f *servedFleet) startRound(service *externalruntime.Service) func() error {
	if err := f.readList(); err != nil {
		f.logger.Error("relay list not applied; the previous one stays", "error", err)
	}
	return f.StartRound(service)
}

func (f *servedFleet) run(service *externalruntime.Service) {
	ticker := time.NewTicker(f.interval)
	for {
		select {
		case <-ticker.C:
		case <-f.Woken():
		}
		wait := f.startRound(service)
		// A relay that is slow to finish must not hold up the next round.
		go f.logRound(wait)
	}
}

func (f *servedFleet) logRound(wait func() error) {
	if err := wait(); err != nil {
		f.logger.Error("relay reconciliation failed", "error", err)
	}
}
