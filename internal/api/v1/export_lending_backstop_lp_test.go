package v1

import "time"

// SetLendingLPReadBudgetForTest shortens how long /backstop waits for a Comet pool's state; the returned func restores it.
func SetLendingLPReadBudgetForTest(d time.Duration) func() {
	prev := lendingLPReadBudget
	lendingLPReadBudget = d
	return func() { lendingLPReadBudget = prev }
}

// SetLendingLPStateNowForTest sets the clock of s's Comet pool state cache; call it before the first request.
func (s *Server) SetLendingLPStateNowForTest(now func() time.Time) { s.lpStateCache().now = now }
