package relayfleet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bayleafwalker/bindery-core/internal/externalruntime"
	"github.com/bayleafwalker/bindery-core/internal/relay"
)

const (
	provider  = "bindery-native"
	testHash  = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	lossAfter = 10 * time.Second
	drainTime = 60 * time.Second
	round     = 4 * time.Second
)

// world is a real session service, a real fleet and real relays behind the
// real control handler. Only the network between them is simulated, so that it
// can lose a request, lose an answer after the relay acted, or be cut.
type world struct {
	t        *testing.T
	mu       sync.Mutex
	now      time.Time
	relays   map[string]*simRelay // by relay id
	specs    []Spec
	fleet    *Fleet
	service  *externalruntime.Service
	state    string
	identity string
	next     int
	fault    func(path string) netFault
	arrive   func(r *http.Request) error // before a call reaches its relay
}

type netFault int

const (
	delivered netFault = iota
	requestLost
	answerLost
)

type simRelay struct {
	spec    Spec
	config  relay.Config
	handler http.Handler
	service *relay.Relay
	down    bool
	cut     bool
}

func (w *world) clock() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now
}

func (w *world) advance(d time.Duration) {
	w.mu.Lock()
	w.now = w.now.Add(d)
	w.mu.Unlock()
}

func newWorld(t *testing.T, relays, places int) *world {
	t.Helper()
	w := &world{t: t, identity: "control-1", now: time.Now(), relays: map[string]*simRelay{}, state: filepath.Join(t.TempDir(), "state.json")}
	for i := 1; i <= relays; i++ {
		w.addRelay(fmt.Sprintf("relay-%d", i), places)
	}
	w.startControl()
	w.reconcile()
	return w
}

func (w *world) addRelay(id string, places int) {
	spec := Spec{RelayID: id, Region: "eu-north", Endpoint: fmt.Sprintf("127.0.0.1:%d", 41000+len(w.relays)), ControlURL: "https://" + id}
	w.relays[id] = &simRelay{spec: spec, config: relay.Config{MaxAllocations: places, PacketsPerSecond: 100, BytesPerSecond: 100_000}}
	w.boot(id)
	w.specs = append(w.specs, spec)
}

// boot starts a relay process: whatever it held before is gone.
func (w *world) boot(id string) {
	r := w.relays[id]
	r.service = relay.New(r.config)
	if err := r.service.Start(); err != nil {
		w.t.Fatal(err)
	}
	r.handler = NewHandler(r.spec.RelayID, r.service, r.config, w.clock)
	r.down = false
}

func (w *world) setDraining(id string) {
	for i := range w.specs {
		if w.specs[i].RelayID == id {
			w.specs[i].Draining = true
		}
	}
	w.fleet.SetRelays(slices.Clone(w.specs))
}

