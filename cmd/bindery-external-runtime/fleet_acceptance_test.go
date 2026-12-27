package main

// The served fleet as separate operating system processes: the built control
// plane and several built relays, joined by mutual TLS, with real datagrams.
// Players are this test, and everything is on one machine. Runs with
// `make external-runtime-acceptance`.

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/externalruntime"
	"github.com/bayleafwalker/bindery-core/internal/relayfleet"
	"github.com/bayleafwalker/bindery-core/internal/relayfleet/controltest"
)

type relayProcess struct {
	t     *testing.T
	spec  relayfleet.Spec
	admin string
	env   []string
	bin   string
	cmd   *exec.Cmd
	log   processLog
}

func (r *relayProcess) start() {
	r.t.Helper()
	r.cmd = exec.Command(r.bin)
	r.cmd.Env, r.cmd.Stdout, r.cmd.Stderr = r.env, &r.log, &r.log
	if err := r.cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	waitFor(r.t, 10*time.Second, r.spec.RelayID+" to be ready", func() bool {
		response, err := http.Get("http://" + r.admin + "/readyz")
		if err != nil {
			return false
		}
		response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
}

// wait returns the exit code of a relay that was told to stop.
func (r *relayProcess) wait(within time.Duration) int {
	r.t.Helper()
	done := make(chan struct{})
	go func() { _ = r.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(within):
		r.t.Fatalf("%s is still running after %s", r.spec.RelayID, within)
	}
	code := r.cmd.ProcessState.ExitCode()
	r.cmd = nil
	return code
}

func (r *relayProcess) kill() {
	if r.cmd != nil {
		_ = r.cmd.Process.Kill()
		_ = r.cmd.Wait()
		r.cmd = nil
	}
}

// metric is the relay's own account, not the control plane's.
func (r *relayProcess) metric(name string) string {
	r.t.Helper()
	response, err := http.Get("http://" + r.admin + "/metrics")
	if err != nil {
		r.t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	for _, line := range strings.Split(string(body), "\n") {
		if value, ok := strings.CutPrefix(line, name+" "); ok {
			return value
		}
	}
	r.t.Fatalf("no metric %s in %s", name, body)
	return ""
}

func waitFor(t *testing.T, within time.Duration, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(within); !done(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited %s for %s", within, what)
		}
	}
}

func TestFleetAcceptance(t *testing.T) {
	if os.Getenv("BINDERY_SYNTHETIC_ACCEPTANCE") != "1" {
		t.Skip("set BINDERY_SYNTHETIC_ACCEPTANCE=1 (make external-runtime-acceptance)")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "bindery-udp-relay")
	if out, err := exec.Command("go", "build", "-o", binary, "../bindery-udp-relay").CombinedOutput(); err != nil {
		t.Fatalf("build relay: %v\n%s", err, out)
	}
	ca := controltest.NewCA(t)
	controlTLS := func(name string, usage x509.ExtKeyUsage) []string {
		cert, key, authority := ca.Issue(name, usage)
		return []string{"BINDERY_RELAY_CONTROL_TLS_CERT=" + cert, "BINDERY_RELAY_CONTROL_TLS_KEY=" + key, "BINDERY_RELAY_CONTROL_TLS_CA=" + authority}
	}

	var specs []relayfleet.Spec
	relays := map[string]*relayProcess{} // by endpoint
	list := filepath.Join(dir, "relays.json")
	writeList := func() {
		encoded, err := json.Marshal(map[string]any{"relays": specs})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(list+".new", encoded, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(list+".new", list); err != nil {
			t.Fatal(err)
		}
	}
	addRelay := func() *relayProcess {
		id := fmt.Sprintf("relay-%d", len(specs)+1)
		udp, control, admin := freeAddress(t, "udp"), freeAddress(t, "tcp"), freeAddress(t, "tcp")
		r := &relayProcess{t: t, bin: binary, admin: admin, spec: relayfleet.Spec{RelayID: id, Region: "eu-north", Endpoint: udp, ControlURL: "https://" + control}}
		r.env = append(append(os.Environ(), controlTLS(id, x509.ExtKeyUsageServerAuth)...),
			"BINDERY_RELAY_ID="+id, "BINDERY_RELAY_ADDR="+udp, "BINDERY_RELAY_CONTROL_ADDR="+control, "BINDERY_RELAY_ADMIN_ADDR="+admin,
			"BINDERY_RELAY_MAX_ALLOCATIONS=2", "BINDERY_RELAY_DRAIN_SECONDS=4")
		r.start()
		t.Cleanup(func() {
			r.kill()
			if t.Failed() {
				t.Logf("%s log:\n%s", id, r.log.String())
			}
		})
		specs = append(specs, r.spec)
		relays[udp] = r
		return r
	}
	for range 3 {
		addRelay()
	}
	writeList()
	plane := startControlPlane(t, append(controlTLS("control", x509.ExtKeyUsageClientAuth),
		"BINDERY_RELAY_FLEET="+list, "BINDERY_RELAY_POLL_SECONDS=1", "BINDERY_RELAY_LOSS_SECONDS=3", "BINDERY_RELAY_DRAIN_SECONDS=600")...)

	on := func(m *syntheticMatch) *relayProcess { return relays[m.relay.String()] }
	expectFailed := func(m *syntheticMatch, reason string) {
		t.Helper()
		waitFor(t, 15*time.Second, m.name+" to fail", func() bool { return m.session().Phase == externalruntime.SessionFailed })
		transitions := m.session().Transitions
		if got := transitions[len(transitions)-1].Reason; got != reason {
			t.Fatalf("%s failed with %q, want %q", m.name, got, reason)
		}
	}
	refused := func(name string) bool {
		return plane.call("POST", "/v1/sessions", plane.identity(name), key(name), syntheticSession(), nil) >= 500
	}

	// Six places, six matches, two on each relay.
	var matches []*syntheticMatch
	byRelay := map[*relayProcess][]*syntheticMatch{}
	for i := range 6 {
		m := plane.newMatch(fmt.Sprintf("match-%d", i))
		matches = append(matches, m)
		byRelay[on(m)] = append(byRelay[on(m)], m)
	}
	for r, carried := range byRelay {
		if len(carried) != 2 || r.metric("bindery_relay_allocations") != "2" {
			t.Fatalf("%s carries %d matches and counts %s", r.spec.RelayID, len(carried), r.metric("bindery_relay_allocations"))
		}
	}
	if !refused("overflow") {
		t.Fatal("a seventh match was placed on six places")
	}

	// Scale out: the list gains a relay, and new matches go there.
	fourth := addRelay()
	writeList()
	waitFor(t, 5*time.Second, "the new relay to be used", func() bool { return strings.Contains(plane.log.String(), `"relay_id":"relay-4"`) })
	if m := plane.newMatch("scaled-out"); on(m) != fourth {
		t.Fatalf("placed on %s", on(m).spec.RelayID)
	} else {
		m.finish()
	}

	// The control plane is killed. Matches do not notice, and are still
	// running when it returns.
	plane.kill()
	for _, m := range matches {
		m.exchange("while the control plane is down")
	}
	plane.start()
	for _, m := range matches {
		m.expectPhase(externalruntime.SessionRunning)
		m.exchange("after the control plane returned")
	}

	// A second control plane on the same state refuses to start.
	second := exec.Command(plane.binary)
	second.Env = append(append([]string{}, plane.env...), "BINDERY_EXTERNAL_RUNTIME_ADDR="+freeAddress(t, "tcp"))
	if out, err := second.CombinedOutput(); err == nil || !strings.Contains(string(out), "another control plane") {
		t.Fatalf("second control plane: err = %v\n%s", err, out)
	}

	// A relay is killed. Its two matches fail; the other four go on.
	lost := on(matches[0])
	lost.kill()
	for _, m := range byRelay[lost] {
		expectFailed(m, relayfleet.ReasonRelayLost)
	}
	var left []*relayProcess
	for r, carried := range byRelay {
		if r == lost {
			continue
		}
		left = append(left, r)
		for _, m := range carried {
			m.expectPhase(externalruntime.SessionRunning)
			m.exchange("after another relay died")
		}
	}
	lost.start()
	waitFor(t, 10*time.Second, "the returned relay to be used", func() bool {
		if refused(fmt.Sprintf("probe-%d", time.Now().UnixNano())) {
			return false
		}
		return lost.metric("bindery_relay_allocations") != "0"
	})

	// Drain through the list: the matches finish, then the relay is empty and
	// SIGTERM ends it cleanly.
	drained := left[0]
	for i := range specs {
		if specs[i].RelayID == drained.spec.RelayID {
			specs[i].Draining = true
		}
	}
	writeList()
	waitFor(t, 5*time.Second, "the drain to begin", func() bool { return drained.metric("bindery_relay_accepting_capacity") == "0" })
	for _, m := range byRelay[drained] {
		m.exchange("during the drain")
		m.finish()
	}
	waitFor(t, 5*time.Second, "the drained relay to be empty", func() bool { return drained.metric("bindery_relay_allocations") == "0" })
	if err := drained.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := drained.wait(5 * time.Second); code != 0 {
		t.Fatalf("an empty relay exited with %d", code)
	}

	// SIGTERM with a match that never ends: carried until the deadline, then
	// cut off and recorded as that.
	stuck := left[1]
	if err := stuck.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	for _, m := range byRelay[stuck] {
		m.exchange("before the drain deadline")
	}
	for _, m := range byRelay[stuck] {
		expectFailed(m, relayfleet.ReasonDrainDeadline)
	}
	if code := stuck.wait(15 * time.Second); code == 0 {
		t.Fatal("a relay that cut matches off exited as if it had not")
	}
	logs := plane.log.String()
	for _, r := range relays {
		logs += r.log.String()
	}
	for _, m := range matches {
		for _, client := range []*syntheticClient{m.a, m.b, m.observer} {
			if strings.Contains(logs, base64.RawURLEncoding.EncodeToString(client.key)) || strings.Contains(logs, base64.StdEncoding.EncodeToString(client.key)) {
				t.Fatal("a transport key was logged")
			}
		}
	}
}
