// Package relayfleet lets one control plane place sessions on several relay
// processes: the control channel between them, and the registry that allocates,
// drains and gives up on relays.
package relayfleet

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/relay"

	"github.com/bayleafwalker/bindery-core/pkg/relayv1"
)

// Table is what a relay reports about itself.
type Table struct {
	RelayID          string              `json:"relay_id"`
	State            relay.State         `json:"state"`
	Failure          string              `json:"failure,omitempty"`
	MaxAllocations   int                 `json:"max_allocations"`
	PacketsPerSecond int                 `json:"packets_per_second"`
	BytesPerSecond   int                 `json:"bytes_per_second"`
	Allocations      map[string][]string `json:"allocations"` // allocation id -> client ids
}

// What one relay may hold and say. A relay is refused its start with more, so
// an answer beyond these is not a busy relay but a broken or hostile one.
const (
	MaxAllocations = 1024
	MaxClients     = 8192 // over all allocations

	maxTableBytes   = 1 << 20 // a full table is under half of it
	maxErrorBytes   = 4 << 10
	maxCloses       = 256 // allocations named by one close
	maxRequestBytes = 16 << 10
	maxPacketRate   = 10_000_000
	maxByteRate     = 10_000_000_000
)

// check refuses a table no relay of ours would send and bounds the numbers in
// one that is only odd. What a relay says is used to choose among relays and to
// decide about its own sessions; it never becomes part of an address or a path.
func (t *Table) check(relayID string) error {
	if t.RelayID != relayID {
		return fmt.Errorf("control address answers as relay %.64q", t.RelayID)
	}
	switch t.State {
	case relay.Starting, relay.Accepting, relay.Draining, relay.Empty, relay.Terminating, relay.Failed:
	default:
		return fmt.Errorf("relay reports the unknown state %.64q", t.State)
	}
	if len(t.Failure) > 256 || len(t.Allocations) > MaxAllocations {
		return errors.New("relay table is over its limits")
	}
	clients := 0
	for id, held := range t.Allocations {
		clients += len(held)
		for _, id := range append([]string{id}, held...) {
			if _, err := relayv1.PeekMustUUID(id); err != nil {
				return errors.New("relay table holds a malformed id")
			}
		}
	}
	if clients > MaxClients {
		return errors.New("relay table is over its limits")
	}
	t.MaxAllocations = min(max(t.MaxAllocations, 0), MaxAllocations)
	t.PacketsPerSecond = min(max(t.PacketsPerSecond, 0), maxPacketRate)
	t.BytesPerSecond = min(max(t.BytesPerSecond, 0), maxByteRate)
	return nil
}

// Control is one relay as the control plane reaches it. Durations rather than
// instants cross the wire, so the two clocks need not agree.
type Control interface {
	Table(ctx context.Context) (Table, error)
	Reserve(ctx context.Context, allocationID string, lease time.Duration) error
	Admit(ctx context.Context, allocationID, clientID string, key []byte, lease time.Duration) error
	Close(ctx context.Context, allocationIDs []string) error // at most maxCloses
	Drain(ctx context.Context, within time.Duration) error
}

type controlRequest struct {
	ClientID     string `json:"client_id,omitempty"`
	TransportKey []byte `json:"transport_key,omitempty"`
	Milliseconds int64  `json:"milliseconds"`

	AllocationIDs []string `json:"allocation_ids,omitempty"`
}

type controlError struct {
	Code string `json:"code"`
}

// Refusals the control plane acts on. Any other failure means it cannot know
// what the relay did.
var refusals = map[string]error{
	"not-accepting": relay.ErrNotAccepting,
	"at-capacity":   relay.ErrAtCapacity,
	"rejected":      errRejected,
	"other-control": ErrOtherControlPlane,
}

var errRejected = errors.New("relay rejected the request")

// ErrOtherControlPlane is a relay's answer to a control plane that did not
// place the sessions it is carrying.
var ErrOtherControlPlane = errors.New("relay is carrying another control plane's sessions")

