package relay

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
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
	_, err := ChoosePlacement(PlacementRequest{AllowedRegions: []string{"eu-north"}, ParticipantIDs: []string{"player-a"}, LatencyP95MS: 10}, []Candidate{{ProviderID: "native", RelayID: "relay-a", Region: "eu-north", State: Accepting, ParticipantRTTMS: map[string]int{"player-a": 11}}})
	if !errors.Is(err, ErrNoRelayCapacity) {
		t.Fatalf("error = %v", err)
	}
}

// ERM-502 with simulated latency: the probes are invented numbers, not
// measurements. The decision records every candidate input and the policy
// version but not the request, so a replay needs the request as well.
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
		replayed = append(replayed, Candidate(recorded.Inputs[i]))
	}
	request.PolicyVersion = recorded.PolicyVersion
	again, err := ChoosePlacement(request, replayed)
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
