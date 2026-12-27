package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/externalruntime"
	"github.com/bayleafwalker/bindery-core/internal/relay"
	"github.com/bayleafwalker/bindery-core/pkg/relayv1"
)

// nativeRelay runs Bindery's own relay inside the control plane process and
// closes the loop that env-configured deployments leave open: a session
// created here allocates on this relay, and the clients that enroll into that
// session are admitted to it as they arrive.
//
// Running it in-process is what makes the transport key transferable at all.
// Enrollment mints the key, hands it to the client once and keeps only a
// sha256 verifier, so the key can be given to the relay only on the enrollment
// call itself. Across a process boundary that hand-off needs an authenticated,
// encrypted admin channel; in-process it is a function call.
type nativeRelay struct {
	service *relay.Relay
	logger  *slog.Logger
	lease   time.Duration

	// owners maps an allocation to the session it was opened for, so that a
	// release closes it for that session and no other.
	mu     sync.Mutex
	owners map[string]string
}

func newNativeRelay(config allocatorConfig, logger *slog.Logger) *nativeRelay {
	relayConfig := relay.Config{
		DatagramLimit:    envInt("BINDERY_RELAY_DATAGRAM_LIMIT", relayv1.DefaultDatagramLimit),
		PacketsPerSecond: envInt("BINDERY_RELAY_PACKETS_PER_SECOND", 1000),
		BytesPerSecond:   envInt("BINDERY_RELAY_BYTES_PER_SECOND", 1<<20),
	}
	return &nativeRelay{
		service: relay.New(relayConfig),
		logger:  logger,
		owners:  make(map[string]string),
		lease:   time.Duration(envInt("BINDERY_RELAY_LEASE_SECONDS", 86400)) * time.Second,
	}
}

func (n *nativeRelay) start() error { return n.service.Start() }

// admitter is the externalruntime seam implementation. Lease policy lives here
// rather than in the control plane, which knows when a client arrived but not
// how long this deployment intends to carry it.
func (n *nativeRelay) admitter() externalruntime.RelayAdmitter {
	return func(admission externalruntime.RelayAdmission) error {
		n.mu.Lock()
		defer n.mu.Unlock()
		if owner, ok := n.owners[admission.RelayAllocationID]; ok && owner != admission.SessionID {
			return errors.New("relay allocation belongs to another session")
		}
		err := n.service.AdmitClient(
			admission.RelayAllocationID,
			admission.ClientID,
			admission.TransportKey,
			admission.AdmittedAt.Add(n.lease),
		)
		if err != nil {
			n.logger.Error("relay admission failed",
				"allocation_id", admission.RelayAllocationID,
				"client_id", admission.ClientID,
				"error", err)
			return err
		}
		n.owners[admission.RelayAllocationID] = admission.SessionID
		n.logger.Info("relay admitted client",
			"allocation_id", admission.RelayAllocationID,
			"client_id", admission.ClientID,
			"client_class", string(admission.ClientClass),
			"session_id", admission.SessionID)
		return nil
	}
}

// releaser closes the allocation of a session that is over, so its clients'
// packets stop being forwarded and a draining relay can become empty. A
// repeated release finds nothing to close, which is the intended result.
func (n *nativeRelay) releaser() externalruntime.RelayReleaser {
	return func(_ context.Context, release externalruntime.RelayRelease) error {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.owners[release.RelayAllocationID] != release.SessionID {
			return nil // never opened, already closed, or another session's
		}
		err := n.service.CloseAllocation(release.RelayAllocationID, release.ReleasedAt)
		if errors.Is(err, relay.ErrAllocationNotFound) {
			err = nil
		}
		if err != nil {
			return err
		}
		delete(n.owners, release.RelayAllocationID)
		n.logger.Info("relay released allocation",
			"allocation_id", release.RelayAllocationID,
			"session_id", release.SessionID)
		return nil
	}
}

// serve returns only when the socket closes.
func (n *nativeRelay) serve(connection *net.UDPConn) { n.service.Serve(connection, n.logger) }

// listenAddress resolves the address to bind. BINDERY_RELAY_ADDR wins when it
// is set; otherwise the relay binds every interface on the port the placement
// record advertises, so what clients are told and what is listening cannot
// drift apart by default.
func listenAddress(endpoint string) (*net.UDPAddr, error) {
	if override := strings.TrimSpace(os.Getenv("BINDERY_RELAY_ADDR")); override != "" {
		return net.ResolveUDPAddr("udp", override)
	}
	_, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, fmt.Errorf("relay endpoint %q is not host:port: %w", endpoint, err)
	}
	return net.ResolveUDPAddr("udp", ":"+port)
}

func envInt(name string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}
