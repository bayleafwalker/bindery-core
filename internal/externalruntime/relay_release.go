package externalruntime

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/bayleafwalker/bindery-core/pkg/relayv1"
)

const (
	releaseTimeout    = 5 * time.Second // one call to the releaser
	releaseBatch      = 16              // calls in one pass
	releaseBackoff    = time.Second     // after the first refusal, then doubling
	releaseBackoffMax = time.Minute
)

type releaseKey struct{ sessionID, allocationID string }

type pendingRelease struct {
	release  RelayRelease
	refusals int
	due      time.Time
}

// SetRelayReleaser installs the session-end-to-relay seam and queues every
// session that is already over, because a previous process may have stopped
// between recording an end and releasing the relay. RunReleases delivers.
func (s *Service) SetRelayReleaser(releaser RelayReleaser) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.relayReleaser = releaser
	s.queueReleasesLocked(s.now())
}

// queueReleasesLocked queues the allocation of every session that is over.
// It must run only when the state in memory is the durable state: releasing
// for an end that is then rolled back would cut off a running match.
func (s *Service) queueReleasesLocked(now time.Time) {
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
}

// abandonPlacementLocked gives back a placement whose session was not recorded.
func (s *Service) abandonPlacementLocked(placement *PublicPlacement, now time.Time) {
	if s.relayReleaser == nil || placement == nil {
		return
	}
	if _, err := relayv1.PeekMustUUID(placement.RelayAllocationID); err != nil {
		return // names nothing a relay could hold
	}
	s.queueReleaseLocked(placement, now)
}

func (s *Service) queueReleaseLocked(placement *PublicPlacement, now time.Time) {
	s.pendingReleases[releaseKey{placement.SessionID, placement.RelayAllocationID}] = &pendingRelease{due: now, release: RelayRelease{
		SessionID:         placement.SessionID,
		PlacementID:       placement.PlacementID,
		RelayAllocationID: placement.RelayAllocationID,
		ReleasedAt:        now,
	}}
	select {
	case s.releaseWake <- struct{}{}:
	default:
	}
}

func (s *Service) allocationUsedLocked(allocationID string) bool {
	for _, placement := range s.placements {
		if placement.RelayAllocationID == allocationID {
			return true
		}
	}
	for key := range s.pendingReleases {
		if key.allocationID == allocationID {
			return true
		}
	}
	return false
}

// DeliverReleases makes one pass over the releases that are due and returns
// when the next one is, or false when none is left. The service is not locked
// while the releaser runs, so a slow relay delays only other releases. A
// session that is over stays over, so nothing can overtake a queued release. A
// release queued again while it is being delivered is delivered again.
func (s *Service) DeliverReleases(ctx context.Context, now time.Time) (time.Time, bool) {
	s.releaseDelivery.Lock()
	defer s.releaseDelivery.Unlock()
	s.mu.RLock()
	releaser := s.relayReleaser
	var due []pendingRelease
	queued := map[releaseKey]*pendingRelease{}
	for key, pending := range s.pendingReleases {
		if !pending.due.After(now) {
			due = append(due, *pending)
			queued[key] = pending
		}
	}
	s.mu.RUnlock()
	// Longest due first: a refused release goes to the back, so relays that
	// refuse cannot starve the others.
	slices.SortFunc(due, func(a, b pendingRelease) int {
		return cmp.Or(a.due.Compare(b.due), cmp.Compare(a.release.RelayAllocationID, b.release.RelayAllocationID))
	})
	started := time.Now()
	for _, entry := range due[:min(len(due), releaseBatch)] {
		release := entry.release
		if ctx.Err() != nil {
			break
		}
		call, cancel := context.WithTimeout(ctx, releaseTimeout)
		err := releaser(call, release)
		cancel()
		s.mu.Lock()
		key := releaseKey{release.SessionID, release.RelayAllocationID}
		if pending := s.pendingReleases[key]; pending != queued[key] {
			// queued again meanwhile
		} else if err == nil {
			delete(s.pendingReleases, key)
		} else {
			wait := releaseBackoffMax
			if pending.refusals < 6 {
				wait = min(wait, releaseBackoff<<pending.refusals)
			}
			pending.refusals++
			pending.due = now.Add(time.Since(started) + wait)
		}
		s.mu.Unlock()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var next time.Time
	for _, pending := range s.pendingReleases {
		if next.IsZero() || pending.due.Before(next) {
			next = pending.due
		}
	}
	return next, !next.IsZero()
}

// RunReleases delivers releases as they are queued and retries refused ones,
// until the context ends.
func (s *Service) RunReleases(ctx context.Context) {
	for {
		next, waiting := s.DeliverReleases(ctx, s.now())
		var retry <-chan time.Time
		if waiting {
			retry = time.After(max(0, next.Sub(s.now())))
		}
		select {
		case <-ctx.Done():
			return
		case <-s.releaseWake:
		case <-retry:
		}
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
