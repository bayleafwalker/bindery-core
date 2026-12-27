package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestChoosePlacementUsesHardRegionLatencyAndStableCapacityTieBreaks(t *testing.T) {
	request := PlacementRequest{AllowedRegions: []string{"eu-north"}, ParticipantIDs: []string{"player-a", "player-b"}, LatencyP95MS: 100}
	candidates := []Candidate{
		{ProviderID: "cncnet.baseline", RelayID: "relay-2", Region: "eu-west", State: Accepting, RemainingPacketRate: 999, ParticipantRTTMS: map[string]int{"player-a": 1, "player-b": 1}},
		{ProviderID: "native", RelayID: "relay-b", Region: "eu-north", State: Accepting, RemainingPacketRate: 900, RemainingEgressBytesPS: 10_000, ParticipantRTTMS: map[string]int{"player-a": 30, "player-b": 50}},
		{ProviderID: "native", RelayID: "relay-a", Region: "eu-north", State: Accepting, RemainingPacketRate: 900, RemainingEgressBytesPS: 10_000, ParticipantRTTMS: map[string]int{"player-a": 30, "player-b": 50}},
		{ProviderID: "native", RelayID: "relay-c", Region: "eu-north", State: Draining, RemainingPacketRate: 10_000, ParticipantRTTMS: map[string]int{"player-a": 2, "player-b": 2}},
	}
	decision, err := ChoosePlacement(request, candidates)
	if err != nil {
		t.Fatal(err)
	}
	if decision.RelayID != "relay-a" {
		t.Fatalf("relay = %s, want stable relay-a tie-break", decision.RelayID)
	}
	if decision.MaximumParticipantRTTMS != 50 || decision.P95ParticipantRTTMS != 50 {
		t.Fatalf("latency decision = %+v", decision)
	}
	if decision.PolicyVersion != PlacementPolicyVersion {
		t.Fatalf("policy = %s", decision.PolicyVersion)
	}
	if len(decision.Inputs) != len(candidates) || decision.Inputs[0].ParticipantRTTMS["player-a"] != 1 {
		t.Fatal("decision did not retain non-secret candidate inputs")
	}
}

func TestChoosePlacementRejectsMissingOrOverLimitProbe(t *testing.T) {
	_, err := ChoosePlacement(PlacementRequest{AllowedRegions: []string{"eu-north"}, ParticipantIDs: []string{"player-a"}, LatencyP95MS: 10}, []Candidate{{ProviderID: "native", RelayID: "relay-a", Region: "eu-north", State: Accepting, RemainingPacketRate: 1, ParticipantRTTMS: map[string]int{"player-a": 11}}})
	if !errors.Is(err, ErrNoRelayCapacity) {
		t.Fatalf("error = %v", err)
	}
}

// ERM-502 with simulated latency: the probes are invented numbers, not
// measurements. The decision alone, as written to JSON, is enough to replay it.
func TestChoosePlacementReplaysFromRecordedInputsAcrossSimulatedRegions(t *testing.T) {
	request := PlacementRequest{AllowedRegions: []string{"eu-north", "eu-west"}, ParticipantIDs: []string{"player-a", "player-b"}, LatencyP95MS: 90}
	candidate := func(relayID, region string, state State, a, b, packets int) Candidate {
		return Candidate{ProviderID: "bindery-native", RelayID: relayID, Region: region, State: state, RemainingPacketRate: packets,
			ParticipantRTTMS: map[string]int{"player-a": a, "player-b": b}}
	}
	candidates := []Candidate{
		candidate("north-1", "eu-north", Accepting, 20, 80, 500),
		candidate("west-1", "eu-west", Accepting, 45, 50, 100),
		candidate("west-2", "eu-west", Accepting, 45, 50, 900),
		candidate("us-1", "us-east", Accepting, 1, 1, 900),
		candidate("north-2", "eu-north", Draining, 1, 1, 900),
	}
	decision, err := ChoosePlacement(request, candidates)
	if err != nil {
		t.Fatal(err)
	}
	if decision.RelayID != "west-2" {
		t.Fatalf("relay = %s, want west-2: lowest maximum RTT, then headroom", decision.RelayID)
	}

	encoded, err := json.Marshal(decision)
	if err != nil {
		t.Fatal(err)
	}
	var recorded Decision
	if err := json.Unmarshal(encoded, &recorded); err != nil {
		t.Fatal(err)
	}
	replayed := make([]Candidate, 0, len(recorded.Inputs))
	for i := len(recorded.Inputs) - 1; i >= 0; i-- { // order must not matter
		replayed = append(replayed, recorded.Inputs[i].Candidate())
	}
	again, err := ChoosePlacement(recorded.Request, replayed)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(again.Inputs)
	if !reflect.DeepEqual(again, recorded) {
		t.Fatalf("replay differs:\n%+v\n%+v", again, recorded)
	}

	// The request is a real input: the same recorded candidates under a
	// tighter latency bound admit nothing.
	request.LatencyP95MS = 40
	if _, err := ChoosePlacement(request, replayed); !errors.Is(err, ErrNoRelayCapacity) {
		t.Fatalf("error = %v", err)
	}
}

