package relay

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/bayleafwalker/bindery-core/pkg/relayv1"
)

func allocationNumber(n int) string { return fmt.Sprintf("0198c2c3-4d5e-7f60-8123-%012x", n) }

func startedRelay(t *testing.T, config Config) *Relay {
	t.Helper()
	relay := New(config)
	if err := relay.Start(); err != nil {
		t.Fatal(err)
	}
	return relay
}

func TestTheLastPlaceIsGivenOnce(t *testing.T) {
	now := time.Now()
	relay := startedRelay(t, Config{MaxAllocations: 3})
	results := make([]error, 50)
	var group sync.WaitGroup
	for i := range results {
		group.Add(1)
		go func() {
			defer group.Done()
			results[i] = relay.Reserve(allocationNumber(i), now.Add(time.Hour))
		}()
	}
	group.Wait()
	given := 0
	for i, err := range results {
		if err == nil {
			given++
			if again := relay.Reserve(allocationNumber(i), now.Add(time.Hour)); again != nil {
				t.Fatalf("repeating a reservation that holds a place = %v", again)
			}
		} else if !errors.Is(err, ErrAtCapacity) {
			t.Fatal(err)
		}
	}
	if given != 3 {
		t.Fatalf("%d of 3 places given", given)
	}
	key := bytes.Repeat([]byte{1}, relayv1.TransportKeyBytes)
	if err := relay.AdmitClient(allocationNumber(99), relaySender, key, now.Add(time.Hour)); !errors.Is(err, ErrAtCapacity) {
		t.Fatalf("admission around the reservation = %v", err)
	}
}

func TestADrainCompletesTheSessionsItAlreadyHas(t *testing.T) {
	now := time.Now()
	key := bytes.Repeat([]byte{1}, relayv1.TransportKeyBytes)
	relay := startedRelay(t, Config{})
	if err := relay.Reserve(allocationNumber(1), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := relay.DrainBy(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := relay.AdmitClient(allocationNumber(1), relaySender, key, now.Add(time.Hour)); err != nil {
		t.Fatalf("player joining a session placed before the drain = %v", err)
	}
	if err := relay.Reserve(allocationNumber(2), now.Add(time.Hour)); !errors.Is(err, ErrNotAccepting) {
		t.Fatalf("new session during drain = %v", err)
	}
	if err := relay.AdmitClient(allocationNumber(2), relaySender, key, now.Add(time.Hour)); !errors.Is(err, ErrNotAccepting) {
		t.Fatalf("new allocation by admission during drain = %v", err)
	}
	if err := relay.CloseAllocation(allocationNumber(1), now); err != nil {
		t.Fatal(err)
	}
	if relay.State() != Empty {
		t.Fatalf("state = %s", relay.State())
	}
	relay.Tick(now.Add(time.Hour))
	if relay.State() != Empty {
		t.Fatalf("an empty relay became %s at the old deadline", relay.State())
	}
}

func TestADrainThatNeverEmptiesEndsAtItsFirstDeadline(t *testing.T) {
	now := time.Now()
	relay := startedRelay(t, Config{})
	if err := relay.Reserve(allocationNumber(1), now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for elapsed := time.Duration(0); elapsed < 10*time.Minute; elapsed += time.Minute {
		// A control part repeating its order each round, always "from now".
		if err := relay.DrainBy(now.Add(elapsed + 10*time.Minute)); err != nil {
			t.Fatal(err)
		}
		relay.Tick(now.Add(elapsed))
		if relay.State() != Draining {
			t.Fatalf("after %s: %s", elapsed, relay.State())
		}
	}
	relay.Tick(now.Add(10 * time.Minute))
	if relay.State() != Failed || relay.FailureReason() != DrainDeadlineExceeded {
		t.Fatalf("state = %s (%s)", relay.State(), relay.FailureReason())
	}
}

func TestAnExpiredLeaseGivesItsPlaceBack(t *testing.T) {
	now := time.Now()
	relay := startedRelay(t, Config{MaxAllocations: 1})
	if err := relay.Reserve(allocationNumber(1), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	relay.Tick(now.Add(2 * time.Minute))
	if err := relay.Reserve(allocationNumber(2), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := relay.DrainBy(now.Add(3 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	relay.Tick(now.Add(2 * time.Hour))
	if relay.State() != Empty {
		t.Fatalf("state = %s, want Empty once the last lease ended", relay.State())
	}
}

func TestClientsAreBoundedOverAllAllocations(t *testing.T) {
	r := startedRelay(t, Config{MaxClients: 2})
	lease, key := time.Now().Add(time.Hour), make([]byte, 32)
	for n := range 2 {
		if err := r.AdmitClient(allocationNumber(n), allocationNumber(10+n), key, lease); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.AdmitClient(allocationNumber(0), allocationNumber(12), key, lease); !errors.Is(err, ErrAtCapacity) {
		t.Fatalf("third client: %v", err)
	}
	if err := r.AdmitClient(allocationNumber(0), allocationNumber(10), key, lease); err != nil {
		t.Fatalf("a client that enrolls again: %v", err)
	}
}
