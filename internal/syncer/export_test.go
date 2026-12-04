// SPDX-License-Identifier: AGPL-3.0-only

package syncer

// HoldServerSlotForTest takes one per-server slot and returns its release func.
func (s *Syncer) HoldServerSlotForTest(serverID int64) func() {
	sem := s.serverSem(serverID)
	sem <- struct{}{}
	return func() { <-sem }
}
