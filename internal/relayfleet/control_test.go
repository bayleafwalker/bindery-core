package relayfleet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/relay"
	"github.com/bayleafwalker/bindery-core/internal/relayfleet/controltest"
)

func files(cert, key, ca string) TLSFiles { return TLSFiles{Cert: cert, Key: key, CA: ca} }

// The channel carries transport keys and drain orders, so who may speak on it
// is the whole of its security.
func TestOnlyTheControlPlaneMayGiveOrders(t *testing.T) {
	ca, stranger := controltest.NewCA(t), controltest.NewCA(t)
	relayFiles := files(ca.Issue("relay", x509.ExtKeyUsageServerAuth))
	serverTLS, err := relayFiles.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	service := relay.New(relay.Config{})
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(NewHandler("relay", service, relay.Config{MaxAllocations: 1}, time.Now))
	server.TLS = serverTLS
	server.StartTLS()
	defer server.Close()

	control, forged := files(ca.Issue("control", x509.ExtKeyUsageClientAuth)), files(stranger.Issue("control", x509.ExtKeyUsageClientAuth))
	for name, test := range map[string]struct {
		files TLSFiles
		ok    bool
	}{
		"control plane":           {control, true},
		"another relay":           {files(ca.Issue("other-relay", x509.ExtKeyUsageServerAuth)), false},
		"client of another CA":    {TLSFiles{Cert: forged.Cert, Key: forged.Key, CA: control.CA}, false},
		"control plane, wrong CA": {TLSFiles{Cert: control.Cert, Key: control.Key, CA: forged.CA}, false},
	} {
		clientTLS, err := test.files.ClientTLS()
		if err != nil {
			t.Fatal(err)
		}
		table, err := Dial(server.URL, "control-1", &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}}).Table(context.Background())
		if (err == nil) != test.ok {
			t.Errorf("%s: err = %v, want accepted = %v", name, err, test.ok)
		}
		if test.ok && (table.RelayID != "relay" || table.State != relay.Accepting) {
			t.Errorf("table = %+v", table)
		}
	}
	bare := server.Client()
	bare.Transport.(*http.Transport).TLSClientConfig.Certificates = nil
	if response, err := bare.Post(server.URL+"/control/v1/drain", "application/json", nil); err == nil {
		response.Body.Close()
		t.Error("a caller without a certificate was answered")
	}
	if service.State() != relay.Accepting {
		t.Fatalf("relay is %s", service.State())
	}
}

// serveTLS starts a relay's control channel with a certificate from ca.
func serveTLS(t *testing.T, ca controltest.CA, handler http.Handler) *httptest.Server {
	t.Helper()
	config, err := files(ca.Issue("relay", x509.ExtKeyUsageServerAuth)).ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS, server.EnableHTTP2 = config, true // as the relay serves it
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func controlTLS(t *testing.T, ca controltest.CA) *tls.Config {
	t.Helper()
	config, err := files(ca.Issue("control", x509.ExtKeyUsageClientAuth)).ClientTLS()
	if err != nil {
		t.Fatal(err)
	}
	return config
}

// The control plane's certificate is obeyed by every relay. A relay that could
// send it to another address, by a redirect, would command the others.
func TestARelayCannotSendTheControlPlaneElsewhere(t *testing.T) {
	ca := controltest.NewCA(t)
	var reached atomic.Int32
	victim := serveTLS(t, ca, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached.Add(1); w.WriteHeader(http.StatusNoContent) }))
	status := 0
	hostile := serveTLS(t, ca, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", victim.URL+"/control/v1/drain")
		w.WriteHeader(status)
	}))
	control := Dial(hostile.URL, "control-1", NewHTTPClient(controlTLS(t, ca)))
	ctx, id := context.Background(), "0198c2c3-4d5e-7f60-8123-000000000001"
	for _, status = range []int{301, 302, 303, 307, 308} {
		for name, call := range map[string]func() error{
			"table":   func() error { _, err := control.Table(ctx); return err },
			"reserve": func() error { return control.Reserve(ctx, id, time.Hour) },
			"admit":   func() error { return control.Admit(ctx, id, id, make([]byte, 32), time.Hour) },
			"close":   func() error { return control.Close(ctx, []string{id}) },
			"drain":   func() error { return control.Drain(ctx, time.Second) },
		} {
			if err := call(); err == nil {
				t.Errorf("%s: HTTP %d was taken for success", name, status)
			}
		}
	}
	if reached.Load() != 0 {
		t.Fatalf("the other relay got %d requests", reached.Load())
	}
}

