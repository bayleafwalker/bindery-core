package main

// Process-level acceptance over synthetic clients: the built control plane,
// its in-process native relay, real HTTP and real UDP. The players and the
// observer are this test, not a game. Nothing here is an RA2 run result, and
// a passing run says nothing about what a game observer costs or sees.
//
// Run with `make external-runtime-acceptance`. It takes a little over the
// two-minute client lease, because observer loss is exercised by real expiry.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/externalruntime"
	"github.com/bayleafwalker/bindery-core/pkg/evidencev1"
	"github.com/bayleafwalker/bindery-core/pkg/gatev1"
)

type controlPlane struct {
	t      *testing.T
	binary string
	env    []string
	base   string
	cmd    *exec.Cmd
	log    processLog
}

// processLog can be read while the process still writes to it.
type processLog struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (l *processLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.Write(p)
}

func (l *processLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.String()
}

func freeAddress(t *testing.T, network string) string {
	t.Helper()
	if network == "udp" {
		c, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.LocalAddr().String()
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func startControlPlane(t *testing.T, env ...string) *controlPlane {
	t.Helper()
	dir := t.TempDir()
	binary := filepath.Join(dir, "bindery-external-runtime")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	httpAddr := freeAddress(t, "tcp")
	plane := &controlPlane{t: t, binary: binary, base: "http://" + httpAddr, env: append(append(os.Environ(),
		"BINDERY_EXTERNAL_RUNTIME_ADDR="+httpAddr,
		"BINDERY_RELAY_PROVIDER="+binderyNativeProviderID,
		"BINDERY_BUILD_REVISION="+testBuildRevision,
		"BINDERY_STATE_PATH="+filepath.Join(dir, "state.json"),
	), env...)}
	plane.start()
	t.Cleanup(func() {
		plane.kill()
		if t.Failed() {
			t.Logf("control plane log:\n%s", plane.log.String())
		}
	})
	return plane
}

func (p *controlPlane) start() {
	p.t.Helper()
	p.cmd = exec.Command(p.binary)
	p.cmd.Env, p.cmd.Stdout, p.cmd.Stderr = p.env, &p.log, &p.log
	if err := p.cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; {
		response, err := http.Get(p.base + "/v1/sessions/none")
		if err == nil {
			response.Body.Close()
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("control plane did not start: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// kill is SIGKILL: no drain, no shutdown hook, the way a lost node looks.
func (p *controlPlane) kill() {
	if p.cmd == nil {
		return
	}
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
	p.cmd = nil
}

func (p *controlPlane) call(method, path, token string, headers map[string]string, request, response any) int {
	p.t.Helper()
	var body io.Reader
	if request != nil {
		encoded, err := json.Marshal(request)
		if err != nil {
			p.t.Fatal(err)
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, p.base+path, body)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	result, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer result.Body.Close()
	raw, err := io.ReadAll(result.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	if result.StatusCode < 300 && response != nil {
		if err := json.Unmarshal(raw, response); err != nil {
			p.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return result.StatusCode
}

func (p *controlPlane) must(method, path, token string, headers map[string]string, request, response any) {
	p.t.Helper()
	if status := p.call(method, path, token, headers, request, response); status >= 300 {
		p.t.Fatalf("%s %s: HTTP %d", method, path, status)
	}
}

func key(value string) map[string]string { return map[string]string{"Idempotency-Key": value} }

type syntheticClient struct {
	*relayClient
	lease   string
	capture string
}

type syntheticMatch struct {
	p                 *controlPlane
	creator           string
	sessionID, execID string
	a, b, observer    *syntheticClient
	name              string
	relay             *net.UDPAddr // where the placement sends its clients
}

func (p *controlPlane) identity(handle string) string {
	p.t.Helper()
	var created externalruntime.CreateIdentityResponse
	p.must("POST", "/v1/identities", "", key(handle), externalruntime.CreateIdentityRequest{Handle: handle}, &created)
	return created.AccountToken
}

func syntheticSession() externalruntime.CreateSessionRequest {
	return externalruntime.CreateSessionRequest{
		Compatibility: externalruntime.Compatibility{
			GameFamily: "synthetic", GameVersion: "1", GameHash: testHashA,
			AdapterID: "bindery.synthetic", AdapterVersion: "1", ModID: "none", ModHash: testHashA, MapID: "none", MapHash: testHashB,
		},
		ParticipantPolicy: externalruntime.ParticipantPolicy{RequiredPlayers: 2, MaximumPlayers: 2, MaximumObservers: 1},
		Placement:         externalruntime.PlacementIntent{AllowedRegions: []string{"eu-north"}, LatencyP95MS: 150},
		Capture:           externalruntime.CapturePolicy{SemanticEvents: true, ObserverPreferred: true},
	}
}

// newMatch creates a session, enrolls two players and one observer and takes
// the two players to running.
func (p *controlPlane) newMatch(name string) *syntheticMatch {
	p.t.Helper()
	m := &syntheticMatch{p: p, name: name, creator: p.identity(name + "-a")}
	var session externalruntime.CreateSessionResponse
	p.must("POST", "/v1/sessions", m.creator, key(name), syntheticSession(), &session)
	m.sessionID, m.execID = session.PublicSession.SessionID, session.PublicSession.ExecutionID
	allocation := session.PublicSession.Placement.RelayAllocationID
	var err error
	if m.relay, err = net.ResolveUDPAddr("udp", session.PublicSession.Placement.RelayEndpoint); err != nil {
		p.t.Fatal(err)
	}

	enroll := func(token, instance string, class externalruntime.ClientClass) *syntheticClient {
		headers := key(name + instance)
		headers["X-Session-Join-Credential"] = session.SessionJoinCredential
		var response externalruntime.EnrollmentCreateResponse
		p.must("POST", "/v1/sessions/"+m.sessionID+"/enrollments", token, headers, externalruntime.EnrollmentRequest{
			ClientInstanceID: instance, ClientClass: class,
			Adapter:       externalruntime.AdapterRef{ID: "bindery.synthetic", Version: "1"},
			Compatibility: externalruntime.ClientHashes{GameHash: testHashA, ModHash: testHashA, MapHash: testHashB},
		}, &response)
		transport, err := base64.RawURLEncoding.DecodeString(response.TransportCredential)
		if err != nil {
			p.t.Fatal(err)
		}
		socket, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			p.t.Fatal(err)
		}
		p.t.Cleanup(func() { socket.Close() })
		if len(response.CaptureStreamOffers) != 1 {
			p.t.Fatalf("%s was offered %d capture streams, want 1", instance, len(response.CaptureStreamOffers))
		}
		return &syntheticClient{
			relayClient: &relayClient{id: response.PublicEnrollment.ClientID, key: transport, allocationID: allocation, socket: socket},
			lease:       response.ClientLeaseToken, capture: response.CaptureStreamOffers[0].CaptureID,
		}
	}
	m.a = enroll(m.creator, "a", externalruntime.ClientPlayer)
	m.b = enroll(p.identity(name+"-b"), "b", externalruntime.ClientPlayer)
	m.observer = enroll(p.identity(name+"-o"), "o", externalruntime.ClientObserver)
	for _, player := range []*syntheticClient{m.a, m.b} {
		m.report(player, "ready")
	}
	for _, player := range []*syntheticClient{m.a, m.b} {
		m.report(player, "started")
	}
	m.expectPhase(externalruntime.SessionRunning)
	// The relay learns an address from a client's first authenticated packet.
	m.a.send(p.t, m.b.relayClient, m.relay, "hello")
	m.exchange("opening")
	return m
}

func (m *syntheticMatch) report(client *syntheticClient, kind string) {
	m.p.t.Helper()
	id := m.name + client.id + kind
	m.p.must("POST", "/v1/enrollments/"+client.id+"/reports", client.lease, key(id), externalruntime.LifecycleReportRequest{ReportID: id, Kind: kind}, nil)
}

// exchange proves the relay carries packets both ways between the players.
func (m *syntheticMatch) exchange(label string) {
	m.p.t.Helper()
	m.b.send(m.p.t, m.a.relayClient, m.relay, label+" b-to-a")
	if got := string(m.a.receive(m.p.t).Payload); got != label+" b-to-a" {
		m.p.t.Fatalf("a received %q during %s", got, label)
	}
	m.a.send(m.p.t, m.b.relayClient, m.relay, label+" a-to-b")
	for {
		// b may still hold the opening hello if it arrived after b was learned.
		if got := string(m.b.receive(m.p.t).Payload); got == label+" a-to-b" {
			return
		} else if got != "hello" {
			m.p.t.Fatalf("b received %q during %s", got, label)
		}
	}
}

func (m *syntheticMatch) session() externalruntime.PublicSession {
	m.p.t.Helper()
	var session externalruntime.PublicSession
	m.p.must("GET", "/v1/sessions/"+m.sessionID, "", nil, nil, &session)
	return session
}

func (m *syntheticMatch) expectPhase(want externalruntime.SessionPhase) {
	m.p.t.Helper()
	if got := m.session().Phase; got != want {
		m.p.t.Fatalf("%s: session phase = %s, want %s", m.name, got, want)
	}
}

// capture sends one batch holding the given sequences; a tick's payload is
// fixed by its sequence unless overridden.
func (m *syntheticMatch) capture(client *syntheticClient, first, last uint64, overrides map[uint64]string) {
	m.p.t.Helper()
	m.captureFrom(0, client, first, last, overrides)
}

// captureFrom is capture for a producer that started watching late: its
// sequences begin at zero but its game ticks begin at startState.
func (m *syntheticMatch) captureFrom(startState uint64, client *syntheticClient, first, last uint64, overrides map[uint64]string) {
	m.p.t.Helper()
	request := externalruntime.IngestBatchRequest{FirstSequence: first, LastSequence: last}
	for sequence := first; sequence <= last; sequence++ {
		state := startState + sequence
		tick := state * 10
		value, ok := overrides[sequence]
		if !ok {
			value = fmt.Sprintf("state-%d", state)
		}
		request.Events = append(request.Events, externalruntime.TelemetryEventInput{
			EventID: fmt.Sprintf("%s-%s-%d", m.name, client.id, sequence), Sequence: sequence, GameTick: &tick,
			EventType: "synthetic.match.tick", PayloadVersion: "1.0.0", Payload: json.RawMessage(`{"value":"` + value + `"}`),
		})
	}
	m.p.must("POST", "/v1/captures/"+client.capture+"/batches", client.lease, key(fmt.Sprintf("%s%d", client.capture, first)), request, nil)
}

func (m *syntheticMatch) closeCapture(client *syntheticClient, final uint64, gaps [][2]uint64) {
	m.p.t.Helper()
	m.p.must("POST", "/v1/captures/"+client.capture+":close", client.lease, nil, externalruntime.CaptureCloseRequest{
		FinalSequence: &final, ObservedGaps: gaps, EndReason: "synthetic-match-over",
	}, nil)
}

func (m *syntheticMatch) finish() {
	m.p.t.Helper()
	m.report(m.a, "exited")
	m.report(m.b, "exited")
	m.expectPhase(externalruntime.SessionEnded)
	var execution externalruntime.PublicExecution
	m.p.must("GET", "/v1/executions/"+m.execID, "", nil, nil, &execution)
	if execution.Phase != externalruntime.ExecutionEnded {
		m.p.t.Fatalf("%s: execution phase = %s", m.name, execution.Phase)
	}
}

func (m *syntheticMatch) reconcile() externalruntime.EvidenceSetResult {
	m.p.t.Helper()
	var result externalruntime.EvidenceSetResult
	m.p.must("POST", "/v1/executions/"+m.execID+"/evidence-sets", m.creator, key(m.name+"-evidence"),
		externalruntime.ReconcileEvidenceRequest{Method: evidencev1.MethodOrderedHash}, &result)
	return result
}

func streams(result externalruntime.EvidenceSetResult) map[string]evidencev1.ObservationSummary {
	byStream := map[string]evidencev1.ObservationSummary{}
	for _, observation := range result.Observations {
		byStream[observation.StreamID] = observation
	}
	return byStream
}

// expectExcluded asserts that a stream contributed nothing and that the public
// result says which stream and why.
func expectExcluded(t *testing.T, result externalruntime.EvidenceSetResult, captureID string) string {
	t.Helper()
	if _, ok := streams(result)[captureID]; ok {
		t.Fatalf("capture %s contributed despite missing coverage", captureID)
	}
	index := slices.IndexFunc(result.GateResults, func(g externalruntime.PublicGateResult) bool { return g.CaptureID == captureID })
	if index < 0 || result.GateResults[index].Status != string(gatev1.StatusFail) || result.GateResults[index].Reason == "" {
		t.Fatalf("capture %s has no attributable failing gate result: %+v", captureID, result.GateResults)
	}
	return result.GateResults[index].Reason
}

func TestSyntheticAcceptance(t *testing.T) {
	if os.Getenv("BINDERY_SYNTHETIC_ACCEPTANCE") != "1" {
		t.Skip("set BINDERY_SYNTHETIC_ACCEPTANCE=1 (make external-runtime-acceptance)")
	}
	udpAddr := freeAddress(t, "udp")
	plane := startControlPlane(t, "BINDERY_RELAY_ENDPOINT="+udpAddr, "BINDERY_RELAY_ADDR="+udpAddr)

	// ERM-403: every stream that agrees or differs is named by observer and
	// capture, and a stream covering less says which interval it covered.
	t.Run("streams agree", func(t *testing.T) {
		plane.t = t
		m := plane.newMatch("agree")
		for _, client := range []*syntheticClient{m.a, m.b, m.observer} {
			m.capture(client, 0, 3, nil)
			m.closeCapture(client, 3, nil)
		}
		m.finish()
		result := m.reconcile()
		if result.Reconciliation.Outcome != evidencev1.OutcomeConsistent || result.Reconciliation.ComparedObservers != 3 {
			t.Fatalf("reconciliation = %+v", result.Reconciliation)
		}
	})

	t.Run("one stream disagrees", func(t *testing.T) {
		plane.t = t
		m := plane.newMatch("disagree")
		for _, client := range []*syntheticClient{m.a, m.b} {
			m.capture(client, 0, 3, nil)
			m.closeCapture(client, 3, nil)
		}
		m.capture(m.observer, 0, 3, map[uint64]string{2: "something-else"})
		m.closeCapture(m.observer, 3, nil)
		m.finish()
		result := m.reconcile()
		if result.Reconciliation.Outcome != evidencev1.OutcomeInconsistent || len(result.Reconciliation.DistinctHashes) != 2 {
			t.Fatalf("reconciliation = %+v", result.Reconciliation)
		}
		got := streams(result)
		if got[m.a.capture].ObservedHash != got[m.b.capture].ObservedHash || got[m.observer.capture].ObservedHash == got[m.a.capture].ObservedHash {
			t.Fatalf("the differing stream is not identifiable: %+v", result.Observations)
		}
		if got[m.observer.capture].ObserverID != m.observer.id {
			t.Fatalf("observer stream is attributed to %s", got[m.observer.capture].ObserverID)
		}
		// The disagreeing observation itself is publicly readable.
		var page externalruntime.EventPage
		plane.must("GET", "/v1/captures/"+m.observer.capture+"/events", "", nil, nil, &page)
		encoded, _ := json.Marshal(page)
		if !strings.Contains(string(encoded), "something-else") {
			t.Fatalf("observer events do not show the disagreement: %s", encoded)
		}
	})

	t.Run("one stream has a hole", func(t *testing.T) {
		plane.t = t
		m := plane.newMatch("hole")
		for _, client := range []*syntheticClient{m.a, m.b} {
			m.capture(client, 0, 3, nil)
			m.closeCapture(client, 3, nil)
		}
		m.capture(m.observer, 0, 0, nil)
		m.capture(m.observer, 2, 3, nil)
		m.closeCapture(m.observer, 3, [][2]uint64{{1, 1}})
		m.finish()
		result := m.reconcile()
		if result.Reconciliation.Outcome != evidencev1.OutcomeConsistent || result.Reconciliation.ComparedObservers != 2 {
			t.Fatalf("reconciliation = %+v", result.Reconciliation)
		}
		t.Log("excluded:", expectExcluded(t, result, m.observer.capture))
		var capture externalruntime.PublicCapture
		plane.must("GET", "/v1/captures/"+m.observer.capture, "", nil, nil, &capture)
		if !slices.Equal(capture.Completeness.MissingRanges, [][2]uint64{{1, 1}}) {
			t.Fatalf("missing ranges = %v", capture.Completeness.MissingRanges)
		}
	})

	t.Run("observer joins coverage late", func(t *testing.T) {
		plane.t = t
		m := plane.newMatch("late")
		for _, client := range []*syntheticClient{m.a, m.b} {
			m.capture(client, 0, 3, nil)
			m.closeCapture(client, 3, nil)
		}
		// A producer numbers its own stream from zero, so a late start is not
		// a sequence gap. Only the game-tick interval shows it.
		m.captureFrom(2, m.observer, 0, 1, nil)
		m.closeCapture(m.observer, 1, nil)
		m.finish()
		result := m.reconcile()
		got := streams(result)
		if result.Reconciliation.Outcome != evidencev1.OutcomeInconsistent {
			t.Fatalf("reconciliation = %+v", result.Reconciliation)
		}
		late, full := got[m.observer.capture].Interval, got[m.a.capture].Interval
		if *late.FirstGameTick != 20 || *full.FirstGameTick != 0 || *late.LastGameTick != *full.LastGameTick {
			t.Fatalf("intervals do not distinguish the streams: %+v", result.Observations)
		}
	})

	// ERM-402: each way an observer can stop being a good witness leaves the
	// match running, then ended, never failed.
	t.Run("observer reports degraded capture then failure", func(t *testing.T) {
		plane.t = t
		m := plane.newMatch("degraded")
		m.capture(m.observer, 0, 1, nil)
		m.report(m.observer, "capture_degraded")
		m.expectPhase(externalruntime.SessionRunning)
		var degraded externalruntime.PublicCapture
		plane.must("GET", "/v1/captures/"+m.observer.capture, "", nil, nil, &degraded)
		if degraded.Status != string(externalruntime.CaptureDegraded) {
			t.Fatalf("observer capture = %s, want degraded", degraded.Status)
		}
		m.report(m.observer, "failed")
		m.expectPhase(externalruntime.SessionRunning)
		m.exchange("after observer failure")
		for _, client := range []*syntheticClient{m.a, m.b} {
			m.capture(client, 0, 3, nil)
			m.closeCapture(client, 3, nil)
		}
		m.finish()
		result := m.reconcile()
		if result.Reconciliation.Outcome != evidencev1.OutcomeConsistent {
			t.Fatalf("reconciliation = %+v", result.Reconciliation)
		}
		expectExcluded(t, result, m.observer.capture)
	})

	t.Run("observer goes silent until its lease expires", func(t *testing.T) {
		plane.t = t
		m := plane.newMatch("silent")
		m.capture(m.observer, 0, 1, nil)
		// The observer now sends nothing at all. Players keep their leases.
		for deadline := time.Now().Add(125 * time.Second); time.Now().Before(deadline); {
			time.Sleep(15 * time.Second)
			for _, client := range []*syntheticClient{m.a, m.b} {
				plane.must("POST", "/v1/enrollments/"+client.id+":heartbeat", client.lease, nil, nil, nil)
			}
			m.exchange("during observer silence")
		}
		m.expectPhase(externalruntime.SessionRunning)
		var observer externalruntime.PublicEnrollment
		plane.must("GET", "/v1/enrollments/"+m.observer.id, "", nil, nil, &observer)
		if observer.Phase != externalruntime.EnrollmentExpired && observer.Phase != externalruntime.EnrollmentLost {
			t.Fatalf("observer phase = %s", observer.Phase)
		}
		var capture externalruntime.PublicCapture
		plane.must("GET", "/v1/captures/"+m.observer.capture, "", nil, nil, &capture)
		if capture.Status != string(externalruntime.CaptureAbandoned) {
			t.Fatalf("observer capture = %s", capture.Status)
		}
		for _, client := range []*syntheticClient{m.a, m.b} {
			m.capture(client, 0, 3, nil)
			m.closeCapture(client, 3, nil)
		}
		m.finish()
		result := m.reconcile()
		if result.Reconciliation.Outcome != evidencev1.OutcomeConsistent || result.Reconciliation.ComparedObservers != 2 {
			t.Fatalf("reconciliation = %+v", result.Reconciliation)
		}
		expectExcluded(t, result, m.observer.capture)
	})

	// ERM-503, forced failure: the native relay lives in the control-plane
	// process, so killing it loses every allocation. Restored sessions fail
	// instead of looking healthy while no datagram can be delivered.
	t.Run("relay process is killed mid-match", func(t *testing.T) {
		plane.t = t
		ended := plane.newMatch("ended-before-crash")
		ended.finish()
		m := plane.newMatch("crash")
		m.capture(m.a, 0, 1, nil)
		plane.kill()
		plane.start()
		m.expectPhase(externalruntime.SessionFailed)
		ended.expectPhase(externalruntime.SessionEnded)
		last := m.session().Transitions
		if reason := last[len(last)-1].Reason; reason != "relay-state-lost" {
			t.Fatalf("transition reason = %q", reason)
		}
		// Partial capture survives: the events are still readable and the
		// stream can still be accounted for.
		var page externalruntime.EventPage
		plane.must("GET", "/v1/captures/"+m.a.capture+"/events", "", nil, nil, &page)
		encoded, _ := json.Marshal(page)
		for _, value := range []string{"state-0", "state-1"} {
			if !strings.Contains(string(encoded), value) {
				t.Fatalf("%s did not survive the restart: %s", value, encoded)
			}
		}
		m.closeCapture(m.a, 1, nil)
		// The restarted relay admits new matches.
		plane.newMatch("after-restart").finish()
	})
}