// startControl starts, or restarts, the control plane from its state file.
func (w *world) startControl() {
	w.t.Helper()
	w.fleet = New(Options{ProviderID: provider, Lease: 24 * time.Hour, CallTimeout: time.Second, PlaceWithin: 3 * time.Second, LossAfter: lossAfter, DrainWithin: drainTime, Clock: w.clock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		func(spec Spec) Control { return Dial(spec.ControlURL, w.identity, &http.Client{Transport: w}) })
	w.fleet.SetRelays(slices.Clone(w.specs))
	store, err := externalruntime.NewFileStateStore(w.state)
	if err != nil {
		w.t.Fatal(err)
	}
	fleet := w.fleet
	w.service, err = externalruntime.OpenPersistentService(func(intent externalruntime.PlacementIntent) (externalruntime.PublicPlacement, error) {
		w.mu.Lock()
		w.next++
		allocationID := fmt.Sprintf("0198c2c3-4d5e-7f60-8123-%012x", w.next)
		w.mu.Unlock()
		placed, err := fleet.Allocate(allocationID, relay.PlacementRequest{AllowedRegions: intent.AllowedRegions})
		if err != nil {
			return externalruntime.PublicPlacement{}, err
		}
		return externalruntime.PublicPlacement{Region: "eu-north", RelayProviderID: provider, RelayAllocationID: allocationID, RelayEndpoint: placed.Endpoint, PolicyVersion: placed.Decision.PolicyVersion,
			Allocator: externalruntime.ImplementationIdentity{Implementation: provider, Repository: "test", Revision: "test", ConfigDigest: placed.ConfigDigest}}, nil
	}, store)
	if err != nil {
		w.t.Fatal(err)
	}
	w.service.SetRelayAdmitter(func(a externalruntime.RelayAdmission) error {
		return fleet.Admit(a.RelayEndpoint, a.RelayAllocationID, a.ClientID, a.TransportKey)
	})
	w.service.SetRelayReleaser(func(_ context.Context, r externalruntime.RelayRelease) error {
		fleet.Release(r.RelayAllocationID)
		return nil
	})
}

// RoundTrip is the simulated network.
func (w *world) RoundTrip(r *http.Request) (*http.Response, error) {
	if w.arrive != nil {
		if err := w.arrive(r); err != nil {
			return nil, err
		}
	}
	target := w.relays[r.URL.Host]
	if target.down || target.cut {
		return nil, errors.New("no answer")
	}
	fault := delivered
	if w.fault != nil {
		fault = w.fault(r.URL.Path)
	}
	if fault == requestLost {
		return nil, errors.New("request lost")
	}
	recorder := httptest.NewRecorder()
	target.handler.ServeHTTP(recorder, r)
	if fault == answerLost {
		return nil, errors.New("answer lost")
	}
	return recorder.Result(), nil
}

func (w *world) reconcile() {
	w.t.Helper()
	if err := w.fleet.Reconcile(w.service); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) rounds(n int) {
	w.t.Helper()
	for i := 0; i < n; i++ {
		w.advance(round)
		w.reconcile()
	}
}

type match struct {
	id, allocation, endpoint, relayID, join string
	tokens                                  []string
	players                                 []externalruntime.EnrollmentCreateResponse
}

func (w *world) create(name string) (*match, error) {
	w.t.Helper()
	m := &match{}
	for _, seat := range []string{"a", "b"} {
		identity, err := w.service.CreateIdentity(externalruntime.CreateIdentityRequest{Handle: name + "-" + seat}, name+seat)
		if err != nil {
			w.t.Fatal(err)
		}
		m.tokens = append(m.tokens, identity.AccountToken)
	}
	created, err := w.service.CreateSession(m.tokens[0], name, externalruntime.CreateSessionRequest{
		Compatibility:     externalruntime.Compatibility{GameFamily: "synthetic", GameVersion: "1", GameHash: testHash, AdapterID: "synthetic", AdapterVersion: "1"},
		ParticipantPolicy: externalruntime.ParticipantPolicy{RequiredPlayers: 2, MaximumPlayers: 2},
		Placement:         externalruntime.PlacementIntent{AllowedRegions: []string{"eu-north"}},
	})
	if err != nil {
		return nil, err
	}
	placement := created.PublicSession.Placement
	m.id, m.allocation, m.endpoint, m.join = placement.SessionID, placement.RelayAllocationID, placement.RelayEndpoint, created.SessionJoinCredential
	for id, r := range w.relays {
		if r.spec.Endpoint == m.endpoint {
			m.relayID = id
		}
	}
	return m, nil
}

func (w *world) join(m *match) error {
	seat := len(m.players)
	response, err := w.service.Enroll(m.tokens[seat], m.join, m.id, fmt.Sprint("enroll", seat), externalruntime.EnrollmentRequest{
		ClientInstanceID: fmt.Sprint("seat", seat), ClientClass: externalruntime.ClientPlayer,
		Adapter: externalruntime.AdapterRef{ID: "synthetic", Version: "1"}, Compatibility: externalruntime.ClientHashes{GameHash: testHash},
	})
	if err == nil {
		m.players = append(m.players, response)
	}
	return err
}

func (w *world) report(m *match, seat int, kind string) error {
	player := m.players[seat]
	id := fmt.Sprint(kind, seat)
	_, err := w.service.Report(player.ClientLeaseToken, player.PublicEnrollment.ClientID, id, externalruntime.LifecycleReportRequest{ReportID: id, Kind: kind})
	return err
}

// running creates a match and takes it to running.
func (w *world) running(name string) *match {
	w.t.Helper()
	m, err := w.create(name)
	if err != nil {
		w.t.Fatal(err)
	}
	for range 2 {
		if err := w.join(m); err != nil {
			w.t.Fatal(err)
		}
	}
	for _, kind := range []string{"ready", "started"} {
		for seat := range 2 {
			if err := w.report(m, seat, kind); err != nil {
				w.t.Fatal(err)
			}
		}
	}
	return m
}

func (w *world) phase(m *match) (externalruntime.SessionPhase, string) {
	w.t.Helper()
	session, err := w.service.GetSession(m.id)
	if err != nil {
		w.t.Fatal(err)
	}
	return session.Phase, session.Transitions[len(session.Transitions)-1].Reason
}

func (w *world) expect(m *match, phase externalruntime.SessionPhase, reason string) {
	w.t.Helper()
	got, why := w.phase(m)
	if got != phase || (reason != "" && why != reason) {
		w.t.Fatalf("session is %s (%s), want %s (%s)", got, why, phase, reason)
	}
}

func (w *world) held(id string) []string {
	_, _, allocations := w.relays[id].service.Table()
	ids := make([]string, 0, len(allocations))
	for allocation := range allocations {
		ids = append(ids, allocation)
	}
	slices.Sort(ids)
	return ids
}

func TestSessionsSpreadAndTheFullFleetRefuses(t *testing.T) {
	w := newWorld(t, 3, 2)
	perRelay := map[string]int{}
	for i := range 6 {
		perRelay[w.running(fmt.Sprintf("match%d", i)).relayID]++
	}
	for id, count := range perRelay {
		if count != 2 {
			t.Fatalf("%s carries %d sessions, want 2: %v", id, count, perRelay)
		}
	}
	if _, err := w.create("overflow"); !errors.Is(err, relay.ErrNoRelayCapacity) {
		t.Fatalf("seventh session on six places = %v", err)
	}
	// Scaling out: the new relay takes what the others could not.
	w.addRelay("relay-new", 2)
	w.fleet.SetRelays(slices.Clone(w.specs))
	w.reconcile()
	if m := w.running("scaled"); m.relayID != "relay-new" {
		t.Fatalf("placed on %s", m.relayID)
	}
}

// Two control planes that each believe one place is free is the worst case for
// the last place: only the relay can settle it.
func TestTwoControlPlanesCannotBothTakeTheLastPlace(t *testing.T) {
	w := newWorld(t, 2, 1)
	// The same identity: both are, or were, the control plane of one state.
	other := New(w.fleet.options, w.fleet.dial)
	other.SetRelays(slices.Clone(w.specs))
	if err := other.Reconcile(noSessions{}); err != nil {
		t.Fatal(err)
	}
	request := relay.PlacementRequest{AllowedRegions: []string{"eu-north"}}
	var group sync.WaitGroup
	results := make([]error, 8)
	for i := range results {
		group.Add(1)
		go func() {
			defer group.Done()
			_, results[i] = []*Fleet{w.fleet, other}[i%2].Allocate(fmt.Sprintf("0198c2c3-4d5e-7f60-8123-%012x", 100+i), request)
		}()
	}
	group.Wait()
	placed := 0
	for _, err := range results {
		if err == nil {
			placed++
		} else if !errors.Is(err, relay.ErrNoRelayCapacity) {
			t.Fatal(err)
		}
	}
	if placed != 2 || len(w.held("relay-1")) != 1 || len(w.held("relay-2")) != 1 {
		t.Fatalf("%d placed on two places; tables %v %v", placed, w.held("relay-1"), w.held("relay-2"))
	}
}

// A control plane with a state of its own, pointed at relays in use, knows none
// of the sessions on them. It must not tidy them away.
func TestAnotherControlPlaneCannotCloseSessionsItDoesNotKnow(t *testing.T) {
	w := newWorld(t, 2, 1)
	m := w.running("mine")
	stranger := New(w.fleet.options, func(spec Spec) Control {
		return Dial(spec.ControlURL, "control-2", &http.Client{Transport: w})
	})
	stranger.SetRelays(slices.Clone(w.specs))
	for range 4 {
		w.advance(round)
		if err := stranger.Reconcile(noSessions{}); err != nil {
			t.Fatal(err)
		}
	}
	if got := w.held(m.relayID); !slices.Equal(got, []string{m.allocation}) {
		t.Fatalf("relay holds %v", got)
	}
	// The relay nobody uses is free to either, and then belongs to that one.
	request := relay.PlacementRequest{AllowedRegions: []string{"eu-north"}}
	placed, err := stranger.Allocate("0198c2c3-4d5e-7f60-8123-000000000099", request)
	if err != nil || placed.Endpoint == m.endpoint {
		t.Fatalf("placed at %q, err = %v", placed.Endpoint, err)
	}
	w.rounds(4)
	w.expect(m, externalruntime.SessionRunning, "")
	if len(w.held(placed.Decision.RelayID)) != 1 {
		t.Fatal("the first control plane closed the second's allocation")
	}
}

// A placement whose session was never recorded has nothing durable naming it.
// The comparison of tables with claims still finds it after a restart.
func TestAnAbandonedPlacementIsClosedAfterARestart(t *testing.T) {
	w := newWorld(t, 1, 1)
	if _, err := w.fleet.Allocate("0198c2c3-4d5e-7f60-8123-000000000099", relay.PlacementRequest{AllowedRegions: []string{"eu-north"}}); err != nil {
		t.Fatal(err)
	}
	w.startControl()
	w.reconcile()
	if got := w.held("relay-1"); len(got) != 0 {
		t.Fatalf("relay still holds %v", got)
	}
}

type noSessions struct{}

func (noSessions) RelayHolds(string) []externalruntime.RelayHold { return nil }
func (noSessions) FailSessionsOnAllocations(map[string]string) ([]string, error) {
	return nil, nil
}

func TestARelayThatDiesFailsOnlyItsOwnSessions(t *testing.T) {
	w := newWorld(t, 2, 4)
	first, second := w.running("first"), w.running("second")
	if first.relayID == second.relayID {
		t.Fatal("both sessions are on one relay")
	}
	w.relays[first.relayID].down = true
	w.rounds(2)
	w.expect(first, externalruntime.SessionRunning, "") // silence is not loss yet
	if m := w.running("meanwhile"); m.relayID != second.relayID {
		t.Fatal("a silent relay was given a new session")
	}
	w.rounds(2)
	w.expect(first, externalruntime.SessionFailed, ReasonRelayLost)
	w.expect(second, externalruntime.SessionRunning, "")

	// It comes back empty and takes new sessions.
	w.boot(first.relayID)
	w.rounds(1)
	if m := w.running("return"); m.relayID != first.relayID {
		t.Fatalf("placed on %s, want the returned relay with more room", m.relayID)
	}
}

// A relay that restarts between two polls never looks silent. Its sessions are
// lost all the same, including one whose second player joined after it.
func TestARelayThatRestartsUnseenIsNoticed(t *testing.T) {
	w := newWorld(t, 1, 4)
	running := w.running("running")
	half, err := w.create("half")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.join(half); err != nil {
		t.Fatal(err)
	}
	empty, err := w.create("empty")
	if err != nil {
		t.Fatal(err)
	}
	w.boot("relay-1")
	if err := w.join(half); err != nil {
		t.Fatal(err)
	}
	w.reconcile()
	w.expect(running, externalruntime.SessionFailed, ReasonStateLost)
	w.expect(half, externalruntime.SessionFailed, ReasonStateLost)
	w.expect(empty, externalruntime.SessionCreated, "")
	for range 2 {
		if err := w.join(empty); err != nil {
			t.Fatalf("a session nobody had joined cannot use the restarted relay: %v", err)
		}
	}
	w.rounds(1)
	w.expect(empty, externalruntime.SessionAdmitting, "")
	if got := w.held("relay-1"); !slices.Equal(got, []string{empty.allocation}) {
		t.Fatalf("relay holds %v", got)
	}
}

func TestAPartitionShorterThanTheLossTimeIsSurvived(t *testing.T) {
	w := newWorld(t, 1, 4)
	m := w.running("survivor")
	w.relays["relay-1"].cut = true
	w.rounds(2)
	w.relays["relay-1"].cut = false
	w.rounds(3)
	w.expect(m, externalruntime.SessionRunning, "")
}

// After a longer one the relay still carries a match that is on record as
// failed. The record is not taken back; the relay is told to stop.
func TestARelayThatReturnsFromALongPartitionIsCleared(t *testing.T) {
	w := newWorld(t, 1, 4)
	m := w.running("parted")
	w.relays["relay-1"].cut = true
	w.rounds(4)
	w.expect(m, externalruntime.SessionFailed, ReasonRelayLost)
	if len(w.held("relay-1")) != 1 {
		t.Fatal("the relay should not know yet")
	}
	w.relays["relay-1"].cut = false
	w.rounds(1)
	if got := w.held("relay-1"); len(got) != 0 {
		t.Fatalf("relay still holds %v", got)
	}
	w.expect(m, externalruntime.SessionFailed, ReasonRelayLost)
}

// The control plane was not running, or not scheduled, for a long time. That
// is its own silence, not the relay's.
func TestAPausedControlPlaneDoesNotBlameTheRelay(t *testing.T) {
	w := newWorld(t, 1, 4)
	m := w.running("paused")
	w.advance(time.Hour)
	w.relays["relay-1"].cut = true
	w.reconcile()
	w.relays["relay-1"].cut = false
	w.reconcile()
	w.expect(m, externalruntime.SessionRunning, "")
}

func TestDrainingMovesNewSessionsAndLetsOldOnesFinish(t *testing.T) {
	w := newWorld(t, 2, 4)
	first := w.running("first")
	waiting, err := w.create("waiting")
	if err != nil {
		t.Fatal(err)
	}
	drained := waiting.relayID
	if err := w.join(waiting); err != nil {
		t.Fatal(err)
	}
	w.setDraining(drained)
	for i := range 3 { // from the moment of the order, not of the next poll
		if m := w.running(fmt.Sprintf("later%d", i)); m.relayID == drained {
			t.Fatal("a draining relay was given a new session")
		}
	}
	w.rounds(2)
	if state := w.relays[drained].service.State(); state != relay.Draining {
		t.Fatalf("relay is %s", state)
	}
	if err := w.join(waiting); err != nil {
		t.Fatalf("second player of a session placed before the drain: %v", err)
	}
	w.rounds(1)
	w.expect(waiting, externalruntime.SessionAdmitting, "")
	if err := w.report(waiting, 0, "failed"); err != nil {
		t.Fatal(err)
	}
	w.reconcile()
	if state := w.relays[drained].service.State(); state != relay.Empty {
		t.Fatalf("relay is %s after its last session, want Empty", state)
	}
	w.expect(first, externalruntime.SessionRunning, "")
}

func TestADrainThatNeverEmptiesEndsAtTheDeadline(t *testing.T) {
	w := newWorld(t, 1, 4)
	m := w.running("endless")
	w.setDraining("relay-1")
	w.reconcile()
	for elapsed := time.Duration(0); elapsed+round < drainTime; elapsed += round {
		if elapsed == 5*round {
			w.startControl() // a restart must not start the clock again
		}
		w.rounds(1)
		w.expect(m, externalruntime.SessionRunning, "")
	}
	w.rounds(1)
	w.expect(m, externalruntime.SessionFailed, ReasonDrainDeadline)
}

func TestAControlPlaneRestartKeepsRunningSessions(t *testing.T) {
	w := newWorld(t, 2, 2)
	running := w.running("running")
	ended := w.running("ended")
	// The control plane stops after recording the end and before the relay is
	// told: no reconciliation happens in between.
	if err := w.report(ended, 0, "failed"); err != nil {
		t.Fatal(err)
	}
	if len(w.held(ended.relayID)) != 1 {
		t.Fatal("the relay should not know yet")
	}
	w.startControl()
	w.reconcile()
	w.expect(running, externalruntime.SessionRunning, "")
	if got := w.held(ended.relayID); len(got) != 0 {
		t.Fatalf("an ended session still holds %v", got)
	}
	if got := w.held(running.relayID); !slices.Equal(got, []string{running.allocation}) {
		t.Fatalf("running session's relay holds %v", got)
	}
	w.running("after")
}

func TestALostAnswerDoesNotLeakAPlace(t *testing.T) {
	w := newWorld(t, 2, 1)
	lose := true
	w.fault = func(path string) netFault {
		if lose && strings.Contains(path, "/allocations/") {
			lose = false
			return answerLost
		}
		return delivered
	}
	m, err := w.create("retried") // the first relay reserved, the answer was lost
	if err != nil {
		t.Fatal(err)
	}
	other := map[string]string{"relay-1": "relay-2", "relay-2": "relay-1"}[m.relayID]
	if len(w.held(other)) != 1 {
		t.Fatal("the fault did not happen as intended")
	}
	w.rounds(1)
	if got := w.held(other); len(got) != 0 {
		t.Fatalf("nobody's reservation still holds %v", got)
	}
	if got := w.held(m.relayID); len(got) != 1 {
		t.Fatalf("the session's own reservation: %v", got)
	}
}

func TestARelayTakenOffTheListIsDrainedThenForgotten(t *testing.T) {
	w := newWorld(t, 2, 4)
	m := w.running("staying")
	w.specs = slices.DeleteFunc(w.specs, func(s Spec) bool { return s.RelayID == m.relayID })
	w.fleet.SetRelays(slices.Clone(w.specs))
	w.rounds(3)
	w.expect(m, externalruntime.SessionRunning, "")
	if err := w.report(m, 0, "failed"); err != nil {
		t.Fatal(err)
	}
	w.rounds(2)
	if state := w.relays[m.relayID].service.State(); state != relay.Empty {
		t.Fatalf("relay is %s", state)
	}
	if len(w.fleet.members) != 1 {
		t.Fatalf("fleet still knows %d relays", len(w.fleet.members))
	}

	// Off the list and restarted: nobody can ask that relay anything, so its
	// session ends the way it would if the relay had gone silent.
	stranded := w.running("stranded")
	w.addRelay("relay-other", 4)
	w.specs = slices.DeleteFunc(w.specs, func(s Spec) bool { return s.RelayID == stranded.relayID })
	w.startControl()
	w.rounds(1)
	w.expect(stranded, externalruntime.SessionRunning, "")
	w.rounds(3)
	w.expect(stranded, externalruntime.SessionFailed, ReasonRelayLost)
}

func TestAControlAddressThatAnswersAsAnotherRelayIsNotUsed(t *testing.T) {
	w := newWorld(t, 2, 4)
	w.relays["relay-1"].handler = w.relays["relay-2"].handler // miswired
	w.rounds(1)
	for i := range 3 {
		if m := w.running(fmt.Sprintf("match%d", i)); m.endpoint == w.specs[0].Endpoint {
			t.Fatal("placed on a relay that is not who the list says")
		}
	}
}

// between runs something at a chosen point of a reconciliation: just after the
// claims are first read, or just before they are read again.
type between struct {
	*externalruntime.Service
	calls       int
	afterFirst  func()
	beforeAgain func()
}

func (b *between) RelayHolds(provider string) []externalruntime.RelayHold {
	b.calls++
	if b.calls == 2 {
		b.beforeAgain()
	}
	holds := b.Service.RelayHolds(provider)
	if b.calls == 1 {
		b.afterFirst()
	}
	return holds
}

// A match can begin at any point of a reconciliation: with the relay's table
// already showing it and the claims read before not, or the other way round.
func TestAMatchThatBeginsDuringReconciliationIsKept(t *testing.T) {
	w := newWorld(t, 1, 8)
	var early, late *match
	sessions := &between{Service: w.service,
		afterFirst:  func() { early = w.running("early") },
		beforeAgain: func() { late = w.running("late") },
	}
	if err := w.fleet.Reconcile(sessions); err != nil {
		t.Fatal(err)
	}
	if got := w.held("relay-1"); len(got) != 2 {
		t.Fatalf("relay holds %v", got)
	}
	w.rounds(2)
	w.expect(early, externalruntime.SessionRunning, "")
	w.expect(late, externalruntime.SessionRunning, "")
}

// One relay never finishes its round. Another one's death is noticed in the
// usual time, and its place is not missed by new sessions.
func TestASlowRelayDelaysOnlyItself(t *testing.T) {
	w := newWorld(t, 3, 4)
	first, second := w.running("first"), w.running("second")
	stuck, leave := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.arrive = func(r *http.Request) error {
		if r.URL.Host == first.relayID {
			once.Do(func() { close(stuck) })
			<-leave
		}
		return nil
	}
	wait := w.fleet.StartRound(w.service)
	<-stuck
	for busy := 3; busy > 1; runtime.Gosched() { // the others finish this round
		busy = 0
		w.fleet.mu.Lock()
		for _, m := range w.fleet.members {
			if m.busy {
				busy++
			}
		}
		w.fleet.mu.Unlock()
	}
	w.relays[second.relayID].down = true
	for range 4 {
		w.advance(round)
		w.reconcile() // the stuck relay is left out of these
	}
	w.expect(second, externalruntime.SessionFailed, ReasonRelayLost)
	w.expect(first, externalruntime.SessionRunning, "")
	close(leave)
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	w.rounds(1)
	w.expect(first, externalruntime.SessionRunning, "")
}

// However much a relay says it holds, one round makes one bounded close.
func TestUnclaimedAllocationsAreClosedInBoundedCalls(t *testing.T) {
	w := newWorld(t, 1, MaxAllocations)
	control := w.fleet.dial(w.specs[0])
	for i := range 2*maxCloses + 1 {
		if err := control.Reserve(context.Background(), fmt.Sprintf("0198c2c3-4d5e-7f60-8124-%012x", i), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	w.arrive = func(*http.Request) error { calls++; return nil }
	for _, left := range []int{maxCloses + 1, 1, 0} {
		calls = 0
		w.reconcile()
		if got := len(w.held("relay-1")); got != left || calls != 2 {
			t.Fatalf("%d allocations left after %d calls, want %d after 2", got, calls, left)
		}
	}
}

// Ten relays with the most room do not answer. The session still goes to the
// one that does, within the limit, and nobody else waits for the service.
func TestSilentRelaysDoNotHoldCreationOrTheService(t *testing.T) {
	w := newWorld(t, 11, 8)
	m := w.running("playing")
	last := m.relayID
	w.running("elsewhere") // so that the live one is not the emptiest
	var silent sync.Mutex
	asked := 0
	w.arrive = func(r *http.Request) error {
		if r.URL.Host == last {
			return nil
		}
		silent.Lock()
		if asked++; asked == 1 {
			free := make(chan error, 1)
			go func() { _, err := w.service.GetSession(m.id); free <- err }()
			select {
			case <-free:
			case <-r.Context().Done():
				t.Error("the service is locked while a relay is asked")
			}
		}
		silent.Unlock()
		<-r.Context().Done()
		return r.Context().Err()
	}
	started := time.Now()
	created, err := w.create("new")
	if err != nil || created.relayID != last {
		t.Fatalf("created = %+v, err = %v", created, err)
	}
	if took := time.Since(started); took > w.fleet.options.PlaceWithin {
		t.Fatalf("creation took %s", took)
	}
	silent.Lock()
	defer silent.Unlock()
	if asked != 10 { // one reservation, then the other nine at once
		t.Fatalf("%d calls to silent relays", asked)
	}
}

// Every relay answers a question and none takes the session.
func TestCreationHasOneTimeLimit(t *testing.T) {
	w := newWorld(t, 4, 8)
	w.fleet.options.CallTimeout, w.fleet.options.PlaceWithin = 100*time.Millisecond, 150*time.Millisecond
	reserves := 0
	w.arrive = func(r *http.Request) error {
		if r.Method == http.MethodPut {
			reserves++
			<-r.Context().Done()
		}
		return r.Context().Err()
	}
	if _, err := w.create("new"); err == nil || reserves != 2 {
		t.Fatalf("err = %v after %d attempts, want a failure after the 2 that fit", err, reserves)
	}
}

// A place reserved for a session that is not recorded yet belongs to somebody,
// but not for ever.
func TestAPlaceIsHeldWhileItsSessionIsBeingCreated(t *testing.T) {
	w := newWorld(t, 1, 4)
	if _, err := w.fleet.Allocate("0198c2c3-4d5e-7f60-8123-000000000099", relay.PlacementRequest{AllowedRegions: []string{"eu-north"}}); err != nil {
		t.Fatal(err)
	}
	w.rounds(2)
	if len(w.held("relay-1")) != 1 {
		t.Fatal("the place of a session being created was closed")
	}
	w.advance(placingFor)
	w.reconcile()
	if len(w.held("relay-1")) != 0 {
		t.Fatal("a place nobody came for is still held")
	}
}

// A wrong endpoint in the list is corrected without draining the relay and
// without ending what was placed there before.
func TestAnEndpointCanBeCorrected(t *testing.T) {
	w := newWorld(t, 1, 4)
	before := w.running("before")
	half, err := w.create("half")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.join(half); err != nil {
		t.Fatal(err)
	}
	w.specs[0].Endpoint = "127.0.0.1:41999"
	w.fleet.SetRelays(slices.Clone(w.specs))
	w.rounds(4)
	if state := w.relays["relay-1"].service.State(); state != relay.Accepting {
		t.Fatalf("relay is %s", state)
	}
	w.expect(before, externalruntime.SessionRunning, "")
	if err := w.join(half); err != nil {
		t.Fatalf("second player of a session at the former endpoint: %v", err)
	}
	if after := w.running("after"); after.endpoint != w.specs[0].Endpoint {
		t.Fatalf("placed at %s", after.endpoint)
	}
}

// Many clients at once while reconciliation runs without pause. Nothing is
// broken here, so nothing may fail: any failed session is a race between
// reading the tables and reading the claims.
func TestReconciliationNeverFailsAHealthySession(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 3, 1000)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				if err := w.fleet.Reconcile(w.service); err != nil {
					t.Error(err)
				}
			}
		}
	}()
	var group sync.WaitGroup
	for worker := range 6 {
		group.Add(1)
		go func() {
			defer group.Done()
			for i := range 8 {
				m := w.running(fmt.Sprintf("w%dm%d", worker, i))
				w.expect(m, externalruntime.SessionRunning, "")
				for seat := range 2 {
					if err := w.report(m, seat, "exited"); err != nil {
						t.Error(err)
					}
				}
				w.expect(m, externalruntime.SessionEnded, "")
			}
		}()
	}
	group.Wait()
	close(stop)
	<-stopped
	w.reconcile()
	for id := range w.relays {
		if got := w.held(id); len(got) != 0 {
			t.Fatalf("%s still holds %v", id, got)
		}
	}
}

