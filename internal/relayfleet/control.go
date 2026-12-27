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

// Control is one relay as the control plane reaches it. Durations rather than
// instants cross the wire, so the two clocks need not agree.
type Control interface {
	Table(ctx context.Context) (Table, error)
	Reserve(ctx context.Context, allocationID string, lease time.Duration) error
	Admit(ctx context.Context, allocationID, clientID string, key []byte, lease time.Duration) error
	Close(ctx context.Context, allocationID string) error
	Drain(ctx context.Context, within time.Duration) error
}

type controlRequest struct {
	ClientID     string `json:"client_id,omitempty"`
	TransportKey []byte `json:"transport_key,omitempty"`
	Milliseconds int64  `json:"milliseconds"`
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
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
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
	order("POST /control/v1/allocations/{id}/close", func(r *http.Request, _ controlRequest, now time.Time) error {
		if err := service.CloseAllocation(r.PathValue("id"), now); !errors.Is(err, relay.ErrAllocationNotFound) {
			return err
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

// Dial returns the control plane's side of the channel to one relay.
func Dial(baseURL, identity string, client *http.Client) Control {
	return &httpControl{base: baseURL, identity: identity, client: client}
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
		return err
	}
	defer result.Body.Close()
	limited := io.LimitReader(result.Body, 16<<20)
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
	return json.NewDecoder(limited).Decode(response)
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

func (c *httpControl) Close(ctx context.Context, allocationID string) error {
	return c.call(ctx, http.MethodPost, "/allocations/"+url.PathEscape(allocationID)+"/close", &controlRequest{}, nil)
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
