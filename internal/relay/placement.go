package relay

import (
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
)

// PlacementPolicyVersion names the rules ChoosePlacement applies. v2 excludes a
// relay with no remaining packet rate, and ranks by capacity alone when the
// request names no participants; v1 did neither.
const PlacementPolicyVersion = "latency-capacity-v2"

// Exclusion says why the policy did not consider a candidate. A candidate that
// fails several constraints records the first, in the order declared here.
type Exclusion string

const (
	ExcludedNotAccepting Exclusion = "relay-not-accepting"
	ExcludedRegion       Exclusion = "region-not-allowed"
	ExcludedNoCapacity   Exclusion = "no-remaining-capacity"
	ExcludedRTTMissing   Exclusion = "participant-rtt-missing"
	ExcludedRTTOverLimit Exclusion = "participant-rtt-over-limit"

	// ExclusionNotRecorded is only ever read, from a record older than this field.
	ExclusionNotRecorded Exclusion = "not-recorded"
)

// PlacementRequest with no ParticipantIDs says that nothing is known about
// latency yet. LatencyP95MS is then recorded and cannot be enforced.
type PlacementRequest struct {
	AllowedRegions []string `json:"allowed_regions"`
	ParticipantIDs []string `json:"participant_ids"`
	LatencyP95MS   int      `json:"latency_p95_ms"`
	PolicyVersion  string   `json:"policy_version"`
}

type Candidate struct {
	ProviderID             string
	RelayID                string
	Region                 string
	State                  State
	RemainingPacketRate    int
	RemainingEgressBytesPS int
	ParticipantRTTMS       map[string]int
}

type CandidateInput struct {
	ProviderID             string         `json:"provider_id"`
	RelayID                string         `json:"relay_id"`
	Region                 string         `json:"region"`
	State                  State          `json:"state"`
	RemainingPacketRate    int            `json:"remaining_packet_rate"`
	RemainingEgressBytesPS int            `json:"remaining_egress_bytes_per_second"`
	ParticipantRTTMS       map[string]int `json:"participant_rtt_ms"`
	// Exclusion is empty for a candidate that was eligible, chosen or not.
	Exclusion Exclusion `json:"exclusion"`
}

// UnmarshalJSON marks an input written before exclusions were recorded.
// Leaving it empty would claim that the candidate was eligible.
func (i *CandidateInput) UnmarshalJSON(encoded []byte) error {
	type plain CandidateInput
	decoded := plain{Exclusion: ExclusionNotRecorded}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return err
	}
	*i = CandidateInput(decoded)
	return nil
}

// Candidate is the recorded input without the verdict, for replaying a
// decision through ChoosePlacement.
func (i CandidateInput) Candidate() Candidate {
	return Candidate{ProviderID: i.ProviderID, RelayID: i.RelayID, Region: i.Region, State: i.State, RemainingPacketRate: i.RemainingPacketRate, RemainingEgressBytesPS: i.RemainingEgressBytesPS, ParticipantRTTMS: cloneRTTs(i.ParticipantRTTMS)}
}

// Decision is the placement record. Request and Inputs are everything the
// policy read, so ChoosePlacement(d.Request, candidates of d.Inputs) reproduces
// it. A refusal (ErrNoRelayCapacity) is recorded the same way, with no relay
// chosen and an exclusion on every candidate.
type Decision struct {
	PolicyVersion           string           `json:"policy_version"`
	Request                 PlacementRequest `json:"request"`
	ProviderID              string           `json:"provider_id"`
	RelayID                 string           `json:"relay_id"`
	Region                  string           `json:"region"`
	MaximumParticipantRTTMS int              `json:"maximum_participant_rtt_ms"`
	MeanParticipantRTTMS    float64          `json:"mean_participant_rtt_ms"`
	P95ParticipantRTTMS     int              `json:"p95_participant_rtt_ms"`
	RemainingPacketRate     int              `json:"remaining_packet_rate"`
	RemainingEgressBytesPS  int              `json:"remaining_egress_bytes_per_second"`
	Inputs                  []CandidateInput `json:"inputs"`
}

// Limits on what one decision records. Regions and participants come from
// clients, and a decision is written out whole.
const (
	MaxPlacementCandidates = 256
	maxPlacementNames      = 64
	maxPlacementNameBytes  = 128
)

// ErrPlacementTooLarge refuses a request before anything of it is recorded.
var ErrPlacementTooLarge = errors.New("placement request exceeds the record limits")

func placementTooLarge(request PlacementRequest, candidates []Candidate) bool {
	if len(candidates) > MaxPlacementCandidates || len(request.AllowedRegions) > maxPlacementNames || len(request.ParticipantIDs) > maxPlacementNames || len(request.PolicyVersion) > maxPlacementNameBytes {
		return true
	}
	long := func(name string) bool { return len(name) > maxPlacementNameBytes }
	return slices.ContainsFunc(request.AllowedRegions, long) || slices.ContainsFunc(request.ParticipantIDs, long) ||
		slices.ContainsFunc(candidates, func(c Candidate) bool { return long(c.ProviderID) || long(c.RelayID) || long(c.Region) })
}