// Random operations and faults. A session may be failed for a relay reason only
// if something happened to its relay; places are never overcommitted; a relay
// ordered to drain gains nothing; and once the faults stop, relays and sessions
// agree exactly and every drain has ended.
func TestFleetPropertiesUnderFaults(t *testing.T) {
	var lock sync.Mutex
	seen := map[string]int{} // failure reasons, by number of runs that reached them
	t.Run("seeds", func(t *testing.T) {
		for seed := int64(1); seed <= 32; seed++ {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				reached := runFaults(t, seed)
				lock.Lock()
				defer lock.Unlock()
				for reason := range reached {
					seen[reason]++
				}
			})
		}
	})
	for _, reason := range []string{ReasonRelayLost, ReasonStateLost, ReasonDrainDeadline} {
		if seen[reason] == 0 {
			t.Errorf("no run reached %s: %v", reason, seen)
		}
	}
	t.Log(seen)
}

func runFaults(t *testing.T, seed int64) map[string]bool {
	seen := map[string]bool{}
	const places = 3
	w := newWorld(t, 3, places)
	random := rand.New(rand.NewSource(seed))
	var matches []*match
	disturbed := map[string]bool{} // relay ids something happened to since the last calm
	excused := map[string]bool{}   // sessions on a disturbed relay
	draining := map[string]map[string]bool{}
	faulty := false
	w.fault = func(string) netFault {
		if !faulty {
			return delivered
		}
		return []netFault{delivered, delivered, requestLost, answerLost}[random.Intn(4)]
	}
	excuse := func(id string) {
		for _, m := range matches {
			if m.relayID == id {
				excused[m.id] = true
			}
		}
		disturbed[id] = true
	}
	check := func(step int) {
		t.Helper()
		for id := range w.relays {
			held := w.held(id)
			if len(held) > places {
				t.Fatalf("seed %d step %d: %s holds %d of %d", seed, step, id, len(held), places)
			}
			if allowed, ok := draining[id]; ok {
				for _, allocation := range held {
					if !allowed[allocation] {
						t.Fatalf("seed %d step %d: draining %s gained %s", seed, step, id, allocation)
					}
				}
			}
		}
		for _, m := range matches {
			phase, reason := w.phase(m)
			if phase == externalruntime.SessionFailed {
				seen[reason] = true
				if strings.HasPrefix(reason, "relay-") && !excused[m.id] {
					t.Fatalf("seed %d step %d: session on healthy %s failed: %s", seed, step, m.relayID, reason)
				}
			}
		}
	}
	// The network's faults use the same random source, so polling must not
	// be concurrent here; one relay call at a time is enough for this test.
	var one sync.Mutex
	inner := w.fault
	w.fault = func(path string) netFault { one.Lock(); defer one.Unlock(); return inner(path) }
	for step := range 80 {
		ids := []string{"relay-1", "relay-2", "relay-3"}
		id := ids[random.Intn(3)]
		switch op := random.Intn(20); {
		case op < 5:
			if m, err := w.create(fmt.Sprintf("s%d", step)); err == nil {
				matches = append(matches, m)
				if disturbed[m.relayID] {
					excused[m.id] = true
				}
			}
		case op < 9 && len(matches) > 0:
			if m := matches[random.Intn(len(matches))]; len(m.players) < 2 {
				_ = w.join(m)
			} else {
				_ = w.report(m, random.Intn(2), []string{"ready", "started", "ready", "started", "exited", "failed"}[random.Intn(6)])
			}
		case op < 14:
			w.rounds(1)
		case op == 14:
			w.relays[id].down = true
			excuse(id)
		case op == 15:
			w.boot(id)
			excuse(id)
			delete(draining, id) // a new process; it is drained again when polled
		case op == 16:
			w.relays[id].cut = !w.relays[id].cut
			excuse(id)
		case op == 17:
			if faulty = !faulty; faulty {
				for _, other := range ids { // three lost polls in a row are a loss
					excuse(other)
				}
			}
		case op == 18 && random.Intn(3) == 0:
			allowed := map[string]bool{}
			for _, allocation := range w.held(id) {
				allowed[allocation] = true
			}
			for _, m := range matches { // spared sessions may still be joined
				if m.relayID == id {
					allowed[m.allocation] = true
				}
			}
			w.setDraining(id)
			excuse(id)
			draining[id] = allowed
		case op == 19:
			w.startControl()
		}
		check(step)
	}

	faulty = false
	for id, r := range w.relays {
		r.cut = false
		if r.down {
			w.boot(id)
		}
	}
	w.rounds(int(drainTime/round) + 4)
	check(-1)
	live := map[string]*match{}
	for _, m := range matches {
		if phase, _ := w.phase(m); phase == externalruntime.SessionCreated || phase == externalruntime.SessionAdmitting || phase == externalruntime.SessionReady || phase == externalruntime.SessionRunning {
			live[m.allocation] = m
		}
	}
	for id, r := range w.relays {
		state, _, allocations := r.service.Table()
		for allocation := range allocations {
			if m := live[allocation]; m == nil || m.relayID != id {
				t.Fatalf("seed %d: %s holds %s for no live session", seed, id, allocation)
			}
		}
		for _, m := range live {
			if m.relayID != id || len(m.players) == 0 {
				continue
			}
			for _, player := range m.players {
				if phase, err := w.service.GetEnrollment(player.PublicEnrollment.ClientID); err != nil || phase.Phase == externalruntime.EnrollmentDeparted {
					continue
				}
				if !slices.Contains(allocations[m.allocation], player.PublicEnrollment.ClientID) {
					t.Fatalf("seed %d: live session's player is unknown to %s", seed, id)
				}
			}
		}
		if index := slices.IndexFunc(w.specs, func(s Spec) bool { return s.RelayID == id }); w.specs[index].Draining && state != relay.Empty && state != relay.Failed {
			t.Fatalf("seed %d: drain of %s never ended: %s with %v", seed, id, state, allocations)
		}
	}
	return seen
}