func TestDecisionRecordsWhyEachCandidateWasExcluded(t *testing.T) {
	request := PlacementRequest{AllowedRegions: []string{"eu-north"}, ParticipantIDs: []string{"player-a"}, LatencyP95MS: 50}
	rtt := func(ms int) map[string]int { return map[string]int{"player-a": ms} }
	candidates := []Candidate{
		{RelayID: "chosen", Region: "eu-north", State: Accepting, RemainingPacketRate: 1, ParticipantRTTMS: rtt(10)},
		{RelayID: "eligible", Region: "eu-north", State: Accepting, RemainingPacketRate: 1, ParticipantRTTMS: rtt(50)},
		{RelayID: "draining", Region: "eu-north", State: Draining, ParticipantRTTMS: rtt(1)},
		{RelayID: "elsewhere", Region: "us-east", State: Accepting, ParticipantRTTMS: rtt(1)},
		{RelayID: "full", Region: "eu-north", State: Accepting, ParticipantRTTMS: rtt(1)},
		{RelayID: "unprobed", Region: "eu-north", State: Accepting, RemainingPacketRate: 1},
		{RelayID: "slow", Region: "eu-north", State: Accepting, RemainingPacketRate: 1, ParticipantRTTMS: rtt(51)},
	}
	want := []Exclusion{"", "", ExcludedNotAccepting, ExcludedRegion, ExcludedNoCapacity, ExcludedRTTMissing, ExcludedRTTOverLimit}
	check := func(decision Decision, candidates []Candidate, want []Exclusion) {
		t.Helper()
		if len(decision.Inputs) != len(candidates) {
			t.Fatalf("inputs = %d, want %d", len(decision.Inputs), len(candidates))
		}
		for i, input := range decision.Inputs {
			if input.RelayID != candidates[i].RelayID || input.Exclusion != want[i] {
				t.Errorf("%s exclusion = %q, want %q", input.RelayID, input.Exclusion, want[i])
			}
		}
		if decision.Request.LatencyP95MS != 50 || !slices.Equal(decision.Request.AllowedRegions, request.AllowedRegions) || decision.Request.PolicyVersion != PlacementPolicyVersion {
			t.Errorf("request = %+v", decision.Request)
		}
	}
	decision, err := ChoosePlacement(request, candidates)
	if err != nil || decision.RelayID != "chosen" {
		t.Fatalf("relay = %q, err = %v", decision.RelayID, err)
	}
	check(decision, candidates, want)

	// A refusal is recorded too: it is the case someone will ask about.
	refused, err := ChoosePlacement(request, candidates[2:])
	if !errors.Is(err, ErrNoRelayCapacity) || refused.RelayID != "" {
		t.Fatalf("relay = %q, err = %v", refused.RelayID, err)
	}
	check(refused, candidates[2:], want[2:])

	// The record must not change when the caller reuses its request.
	request.AllowedRegions[0] = "changed"
	if decision.Request.AllowedRegions[0] != "eu-north" {
		t.Fatal("decision aliases the caller's request")
	}
}

