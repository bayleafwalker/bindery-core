package relay

import (
	"errors"
	"log/slog"
	"net"
	"time"

	"github.com/bayleafwalker/bindery-core/pkg/relayv1"
)

// errUnknownEndpoint marks a drop caused by a recipient that has not yet
// spoken. It is the expected state at the start of a match, not a fault.
var errUnknownEndpoint = errors.New("recipient endpoint has not been learned yet")

// deliveryError wraps a failure raised by the delivery callback, which is the
// only part of forwarding that runs after the relay has authenticated the
// sender. Endpoint learning keys off that distinction: an address may be
// trusted once the packet from it verified against the sender's key, and never
// before, or a forged header would let anyone rebind a victim's endpoint.
type deliveryError struct{ err error }

func (e deliveryError) Error() string { return e.err.Error() }
func (e deliveryError) Unwrap() error { return e.err }

// Serve runs the datagram loop for clients admitted at run time. Nobody can say
// ahead of time where such a client will send from, so its address is learned
// from its own authenticated traffic and forgotten with its allocation. Serve
// returns only when the socket closes or fails.
func (r *Relay) Serve(connection *net.UDPConn, logger *slog.Logger) {
	buffer := make([]byte, 64*1024)
	for {
		length, source, readErr := connection.ReadFromUDP(buffer)
		if readErr != nil {
			var netErr net.Error
			if errors.As(readErr, &netErr) && netErr.Timeout() {
				continue
			}
			if !errors.Is(readErr, net.ErrClosed) {
				logger.Error("udp read failed", "error", readErr)
				r.Fail("udp-read-failed")
			}
			return
		}
		datagram := append([]byte(nil), buffer[:length]...)
		header, peekErr := relayv1.Peek(datagram, r.config.DatagramLimit)
		if peekErr != nil {
			continue
		}
		err := r.Forward(datagram, header.SenderID, time.Now().UTC(), func(recipientID string, output []byte) error {
			address := r.address(header.AllocationID, recipientID)
			if address == nil {
				return deliveryError{err: errUnknownEndpoint}
			}
			if _, writeErr := connection.WriteToUDP(output, address); writeErr != nil {
				return deliveryError{err: writeErr}
			}
			return nil
		})
		// Learn only from packets the relay authenticated. err == nil proves
		// that; so does a delivery failure, which can only be reached after
		// the sender's key verified. Every other error is pre-authentication.
		var delivery deliveryError
		if (err == nil || errors.As(err, &delivery)) && r.learn(header.AllocationID, header.SenderID, source) {
			logger.Info("relay learned client endpoint", "client_id", header.SenderID, "endpoint", source.String())
		}
	}
}

func (r *Relay) address(allocationID, clientID string) *net.UDPAddr {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if allocation, ok := r.allocations[allocationID]; ok {
		if client, ok := allocation.clients[clientID]; ok {
			return client.address
		}
	}
	return nil
}

// learn reports whether the client's address changed.
func (r *Relay) learn(allocationID, clientID string, source *net.UDPAddr) bool {
	known := r.address(allocationID, clientID)
	if known != nil && known.Port == source.Port && known.IP.Equal(source.IP) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	allocation, ok := r.allocations[allocationID]
	if !ok {
		return false // closed while this packet was being forwarded
	}
	client, ok := allocation.clients[clientID]
	if !ok {
		return false
	}
	client.address = source
	return true
}
