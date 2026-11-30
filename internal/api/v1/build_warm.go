// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package v1

// Build-warm states served as readyz `warm`.
const (
	BuildWarmRunning = "running"
	BuildWarmDone    = "done"
	// BuildWarmIncomplete: the warm's budget ended with a listing empty or under 98% of its reads answered 200.
	BuildWarmIncomplete = "incomplete"
	BuildWarmOff        = "off"
)

// SetBuildWarm records the post-start warm of the explorer build's reads for readyz; the release pipeline dispatches the explorer
// prerender only once it leaves running, so the prerender's reads land on warm caches.
func (s *Server) SetBuildWarm(state string) { s.buildWarm.Store(&state) }

// buildWarmState is the recorded state, empty (omitted from readyz) until one is set.
func (s *Server) buildWarmState() string {
	if w := s.buildWarm.Load(); w != nil {
		return *w
	}
	return ""
}
