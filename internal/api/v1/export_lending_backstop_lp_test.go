package v1

import "time"

// SetLendingLPReadBudgetForTest shortens how long /backstop waits for a Comet pool's state; the returned func restores it.
func SetLendingLPReadBudgetForTest(d time.Duration) func() {
	prev := lendingLPReadBudget
	lendingLPReadBudget = d
	return func() { lendingLPReadBudget = prev }
}