// controllerHeader names the control plane, by the identity kept beside its
// state.
const controllerHeader = "Bindery-Control-Plane"

// NewHandler serves the relay side of the control channel. It hands out
// transport keys' effects and accepts orders, so it must only ever be served
// with ServerTLS.
//
// While the relay holds an allocation it belongs to the control plane that
// placed it. A second one with a state of its own would find those allocations
// claimed by no session it knows and close them, so it is refused. An empty
// relay takes orders from whichever asks.
func NewHandler(relayID string, service *relay.Relay, config relay.Config, clock func() time.Time) http.Handler {
	mux := http.NewServeMux()
	var lock sync.Mutex
	owner := ""
	// admit is called with lock held.
	admit := func(r *http.Request) bool {
		_, _, allocations := service.Table()
		return len(allocations) == 0 || r.Header.Get(controllerHeader) == owner
	}
	mux.HandleFunc("GET /control/v1/table", func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		service.Tick(clock())
		if !admit(r) {
			refuse(w, "other-control")
			return
		}
		state, failure, allocations := service.Table()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Table{RelayID: relayID, State: state, Failure: failure, MaxAllocations: config.MaxAllocations, PacketsPerSecond: config.PacketsPerSecond, BytesPerSecond: config.BytesPerSecond, Allocations: allocations})
	})
	order := func(pattern string, act func(r *http.Request, request controlRequest, now time.Time) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			var request controlRequest
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&request); err != nil {
				refuse(w, "rejected")
				return
			}
			lock.Lock()
			defer lock.Unlock()
			now := clock()
			service.Tick(now)
			if r.Header.Get(controllerHeader) == "" {
				refuse(w, "rejected")
				return
			}
			if !admit(r) {
				refuse(w, "other-control")
				return
			}
			owner = r.Header.Get(controllerHeader)
			switch err := act(r, request, now); {
			case err == nil:
				w.WriteHeader(http.StatusNoContent)
			case errors.Is(err, relay.ErrNotAccepting):
				refuse(w, "not-accepting")
			case errors.Is(err, relay.ErrAtCapacity):
				refuse(w, "at-capacity")
			default:
				refuse(w, "rejected")
			}
		})
	}
	until := func(now time.Time, request controlRequest) time.Time {
		return now.Add(time.Duration(request.Milliseconds) * time.Millisecond)
	}
	order("PUT /control/v1/allocations/{id}", func(r *http.Request, request controlRequest, now time.Time) error {
		return service.Reserve(r.PathValue("id"), until(now, request))
	})
	order("POST /control/v1/allocations/{id}/clients", func(r *http.Request, request controlRequest, now time.Time) error {
		return service.AdmitClient(r.PathValue("id"), request.ClientID, request.TransportKey, until(now, request))
	})
	order("POST /control/v1/close", func(_ *http.Request, request controlRequest, now time.Time) error {
		for _, id := range request.AllocationIDs {
			if err := service.CloseAllocation(id, now); err != nil && !errors.Is(err, relay.ErrAllocationNotFound) {
				return err
			}
		}
		return nil
	})
	order("POST /control/v1/drain", func(_ *http.Request, request controlRequest, now time.Time) error {
		return service.DrainBy(until(now, request))
	})
	return mux
}

func refuse(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(controlError{Code: code})
}

type httpControl struct {
	base     string
	identity string
	client   *http.Client
}

// Dial returns the control plane's side of the channel to one relay. Use a
// client of its own for each, from NewHTTPClient.
//
// It never follows a redirect. The client holds the certificate every relay
// obeys, so a relay that could send it elsewhere could command the others.
func Dial(baseURL, identity string, client *http.Client) Control {
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &httpControl{base: baseURL, identity: identity, client: &direct}
}

