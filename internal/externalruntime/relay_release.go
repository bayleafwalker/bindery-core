package externalruntime

import (
	"slices"
	"time"
)

// SetRelayReleaser installs the session-end-to-relay seam and offers it every
// session that is already over, because a previous process may have stopped
// between recording an end and releasing the relay.
func (s *Service) SetRelayReleaser(releaser RelayReleaser) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.relayReleaser = releaser
	s.releaseRelaysLocked(s.now())
}

// releaseRelaysLocked releases the allocation of every session that is over.
// It must run only when the state in memory is the durable state: releasing
// for an end that is then rolled back would cut off a running match.
func (s *Service) releaseRelaysLocked(now time.Time) {
	if s.relayReleaser == nil {
		return
	}
	for id, session := range s.sessions {
		if session.Placement == nil || !session.Phase.terminal() {
			continue
		}
		if _, queued := s.releaseQueued[id]; queued {
			continue
		}
		s.releaseQueued[id] = struct{}{}
		s.queueReleaseLocked(session.Placement, now)
	}
	if len(s.pendingReleases) == 0 {
		return
	}
	allocationIDs := make([]string, 0, len(s.pendingReleases))
	for id := range s.pendingReleases {
		allocationIDs = append(allocationIDs, id)
	}
	slices.Sort(allocationIDs)
	for _, id := range allocationIDs {
		if err := s.relayReleaser(s.pendingReleases[id]); err == nil {
			delete(s.pendingReleases, id)
		}
	}
}

// abandonPlacementLocked gives back a placement whose session was not recorded.
func (s *Service) abandonPlacementLocked(placement *PublicPlacement, now time.Time) {
	if s.relayReleaser == nil || placement == nil {
		return
	}
	s.queueReleaseLocked(placement, now)
	s.releaseRelaysLocked(now)
}

func (s *Service) queueReleaseLocked(placement *PublicPlacement, now time.Time) {
	s.pendingReleases[placement.RelayAllocationID] = RelayRelease{
		SessionID:         placement.SessionID,
		PlacementID:       placement.PlacementID,
		RelayAllocationID: placement.RelayAllocationID,
		ReleasedAt:        now,
	}
}

// terminal reports whether a session is over. No transition leaves a terminal
// phase for a live one.
func (p SessionPhase) terminal() bool {
	switch p {
	case SessionEnded, SessionFailed, SessionExpired, SessionPublished:
		return true
	}
	return false
}