func TestATableNoRelayWouldSendIsRefused(t *testing.T) {
	const id = "0198c2c3-4d5e-7f60-8123-000000000001"
	answer := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) }))
	defer server.Close()
	fleet := New(Options{CallTimeout: 5 * time.Second}, nil)
	poll := func(body string) (Table, error) {
		answer = body
		return fleet.poll(context.Background(), Dial(server.URL, "control-1", server.Client()), "relay")
	}
	table, err := poll(`{"relay_id":"relay","state":"Accepting","max_allocations":9000000000000000000,"packets_per_second":9000000000000000000,"bytes_per_second":-1,"allocations":{"` + id + `":["` + id + `"]}}`)
	if err != nil || table.MaxAllocations != MaxAllocations || table.PacketsPerSecond != maxPacketRate || table.BytesPerSecond != 0 {
		t.Fatalf("table = %+v, err = %v", table, err)
	}
	var many, crowd strings.Builder
	for i := range MaxAllocations + 1 {
		fmt.Fprintf(&many, `,"0198c2c3-4d5e-7f60-8124-%012x":[]`, i)
	}
	for i := range MaxClients + 1 {
		fmt.Fprintf(&crowd, `,"0198c2c3-4d5e-7f60-8124-%012x"`, i)
	}
	for name, body := range map[string]string{
		"another relay":        `{"relay_id":"other","state":"Accepting"}`,
		"unknown state":        `{"relay_id":"relay","state":"Fine"}`,
		"path as allocation":   `{"relay_id":"relay","state":"Accepting","allocations":{"../drain":[]}}`,
		"path as client":       `{"relay_id":"relay","state":"Accepting","allocations":{"` + id + `":["../drain"]}}`,
		"too many allocations": `{"relay_id":"relay","state":"Accepting","allocations":{` + many.String()[1:] + `}}`,
		"too many clients":     `{"relay_id":"relay","state":"Accepting","allocations":{"` + id + `":[` + crowd.String()[1:] + `]}}`,
		"too long":             `{"relay_id":"relay","state":"Accepting"` + strings.Repeat(" ", maxTableBytes) + `}`,
	} {
		if _, err := poll(body); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A connection can die without either end being told, when something between
// them forgets it. The next poll must dial again and not wait on the dead one.
func TestAConnectionThatDiesSilentlyIsReplaced(t *testing.T) {
	ca := controltest.NewCA(t)
	service := relay.New(relay.Config{})
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	server := serveTLS(t, ca, NewHandler("relay", service, relay.Config{MaxAllocations: 1}, time.Now))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// Each connection forwards until its own generation is cut; bytes are then
	// swallowed and nothing is closed.
	var generation atomic.Int64
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			upstream, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				client.Close()
				return
			}
			born := generation.Load()
			forward := func(to io.Writer, from io.Reader) {
				buffer := make([]byte, 32<<10)
				for {
					n, err := from.Read(buffer)
					if err != nil {
						return
					}
					if generation.Load() == born {
						_, _ = to.Write(buffer[:n])
					}
				}
			}
			var both sync.WaitGroup
			both.Add(2)
			go func() { defer both.Done(); forward(upstream, client); upstream.Close() }()
			go func() { defer both.Done(); forward(client, upstream); client.Close() }()
			go func() { both.Wait(); client.Close(); upstream.Close() }()
		}
	}()
	control := Dial("https://"+listener.Addr().String(), "control-1", NewHTTPClient(controlTLS(t, ca)))
	poll := func(limit time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		_, err := control.Table(ctx)
		return err
	}
	if err := poll(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	generation.Add(1)
	if err := poll(200 * time.Millisecond); err == nil {
		t.Fatal("the connection was not cut")
	}
	if err := poll(10 * time.Second); err != nil {
		t.Fatalf("the poll after it: %v", err)
	}
}