// NewHTTPClient returns a client for one relay's control channel.
//
// It takes no proxy from the environment, because the channel carries transport
// keys. It stays on HTTP/1.1, where a call that times out takes its connection
// with it: over HTTP/2 every later call would share a connection that died
// silently, and a healthy relay would be given up as lost.
func NewHTTPClient(tlsConfig *tls.Config) *http.Client {
	return &http.Client{Transport: &http.Transport{
		TLSClientConfig:        tlsConfig,
		TLSNextProto:           map[string]func(string, *tls.Conn) http.RoundTripper{},
		IdleConnTimeout:        time.Minute,
		MaxResponseHeaderBytes: 16 << 10,
	}}
}

func (c *httpControl) call(ctx context.Context, method, path string, request *controlRequest, response any) error {
	var body io.Reader
	if request != nil {
		encoded, err := json.Marshal(request)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	httpRequest, err := http.NewRequestWithContext(ctx, method, c.base+"/control/v1"+path, body)
	if err != nil {
		return err
	}
	httpRequest.Header.Set(controllerHeader, c.identity)
	result, err := c.client.Do(httpRequest)
	if err != nil {
		c.client.CloseIdleConnections() // they may be as dead as this one; dial again
		return err
	}
	defer result.Body.Close()
	limited := io.LimitReader(result.Body, maxErrorBytes)
	if result.StatusCode == http.StatusConflict {
		var refusal controlError
		if err := json.NewDecoder(limited).Decode(&refusal); err == nil && refusals[refusal.Code] != nil {
			return refusals[refusal.Code]
		}
	}
	if result.StatusCode/100 != 2 {
		return fmt.Errorf("relay control answered HTTP %d", result.StatusCode)
	}
	if response == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(result.Body, maxTableBytes)).Decode(response)
}

func (c *httpControl) Table(ctx context.Context) (Table, error) {
	var table Table
	err := c.call(ctx, http.MethodGet, "/table", nil, &table)
	return table, err
}

func (c *httpControl) Reserve(ctx context.Context, allocationID string, lease time.Duration) error {
	return c.call(ctx, http.MethodPut, "/allocations/"+url.PathEscape(allocationID), &controlRequest{Milliseconds: lease.Milliseconds()}, nil)
}

func (c *httpControl) Admit(ctx context.Context, allocationID, clientID string, key []byte, lease time.Duration) error {
	return c.call(ctx, http.MethodPost, "/allocations/"+url.PathEscape(allocationID)+"/clients", &controlRequest{ClientID: clientID, TransportKey: key, Milliseconds: lease.Milliseconds()}, nil)
}

func (c *httpControl) Close(ctx context.Context, allocationIDs []string) error {
	return c.call(ctx, http.MethodPost, "/close", &controlRequest{AllocationIDs: allocationIDs}, nil)
}

func (c *httpControl) Drain(ctx context.Context, within time.Duration) error {
	return c.call(ctx, http.MethodPost, "/drain", &controlRequest{Milliseconds: within.Milliseconds()}, nil)
}

// TLSFiles names the PEM files of one end of the channel. CA signs both ends
// and should sign nothing else. A relay's certificate carries the serverAuth
// extended key usage and the control plane's carries clientAuth; keeping them
// apart is what stops one relay from giving orders to another.
type TLSFiles struct{ Cert, Key, CA string }

func (f TLSFiles) load() (tls.Certificate, *x509.CertPool, error) {
	certificate, err := tls.LoadX509KeyPair(f.Cert, f.Key)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("relay control certificate: %w", err)
	}
	encoded, err := os.ReadFile(f.CA)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("relay control CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(encoded) {
		return tls.Certificate{}, nil, errors.New("relay control CA holds no certificate")
	}
	return certificate, pool, nil
}

// ServerTLS is the relay's end: it answers only a client certificate from CA.
func (f TLSFiles) ServerTLS() (*tls.Config, error) {
	certificate, pool, err := f.load()
	if err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}, nil
}

// ClientTLS is the control plane's end.
func (f TLSFiles) ClientTLS() (*tls.Config, error) {
	certificate, pool, err := f.load()
	if err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}, RootCAs: pool}, nil
}