func TestParseSpecsRefusesAListThatCouldMisplaceASession(t *testing.T) {
	relayJSON := func(id, endpoint, control string) string {
		return fmt.Sprintf(`{"relay_id":%q,"region":"eu-north","endpoint":%q,"control_url":%q}`, id, endpoint, control)
	}
	good := relayJSON("a", "198.51.100.1:40000", "https://relay-a:9443")
	if specs, err := ParseSpecs([]byte(`{"relays":[` + good + `]}`)); err != nil || len(specs) != 1 {
		t.Fatalf("specs = %v, err = %v", specs, err)
	}
	for name, list := range map[string]string{
		"empty":                ``,
		"same id":              good + "," + relayJSON("a", "198.51.100.2:40000", "https://relay-b:9443"),
		"same endpoint":        good + "," + relayJSON("b", "198.51.100.1:40000", "https://relay-b:9443"),
		"plain http":           relayJSON("a", "198.51.100.1:40000", "http://relay-a:9443"),
		"endpoint has no port": relayJSON("a", "198.51.100.1", "https://relay-a:9443"),
		"unknown field":        `{"relay_id":"a","region":"r","endpoint":"h:1","control_url":"https://a","drain":true}`,
	} {
		if _, err := ParseSpecs([]byte(`{"relays":[` + list + `]}`)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
