package relayfleet

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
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