// For any request and candidates: a relay is chosen exactly when some
// candidate has no exclusion, the chosen one has none, and the record replays
// to itself whatever order the candidates come back in.
func TestAnyDecisionReplaysFromItsOwnRecord(t *testing.T) {
	random := rand.New(rand.NewSource(20261227))
	regions := []string{"eu-north", "eu-west", "us-east"}
	states := []State{Accepting, Accepting, Accepting, Draining, Failed}
	chosen, refused := 0, 0
	for round := 0; round < 3000; round++ {
		request := PlacementRequest{LatencyP95MS: random.Intn(3) * 40}
		for _, region := range regions {
			if random.Intn(2) == 0 {
				request.AllowedRegions = append(request.AllowedRegions, region)
			}
		}
		for i := random.Intn(3); i > 0; i-- {
			request.ParticipantIDs = append(request.ParticipantIDs, fmt.Sprintf("player-%d", i))
		}
		var candidates []Candidate
		for i := random.Intn(6); i > 0; i-- {
			candidate := Candidate{ProviderID: "native", RelayID: fmt.Sprintf("relay-%d", i), Region: regions[random.Intn(3)], State: states[random.Intn(5)], RemainingPacketRate: random.Intn(3), ParticipantRTTMS: map[string]int{}}
			for _, participant := range request.ParticipantIDs {
				if random.Intn(8) > 0 {
					candidate.ParticipantRTTMS[participant] = random.Intn(100)
				}
			}
			candidates = append(candidates, candidate)
		}
		decision, err := ChoosePlacement(request, candidates)
		eligible := map[string]bool{}
		for _, input := range decision.Inputs {
			if input.Exclusion == "" {
				eligible[input.RelayID] = true
			}
		}
		if (err == nil) != (len(eligible) > 0) || (err == nil && !eligible[decision.RelayID]) {
			t.Fatalf("round %d: err = %v, chose %q of %v", round, err, decision.RelayID, eligible)
		}
		if err == nil {
			chosen++
		} else {
			refused++
		}
		encoded, marshalErr := json.Marshal(decision)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		var recorded Decision
		if err := json.Unmarshal(encoded, &recorded); err != nil {
			t.Fatal(err)
		}
		var replayed []Candidate
		for _, i := range random.Perm(len(recorded.Inputs)) {
			replayed = append(replayed, recorded.Inputs[i].Candidate())
		}
		again, againErr := ChoosePlacement(recorded.Request, replayed)
		if !errors.Is(againErr, err) {
			t.Fatalf("round %d: replay err = %v, want %v", round, againErr, err)
		}
		byRelay := func(a, b CandidateInput) int { return strings.Compare(a.RelayID, b.RelayID) }
		slices.SortFunc(again.Inputs, byRelay)
		slices.SortFunc(recorded.Inputs, byRelay)
		left, _ := json.Marshal(again)
		right, _ := json.Marshal(recorded)
		if string(left) != string(right) {
			t.Fatalf("round %d: replay differs:\n%s\n%s", round, left, right)
		}
	}
	if chosen < 100 || refused < 100 {
		t.Fatalf("generator is lopsided: %d chosen, %d refused", chosen, refused)
	}
}

func TestChoosePlacementWithoutParticipantsRanksByCapacity(t *testing.T) {
	decision, err := ChoosePlacement(PlacementRequest{AllowedRegions: []string{"eu-north"}, LatencyP95MS: 10}, []Candidate{
		{RelayID: "a", Region: "eu-north", State: Accepting, RemainingPacketRate: 1},
		{RelayID: "b", Region: "eu-north", State: Accepting, RemainingPacketRate: 2},
	})
	if err != nil || decision.RelayID != "b" {
		t.Fatalf("relay = %q, err = %v", decision.RelayID, err)
	}
}

func TestDecisionRecordsOnlyItsParticipantsAndIsBounded(t *testing.T) {
	request := PlacementRequest{AllowedRegions: []string{"eu-north"}, ParticipantIDs: []string{"player-a"}}
	candidate := Candidate{RelayID: "a", Region: "eu-north", State: Accepting, RemainingPacketRate: 1, ParticipantRTTMS: map[string]int{"player-a": 5, "somebody-else": 7}}
	decision, err := ChoosePlacement(request, []Candidate{candidate})
	if err != nil {
		t.Fatal(err)
	}
	if got := decision.Inputs[0].ParticipantRTTMS; len(got) != 1 || got["player-a"] != 5 {
		t.Fatalf("recorded probes = %v", got)
	}
	many := make([]string, maxPlacementNames+1)
	for name, large := range map[string]PlacementRequest{
		"regions":      {AllowedRegions: many, ParticipantIDs: request.ParticipantIDs},
		"participants": {AllowedRegions: request.AllowedRegions, ParticipantIDs: many},
		"long name":    {AllowedRegions: []string{strings.Repeat("r", maxPlacementNameBytes+1)}},
	} {
		if refused, err := ChoosePlacement(large, []Candidate{candidate}); !errors.Is(err, ErrPlacementTooLarge) || !reflect.DeepEqual(refused, Decision{}) {
			t.Errorf("%s: err = %v, record = %+v", name, err, refused)
		}
	}
	if _, err := ChoosePlacement(request, make([]Candidate, MaxPlacementCandidates+1)); !errors.Is(err, ErrPlacementTooLarge) {
		t.Errorf("candidates: err = %v", err)
	}
}

func TestAnOldRecordDoesNotClaimItsCandidatesWereEligible(t *testing.T) {
	var old Decision
	if err := json.Unmarshal([]byte(`{"policy_version":"latency-capacity-v1","relay_id":"a","inputs":[{"relay_id":"a","state":"Accepting"},{"relay_id":"b","state":"Draining"}]}`), &old); err != nil {
		t.Fatal(err)
	}
	for _, input := range old.Inputs {
		if input.Exclusion != ExclusionNotRecorded {
			t.Fatalf("%s exclusion = %q", input.RelayID, input.Exclusion)
		}
	}
}