func ChoosePlacement(request PlacementRequest, candidates []Candidate) (Decision, error) {
	if placementTooLarge(request, candidates) {
		return Decision{}, ErrPlacementTooLarge
	}
	policy := request.PolicyVersion
	if policy == "" {
		policy = PlacementPolicyVersion
	}
	request = PlacementRequest{
		AllowedRegions: append([]string(nil), request.AllowedRegions...),
		ParticipantIDs: append([]string(nil), request.ParticipantIDs...),
		LatencyP95MS:   request.LatencyP95MS,
		PolicyVersion:  policy,
	}
	inputs := make([]CandidateInput, 0, len(candidates))
	type ranked struct {
		candidate Candidate
		maximum   int
		mean      float64
		p95       int
	}
	eligible := make([]ranked, 0, len(candidates))
	for _, candidate := range candidates {
		values, exclusion := admissibleRTTs(request, candidate)
		inputs = append(inputs, CandidateInput{ProviderID: candidate.ProviderID, RelayID: candidate.RelayID, Region: candidate.Region, State: candidate.State, RemainingPacketRate: candidate.RemainingPacketRate, RemainingEgressBytesPS: candidate.RemainingEgressBytesPS, ParticipantRTTMS: participantRTTs(request, candidate), Exclusion: exclusion})
		if exclusion != "" {
			continue
		}
		if len(values) == 0 {
			eligible = append(eligible, ranked{candidate: candidate})
			continue
		}
		sum := 0
		for _, value := range values {
			sum += value
		}
		p95Index := (len(values)*95+99)/100 - 1
		eligible = append(eligible, ranked{candidate: candidate, maximum: values[len(values)-1], mean: float64(sum) / float64(len(values)), p95: values[p95Index]})
	}
	if len(eligible) == 0 {
		return Decision{PolicyVersion: policy, Request: request, Inputs: inputs}, ErrNoRelayCapacity
	}
	sort.SliceStable(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if a.maximum != b.maximum {
			return a.maximum < b.maximum
		}
		if a.mean != b.mean {
			return a.mean < b.mean
		}
		if a.p95 != b.p95 {
			return a.p95 < b.p95
		}
		if a.candidate.RemainingPacketRate != b.candidate.RemainingPacketRate {
			return a.candidate.RemainingPacketRate > b.candidate.RemainingPacketRate
		}
		if a.candidate.RemainingEgressBytesPS != b.candidate.RemainingEgressBytesPS {
			return a.candidate.RemainingEgressBytesPS > b.candidate.RemainingEgressBytesPS
		}
		provider := strings.Compare(a.candidate.ProviderID, b.candidate.ProviderID)
		if provider != 0 {
			return provider < 0
		}
		return a.candidate.RelayID < b.candidate.RelayID
	})
	chosen := eligible[0]
	return Decision{PolicyVersion: policy, Request: request, ProviderID: chosen.candidate.ProviderID, RelayID: chosen.candidate.RelayID, Region: chosen.candidate.Region, MaximumParticipantRTTMS: chosen.maximum, MeanParticipantRTTMS: chosen.mean, P95ParticipantRTTMS: chosen.p95, RemainingPacketRate: chosen.candidate.RemainingPacketRate, RemainingEgressBytesPS: chosen.candidate.RemainingEgressBytesPS, Inputs: inputs}, nil
}

// admissibleRTTs applies the hard constraints. It returns the participants'
// round-trip times in ascending order, or why the candidate is out.
func admissibleRTTs(request PlacementRequest, candidate Candidate) ([]int, Exclusion) {
	if candidate.State != Accepting {
		return nil, ExcludedNotAccepting
	}
	if !slices.Contains(request.AllowedRegions, candidate.Region) {
		return nil, ExcludedRegion
	}
	if candidate.RemainingPacketRate <= 0 {
		return nil, ExcludedNoCapacity
	}
	values := make([]int, 0, len(request.ParticipantIDs))
	for _, participant := range request.ParticipantIDs {
		rtt, ok := candidate.ParticipantRTTMS[participant]
		if !ok || rtt < 0 {
			return nil, ExcludedRTTMissing
		}
		values = append(values, rtt)
	}
	sort.Ints(values)
	if request.LatencyP95MS > 0 && len(values) > 0 && values[len(values)-1] > request.LatencyP95MS {
		return nil, ExcludedRTTOverLimit
	}
	return values, ""
}

// participantRTTs keeps the probes the decision was about. Others belong to
// people who have nothing to do with it.
func participantRTTs(request PlacementRequest, candidate Candidate) map[string]int {
	result := make(map[string]int, len(request.ParticipantIDs))
	for _, participant := range request.ParticipantIDs {
		if rtt, ok := candidate.ParticipantRTTMS[participant]; ok {
			result[participant] = rtt
		}
	}
	return result
}

func cloneRTTs(values map[string]int) map[string]int {
	result := make(map[string]int, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}
