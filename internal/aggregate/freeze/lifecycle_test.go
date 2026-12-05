package freeze_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
)

// t0 is the fixed evaluation origin for the lifecycle tables.
var t0 = time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)

// firing is a bucket that trips the ADR-0019 3-signal AND.
func firing(at time.Time) freeze.Signal {
	return freeze.Signal{Now: at, Fires: true, Scored: true, Confidence: 0.02, ZScore: 12}
}

// healthy is a bucket meeting the auto-unfreeze condition: confidence > 0.30, z < 3.0, plus ReleaseCorroborated (calm alone earns no streak; a held manipulation is calm too).
func healthy(at time.Time) freeze.Signal {
	return freeze.Signal{Now: at, Scored: true, Confidence: 0.50, ZScore: 0.4, ReleaseCorroborated: true}
}

// calmUncorroborated meets both calm legs but no lens vouches for the
// candidate level: it must never advance the streak.
func calmUncorroborated(at time.Time) freeze.Signal {
	return freeze.Signal{Now: at, Scored: true, Confidence: 0.50, ZScore: 0.4}
}

// middling neither fires nor clears the auto-unfreeze bar (z between the two thresholds): the hysteresis band where release
// needs more than "the fire condition stopped holding".
func middling(at time.Time) freeze.Signal {
	return freeze.Signal{Now: at, Scored: true, Confidence: 0.50, ZScore: 4.2}
}

// TestPolicy_WithDefaults_MatchesADR0019 pins the shipped defaults to the ADR's numbers; drift silently changes how long every frozen pair serves a stale price.
func TestPolicy_WithDefaults_MatchesADR0019(t *testing.T) {
	p := freeze.Policy{}.WithDefaults()

	if p.InitialHold != 30*time.Minute {
		t.Errorf("InitialHold = %v, want ADR-0019's 30m", p.InitialHold)
	}
	if p.Extension != 30*time.Minute {
		t.Errorf("Extension = %v, want ADR-0019's 30m", p.Extension)
	}
	if p.MaxExtensions != 4 {
		t.Errorf("MaxExtensions = %d, want ADR-0019's 4 (2h total)", p.MaxExtensions)
	}
	if p.UnfreezeConfidenceMin != 0.30 {
		t.Errorf("UnfreezeConfidenceMin = %v, want ADR-0019's 0.30", p.UnfreezeConfidenceMin)
	}
	if p.UnfreezeZScoreMax != 3.0 {
		t.Errorf("UnfreezeZScoreMax = %v, want ADR-0019's 3.0", p.UnfreezeZScoreMax)
	}
	if p.UnfreezeBuckets != 2 {
		t.Errorf("UnfreezeBuckets = %d, want ADR-0019's 2 consecutive buckets", p.UnfreezeBuckets)
	}
	// The documented deviation. Shorter than the ADR's flat 30m, and
	// deliberately longer than the longest default window that can
	// carry a spike, so a one-bucket spike can never be waited out.
	if p.UncorroboratedInitialHold != 10*time.Minute {
		t.Errorf("UncorroboratedInitialHold = %v, want 10m", p.UncorroboratedInitialHold)
	}
	if p.UncorroboratedInitialHold >= p.InitialHold {
		t.Error("the uncorroborated hold is not shorter than the corroborated one")
	}
	if p.MarkerGrace != cachekeys.FreezeTTL {
		t.Errorf("MarkerGrace = %v, want cachekeys.FreezeTTL %v", p.MarkerGrace, cachekeys.FreezeTTL)
	}
}

// TestPolicy_FireStartsTheHold: a fresh fire sets the hold from the corroboration signal and starts the ladder at zero.
func TestPolicy_FireStartsTheHold(t *testing.T) {
	p := freeze.Policy{}

	sig := firing(t0)
	sig.Corroborated = true
	out := p.Evaluate(freeze.State{}, sig)
	if !out.Frozen || out.Transition != freeze.TransitionFired {
		t.Fatalf("corroborated fire: Frozen=%v Transition=%q", out.Frozen, out.Transition)
	}
	if got := out.State.HoldUntil.Sub(t0); got != freeze.DefaultInitialHold {
		t.Errorf("corroborated hold = %v, want %v", got, freeze.DefaultInitialHold)
	}
	if out.State.FiredAt != t0 || out.State.ExtensionsUsed != 0 || out.State.Escalated {
		t.Errorf("unexpected fresh state: %+v", out.State)
	}
	if want := freeze.DefaultInitialHold + freeze.DefaultMarkerGrace; out.MarkerTTL != want {
		t.Errorf("MarkerTTL = %v, want hold+grace %v", out.MarkerTTL, want)
	}

	out = p.Evaluate(freeze.State{}, firing(t0)) // Corroborated false
	if got := out.State.HoldUntil.Sub(t0); got != freeze.DefaultUncorroboratedInitialHold {
		t.Errorf("uncorroborated hold = %v, want %v", got, freeze.DefaultUncorroboratedInitialHold)
	}
}

// TestPolicy_NoFireNoFreeze — the quiet path must stay quiet.
func TestPolicy_NoFireNoFreeze(t *testing.T) {
	out := freeze.Policy{}.Evaluate(freeze.State{}, healthy(t0))
	if out.Frozen || out.Transition != freeze.TransitionNone {
		t.Errorf("healthy bucket on a clean pair: Frozen=%v Transition=%q", out.Frozen, out.Transition)
	}
	if out.State.Active() {
		t.Errorf("state activated with no fire: %+v", out.State)
	}
}

// TestPolicy_MiddlingBucketDoesNotRelease: the band between fire and unfreeze thresholds is a HOLD band, not a release band.
func TestPolicy_MiddlingBucketDoesNotRelease(t *testing.T) {
	p := freeze.Policy{}
	st := p.Evaluate(freeze.State{}, firing(t0)).State

	// Walk a long way past every hold expiry with middling buckets.
	now := t0
	for i := 0; i < 20; i++ {
		now = now.Add(5 * time.Minute)
		out := p.Evaluate(st, middling(now))
		if !out.Frozen {
			t.Fatalf("released on a middling bucket after %v (z=4.2 is above the "+
				"auto-unfreeze bar of 3.0)", now.Sub(t0))
		}
		if out.State.UnfreezeStreak != 0 {
			t.Fatalf("middling bucket earned an unfreeze streak: %+v", out.State)
		}
		st = out.State
	}
}

// TestPolicy_ReleaseNeedsTwoConsecutiveAndTheMinimumHold walks the three ways a release is refused and the one way it is granted.
func TestPolicy_ReleaseNeedsTwoConsecutiveAndTheMinimumHold(t *testing.T) {
	p := freeze.Policy{}
	fired := p.Evaluate(freeze.State{}, firing(t0)).State
	minEnd := t0.Add(freeze.DefaultUncorroboratedInitialHold)

	t.Run("two healthy buckets inside the minimum hold do not release", func(t *testing.T) {
		st := fired
		for i := 1; i <= 4; i++ {
			at := t0.Add(time.Duration(i) * time.Minute)
			out := p.Evaluate(st, healthy(at))
			if !out.Frozen {
				t.Fatalf("released at %v, inside the %v minimum hold",
					at.Sub(t0), freeze.DefaultUncorroboratedInitialHold)
			}
			st = out.State
		}
		if st.UnfreezeStreak < 2 {
			t.Fatalf("streak did not accumulate inside the hold: %+v", st)
		}
	})

	t.Run("one healthy bucket past the minimum hold does not release", func(t *testing.T) {
		out := p.Evaluate(fired, healthy(minEnd.Add(time.Minute)))
		if !out.Frozen {
			t.Fatal("released on a streak of one")
		}
		if out.State.UnfreezeStreak != 1 {
			t.Errorf("UnfreezeStreak = %d, want 1", out.State.UnfreezeStreak)
		}
	})

	t.Run("a broken streak restarts the count", func(t *testing.T) {
		st := p.Evaluate(fired, healthy(minEnd.Add(time.Minute))).State
		st = p.Evaluate(st, middling(minEnd.Add(2*time.Minute))).State
		if st.UnfreezeStreak != 0 {
			t.Fatalf("streak survived a middling bucket: %+v", st)
		}
		out := p.Evaluate(st, healthy(minEnd.Add(3*time.Minute)))
		if !out.Frozen {
			t.Fatal("released on the first healthy bucket after a break — the ADR " +
				"wants two CONSECUTIVE")
		}
	})

	t.Run("two consecutive healthy buckets past the minimum hold release", func(t *testing.T) {
		st := p.Evaluate(fired, healthy(minEnd.Add(time.Minute))).State
		out := p.Evaluate(st, healthy(minEnd.Add(2*time.Minute)))
		if out.Frozen {
			t.Fatalf("still frozen: %+v", out.State)
		}
		if out.Transition != freeze.TransitionReleased {
			t.Errorf("Transition = %q, want %q", out.Transition, freeze.TransitionReleased)
		}
		if out.State.Active() {
			t.Errorf("released outcome carries an active state: %+v", out.State)
		}
	})
}

// TestPolicy_UnscoredBucketNeverEarnsRelease: an unscored bucket is absence of evidence and resets the streak, or restarting the aggregator twice would unfreeze.
func TestPolicy_UnscoredBucketNeverEarnsRelease(t *testing.T) {
	p := freeze.Policy{}
	st := p.Evaluate(freeze.State{}, firing(t0)).State
	past := t0.Add(freeze.DefaultUncorroboratedInitialHold + time.Minute)

	st = p.Evaluate(st, healthy(past)).State
	if st.UnfreezeStreak != 1 {
		t.Fatalf("setup: streak = %d", st.UnfreezeStreak)
	}
	// An unscored bucket arrives between the two healthy ones.
	unscored := freeze.Signal{Now: past.Add(time.Minute)}
	st = p.Evaluate(st, unscored).State
	if st.UnfreezeStreak != 0 {
		t.Errorf("unscored bucket left the streak at %d, want 0", st.UnfreezeStreak)
	}
	out := p.Evaluate(st, healthy(past.Add(2*time.Minute)))
	if !out.Frozen {
		t.Error("released after unscored + one healthy — an unmeasurable bucket " +
			"must not count toward recovery")
	}

	// Two unscored buckets in a row: still frozen, indefinitely.
	for i := 0; i < 5; i++ {
		out = p.Evaluate(out.State, freeze.Signal{Now: past.Add(time.Duration(10+i) * time.Minute)})
		if !out.Frozen {
			t.Fatalf("released on unscored buckets alone at iteration %d", i)
		}
	}
}

// TestPolicy_LadderExtendsFourTimesThenEscalates pins ADR-0019: up to 4 extensions, then escalation to operator review and a freeze held until manual unfreeze.
func TestPolicy_LadderExtendsFourTimesThenEscalates(t *testing.T) {
	p := freeze.Policy{}
	st := p.Evaluate(freeze.State{}, firing(t0)).State

	now := t0.Add(freeze.DefaultUncorroboratedInitialHold + time.Second)
	for i := 1; i <= freeze.DefaultMaxExtensions; i++ {
		out := p.Evaluate(st, middling(now))
		if out.Transition != freeze.TransitionExtended {
			t.Fatalf("expiry %d: Transition = %q, want %q", i, out.Transition, freeze.TransitionExtended)
		}
		if out.State.ExtensionsUsed != i {
			t.Fatalf("expiry %d: ExtensionsUsed = %d", i, out.State.ExtensionsUsed)
		}
		if out.State.Escalated {
			t.Fatalf("escalated early, at extension %d", i)
		}
		if got := out.State.HoldUntil.Sub(now); got != freeze.DefaultExtension {
			t.Errorf("expiry %d: new hold = %v, want %v", i, got, freeze.DefaultExtension)
		}
		st = out.State
		now = now.Add(freeze.DefaultExtension + time.Second)
	}

	// Total elapsed at the escalation point: the initial hold plus 4
	// extensions. For the ADR's corroborated 30m hold that is 2h30m;
	// the 4 × 30m ladder is the part the ADR fixes.
	out := p.Evaluate(st, middling(now))
	if out.Transition != freeze.TransitionEscalated {
		t.Fatalf("Transition = %q, want %q", out.Transition, freeze.TransitionEscalated)
	}
	if !out.Frozen || !out.State.Escalated {
		t.Fatalf("escalation must stay frozen: %+v", out)
	}
	if got := now.Sub(t0); got < 2*time.Hour {
		t.Errorf("escalated after only %v of freeze; ADR-0019's ladder is 2h of "+
			"extensions on top of the initial hold", got)
	}
}

// TestPolicy_EscalatedFreezeNeverAutoUnfreezes: an escalated freeze holds until manual unfreeze (ADR-0019); a human has been paged.
func TestPolicy_EscalatedFreezeNeverAutoUnfreezes(t *testing.T) {
	p := freeze.Policy{}
	st := freeze.State{
		FiredAt:        t0,
		HoldUntil:      t0.Add(time.Minute),
		ExtensionsUsed: freeze.DefaultMaxExtensions,
		Escalated:      true,
	}

	now := t0.Add(3 * time.Hour)
	for i := 0; i < 50; i++ {
		now = now.Add(time.Minute)
		out := p.Evaluate(st, healthy(now))
		if !out.Frozen {
			t.Fatalf("escalated freeze auto-unfroze after %d healthy buckets", i+1)
		}
		if out.State.ExtensionsUsed != freeze.DefaultMaxExtensions {
			t.Errorf("escalated freeze kept climbing the ladder: %+v", out.State)
		}
		if out.MarkerTTL <= 0 {
			t.Errorf("escalated freeze wrote a non-positive marker TTL %v — the "+
				"marker would lapse and flags.frozen would clear itself", out.MarkerTTL)
		}
		st = out.State
	}
}

// TestPolicy_UncorroboratedCalmNeverEarnsAStreak: calm buckets without a lens agreeing with the release candidate never advance the streak, since a held manipulation reads calm.
func TestPolicy_UncorroboratedCalmNeverEarnsAStreak(t *testing.T) {
	p := freeze.Policy{}.WithDefaults()
	st := p.Evaluate(freeze.State{}, firing(t0)).State

	now := t0.Add(freeze.DefaultUncorroboratedInitialHold + time.Minute)
	for i := 0; i < 4; i++ {
		out := p.Evaluate(st, calmUncorroborated(now))
		if !out.Frozen {
			t.Fatalf("an uncorroborated calm bucket released the freeze at iteration %d", i)
		}
		if out.State.UnfreezeStreak != 0 {
			t.Fatalf("an uncorroborated calm bucket earned an unfreeze streak: %+v", out.State)
		}
		st = out.State
		now = now.Add(time.Minute)
	}
}

// TestPolicy_FiringBucketNeverEarnsAStreak: with overlapping fire and unfreeze bands, a bucket that is both must resolve as frozen.
func TestPolicy_FiringBucketNeverEarnsAStreak(t *testing.T) {
	p := freeze.Policy{UnfreezeZScoreMax: 20} // deliberately overlapping
	st := p.Evaluate(freeze.State{}, firing(t0)).State

	now := t0.Add(freeze.DefaultUncorroboratedInitialHold + time.Minute)
	for i := 0; i < 4; i++ {
		out := p.Evaluate(st, freeze.Signal{
			// ReleaseCorroborated true so this pins the Fires check
			// specifically, not the corroboration gate.
			Now: now, Fires: true, Scored: true, Confidence: 0.9, ZScore: 12,
			ReleaseCorroborated: true,
		})
		if !out.Frozen {
			t.Fatalf("a still-FIRING bucket released the freeze at iteration %d", i)
		}
		if out.State.UnfreezeStreak != 0 {
			t.Fatalf("a firing bucket earned an unfreeze streak: %+v", out.State)
		}
		st = out.State
		now = now.Add(time.Minute)
	}
}

// TestPolicy_MarkerTTLTracksRemainingHold: the TTL shrinks with the hold, never goes negative, and never outlives the hold by more than the grace.
func TestPolicy_MarkerTTLTracksRemainingHold(t *testing.T) {
	p := freeze.Policy{}
	st := p.Evaluate(freeze.State{}, firing(t0)).State

	for _, elapsed := range []time.Duration{time.Minute, 5 * time.Minute, 9 * time.Minute} {
		out := p.Evaluate(st, middling(t0.Add(elapsed)))
		want := freeze.DefaultUncorroboratedInitialHold - elapsed + freeze.DefaultMarkerGrace
		if out.MarkerTTL != want {
			t.Errorf("after %v: MarkerTTL = %v, want %v", elapsed, out.MarkerTTL, want)
		}
	}
}

// TestPolicy_OperatorTuning: every duration is tunable, and a partial override keeps ADR defaults for the rest.
func TestPolicy_OperatorTuning(t *testing.T) {
	p := freeze.Policy{
		InitialHold:   2 * time.Hour,
		MaxExtensions: 1,
	}
	sig := firing(t0)
	sig.Corroborated = true
	out := p.Evaluate(freeze.State{}, sig)
	if got := out.State.HoldUntil.Sub(t0); got != 2*time.Hour {
		t.Errorf("overridden InitialHold not honoured: %v", got)
	}

	// Unset fields still come from the ADR: extension is 30m.
	st := out.State
	now := t0.Add(2*time.Hour + time.Second)
	ext := p.Evaluate(st, middling(now))
	if ext.Transition != freeze.TransitionExtended {
		t.Fatalf("Transition = %q", ext.Transition)
	}
	if got := ext.State.HoldUntil.Sub(now); got != freeze.DefaultExtension {
		t.Errorf("Extension = %v, want the default %v", got, freeze.DefaultExtension)
	}
	// MaxExtensions=1 → the very next expiry escalates.
	esc := p.Evaluate(ext.State, middling(now.Add(freeze.DefaultExtension+time.Second)))
	if esc.Transition != freeze.TransitionEscalated {
		t.Errorf("Transition = %q, want %q with MaxExtensions=1", esc.Transition, freeze.TransitionEscalated)
	}
}

// TestPolicy_UnscoredExpiryDoesNotBurnTheLadder: during the post-restart confidence bootstrap every bucket is unscored, so an unscored
// expiry slides the hold WITHOUT consuming an extension; otherwise a rehydrated freeze marches to ESCALATED unscored.
func TestPolicy_UnscoredExpiryDoesNotBurnTheLadder(t *testing.T) {
	p := freeze.Policy{}
	st := p.Evaluate(freeze.State{}, firing(t0)).State

	// The whole unscored-slide budget spent in a row: no extension consumed,
	// no escalation, still frozen throughout.
	now := t0.Add(freeze.DefaultUncorroboratedInitialHold + time.Second)
	for i := 1; i <= freeze.DefaultMaxExtensions; i++ {
		sig := middling(now)
		sig.Scored = false
		out := p.Evaluate(st, sig)
		if out.Transition != freeze.TransitionHeldUnscored {
			t.Fatalf("unscored expiry %d: Transition = %q, want %q", i, out.Transition, freeze.TransitionHeldUnscored)
		}
		if out.State.ExtensionsUsed != 0 {
			t.Fatalf("unscored expiry %d consumed an extension: %d", i, out.State.ExtensionsUsed)
		}
		if out.State.Escalated {
			t.Fatalf("unscored expiry %d escalated", i)
		}
		if !out.Frozen {
			t.Fatalf("unscored expiry %d unfroze", i)
		}
		st = out.State
		now = now.Add(freeze.DefaultExtension + time.Second)
	}

	// Scoring returns: the ladder picks up from ZERO extensions —
	// a scored middling expiry consumes the FIRST extension.
	out := p.Evaluate(st, middling(now))
	if out.Transition != freeze.TransitionExtended || out.State.ExtensionsUsed != 1 {
		t.Fatalf("first scored expiry after bootstrap: %q ext=%d, want extended ext=1",
			out.Transition, out.State.ExtensionsUsed)
	}

	// And a recovered pair releases through the normal streak once
	// scored — the bootstrap window cost it nothing.
	st = out.State
	now = now.Add(time.Minute)
	for i := 0; i < freeze.DefaultUnfreezeBuckets; i++ {
		res := p.Evaluate(st, healthy(now))
		st = res.State
		if res.Transition == freeze.TransitionReleased {
			return // released — done
		}
		now = now.Add(time.Minute)
	}
	res := p.Evaluate(st, healthy(now))
	if res.Transition != freeze.TransitionReleased {
		t.Fatalf("post-bootstrap recovery did not release: %q %+v", res.Transition, res.State)
	}
}

// TestPolicy_SustainedUnscoredRunEscalates: a pair that can never be scored (thin book, no baseline)
// cannot earn a release, so once the slide budget is spent the next unscored expiry escalates to an
// operator instead of holding the last-known-good silently forever; it never releases.
func TestPolicy_SustainedUnscoredRunEscalates(t *testing.T) {
	p := freeze.Policy{}
	st := p.Evaluate(freeze.State{}, firing(t0)).State
	unscored := func(at time.Time) freeze.Signal {
		sig := healthy(at)
		sig.Scored = false
		return sig
	}

	now := t0.Add(freeze.DefaultUncorroboratedInitialHold + time.Second)
	for i := 1; i <= freeze.DefaultMaxExtensions; i++ {
		out := p.Evaluate(st, unscored(now))
		if out.Transition != freeze.TransitionHeldUnscored || out.State.UnscoredSlides != i {
			t.Fatalf("unscored expiry %d: %q slides=%d, want %q slides=%d",
				i, out.Transition, out.State.UnscoredSlides, freeze.TransitionHeldUnscored, i)
		}
		st = out.State
		now = now.Add(freeze.DefaultExtension + time.Second)
	}

	out := p.Evaluate(st, unscored(now))
	if out.Transition != freeze.TransitionEscalated || !out.State.Escalated || !out.Frozen {
		t.Fatalf("unscored expiry past the budget: %q %+v, want a frozen escalation", out.Transition, out)
	}
	if out.State.ExtensionsUsed != 0 {
		t.Errorf("ExtensionsUsed = %d; the escalation must not invent scored extensions", out.State.ExtensionsUsed)
	}
	if !out.State.HoldUntil.Equal(now.Add(freeze.DefaultExtension)) {
		t.Errorf("HoldUntil = %v, want now+extension so the marker keeps sliding", out.State.HoldUntil)
	}

	// Escalated is operator-only: healthy, corroborated buckets do not release it.
	st = out.State
	for i := 0; i < 2*freeze.DefaultUnfreezeBuckets; i++ {
		now = now.Add(time.Minute)
		res := p.Evaluate(st, healthy(now))
		if res.Transition == freeze.TransitionReleased || !res.Frozen {
			t.Fatalf("escalated unscored freeze auto-released on bucket %d", i)
		}
		st = res.State
	}
}

// TestPolicy_RefireAfterOverrideResumesTheLadder: a pair still anomalous after an override resumes its (possibly escalated) ladder, not a fresh first hold.
func TestPolicy_RefireAfterOverrideResumesTheLadder(t *testing.T) {
	p := freeze.Policy{}
	escalated := freeze.State{
		FiredAt:        t0.Add(-3 * time.Hour),
		HoldUntil:      t0.Add(20 * time.Minute),
		ExtensionsUsed: freeze.DefaultMaxExtensions,
		Escalated:      true,
	}
	remembered := escalated.Overridden(t0)
	if remembered.Active() {
		t.Fatalf("the override's memory must not be a live freeze: %+v", remembered)
	}

	at := t0.Add(30 * time.Second)
	out := p.Evaluate(remembered, firing(at))
	if !out.Frozen || out.Transition != freeze.TransitionEscalated {
		t.Fatalf("re-fire after override: Frozen=%v Transition=%q, want frozen and escalated", out.Frozen, out.Transition)
	}
	if !out.State.Escalated || out.State.ExtensionsUsed != freeze.DefaultMaxExtensions {
		t.Errorf("re-fire restarted the ladder: %+v, want escalated with %d extensions used",
			out.State, freeze.DefaultMaxExtensions)
	}
	if out.State.FiredAt != at || out.State.OverriddenAt != t0 {
		t.Errorf("FiredAt=%v OverriddenAt=%v, want %v and %v", out.State.FiredAt, out.State.OverriddenAt, at, t0)
	}
	if got := out.State.HoldUntil.Sub(at); got != freeze.DefaultExtension {
		t.Errorf("escalated hold = %v, want the sliding %v", got, freeze.DefaultExtension)
	}

	mid := freeze.State{FiredAt: t0.Add(-time.Hour), HoldUntil: t0.Add(time.Minute), ExtensionsUsed: 2}
	out = p.Evaluate(mid.Overridden(t0), firing(at))
	if out.Transition != freeze.TransitionFired || out.State.ExtensionsUsed != 2 || out.State.Escalated {
		t.Errorf("mid-ladder re-fire: %q %+v, want fired with 2 extensions used", out.Transition, out.State)
	}

	late := t0.Add(freeze.DefaultOverrideMemory)
	out = p.Evaluate(remembered, firing(late))
	want := freeze.State{FiredAt: late, HoldUntil: late.Add(freeze.DefaultUncorroboratedInitialHold)}
	if out.Transition != freeze.TransitionFired || out.State != want {
		t.Errorf("re-fire after the memory: %q %+v, want a fresh %+v", out.Transition, out.State, want)
	}
}

// lapsedFreeze is an uncorroborated freeze whose first hold ran out `late` before now, with a healthy streak of one.
func lapsedFreeze(p freeze.Policy, late time.Duration) (freeze.State, time.Time) {
	st := p.Evaluate(freeze.State{}, firing(t0)).State
	st.UnfreezeStreak = 1
	return st, st.HoldUntil.Add(late)
}

// An expiry noticed within two minutes is an ordinary expiry: it is judged on its bucket, as before.
func TestPolicy_ExpiryNoticedOnTimeIsJudged(t *testing.T) {
	p := freeze.Policy{}
	st, now := lapsedFreeze(p, 2*time.Minute)
	out := p.Evaluate(st, middling(now))
	if out.Transition != freeze.TransitionExtended || out.State.ExtensionsUsed != 1 || out.State.LapsedSlides != 0 {
		t.Fatalf("expiry noticed 2m late: %q ext=%d lapsed=%d, want extended ext=1 lapsed=0",
			out.Transition, out.State.ExtensionsUsed, out.State.LapsedSlides)
	}
}

// A late expiry that reaches the policy costs no rung and no unscored slide, however late and whatever the first bucket
// after the gap says; it slides once, not once per missed extension. (Whether a long stall reaches the policy at all is
// the marker's lifetime, not the policy's.)
func TestPolicy_LapsedExpirySlidesWithoutClimbing(t *testing.T) {
	p := freeze.Policy{}
	for _, late := range []time.Duration{2*time.Minute + time.Second, 20 * time.Minute, 3 * time.Hour} {
		for name, sig := range map[string]func(time.Time) freeze.Signal{
			"scored unhealthy": middling,
			"unscored":         func(at time.Time) freeze.Signal { s := middling(at); s.Scored = false; return s },
			"still firing":     firing,
		} {
			st, now := lapsedFreeze(p, late)
			out := p.Evaluate(st, sig(now))
			if out.Transition != freeze.TransitionHeldLapsed || !out.Frozen {
				t.Fatalf("%s late, %s: %q frozen=%v, want held_lapsed and frozen", late, name, out.Transition, out.Frozen)
			}
			got := out.State
			if got.ExtensionsUsed != 0 || got.UnscoredSlides != 0 || got.Escalated || got.LapsedSlides != 1 {
				t.Fatalf("%s late, %s: %+v, want only one lapsed slide", late, name, got)
			}
			if !got.HoldUntil.Equal(now.Add(freeze.DefaultExtension)) {
				t.Fatalf("%s late, %s: hold until %v, want now+extension", late, name, got.HoldUntil)
			}
		}
	}
}

// The gap itself never resets the streak: a healthy bucket after the stall still counts toward the release, and the
// release fires as soon as the streak is earned, lapse or not.
func TestPolicy_LapseKeepsTheStreakAndStillReleases(t *testing.T) {
	p := freeze.Policy{}
	st, now := lapsedFreeze(p, 20*time.Minute)
	out := p.Evaluate(st, healthy(now))
	if out.Transition != freeze.TransitionReleased {
		t.Fatalf("healthy bucket completing the streak after a 20m stall: %q, want released", out.Transition)
	}

	st.UnfreezeStreak = 0
	out = p.Evaluate(st, healthy(now))
	if out.Transition != freeze.TransitionHeldLapsed || out.State.UnfreezeStreak != 1 {
		t.Fatalf("first healthy bucket after a stall: %q streak=%d, want held_lapsed streak=1", out.Transition, out.State.UnfreezeStreak)
	}
	out = p.Evaluate(out.State, healthy(now.Add(time.Minute)))
	if out.Transition != freeze.TransitionReleased {
		t.Fatalf("second healthy bucket: %q, want released", out.Transition)
	}
}

// Lapses alone never escalate, but they are bounded: once the budget is spent a late expiry is judged on its bucket, so
// a pair whose every expiry is missed still climbs the ladder and reaches an operator.
func TestPolicy_LapsedSlidesAreBoundedAndNeverEscalate(t *testing.T) {
	p := freeze.Policy{}
	st, now := lapsedFreeze(p, 30*time.Minute)
	for i := 1; i <= freeze.DefaultMaxExtensions; i++ {
		out := p.Evaluate(st, middling(now))
		if out.Transition != freeze.TransitionHeldLapsed || out.State.Escalated || out.State.ExtensionsUsed != 0 {
			t.Fatalf("lapse %d: %q %+v, want held_lapsed with no rung", i, out.Transition, out.State)
		}
		st = out.State
		now = st.HoldUntil.Add(30 * time.Minute)
	}
	for i := 1; i <= freeze.DefaultMaxExtensions; i++ {
		out := p.Evaluate(st, middling(now))
		if out.Transition != freeze.TransitionExtended || out.State.ExtensionsUsed != i {
			t.Fatalf("late expiry %d after the lapse budget: %q ext=%d, want extended ext=%d", i, out.Transition, out.State.ExtensionsUsed, i)
		}
		st = out.State
		now = st.HoldUntil.Add(30 * time.Minute)
	}
	if out := p.Evaluate(st, middling(now)); out.Transition != freeze.TransitionEscalated {
		t.Fatalf("expiry with ladder and lapse budget both spent: %q, want escalated", out.Transition)
	}
}

// An override remembers the lapse budget with the rest of the ladder, and a freeze that resumes it does not get a fresh one.
func TestPolicy_OverrideCarriesLapsedSlides(t *testing.T) {
	p := freeze.Policy{}
	st, now := lapsedFreeze(p, 30*time.Minute)
	st = p.Evaluate(st, middling(now)).State
	resumed := p.Evaluate(st.Overridden(now), firing(now.Add(time.Minute))).State
	if resumed.LapsedSlides != 1 {
		t.Fatalf("resumed ladder LapsedSlides = %d, want 1", resumed.LapsedSlides)
	}
}

// A state written by this binary reads back whole, and one written before the field existed reads as an unspent budget.
func TestState_LapsedSlidesJSON(t *testing.T) {
	in := freeze.State{FiredAt: t0, HoldUntil: t0.Add(time.Hour), LapsedSlides: 3}
	body, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out freeze.State
	if err := json.Unmarshal(body, &out); err != nil || out != in {
		t.Fatalf("round trip = (%+v, %v), want %+v", out, err, in)
	}
	var old freeze.State
	if err := json.Unmarshal([]byte(`{"fired_at":"2026-09-01T00:00:00Z","hold_until":"2026-09-01T01:00:00Z","unscored_slides":2}`), &old); err != nil {
		t.Fatalf("decode a state without the field: %v", err)
	}
	if old.LapsedSlides != 0 || old.UnscoredSlides != 2 {
		t.Fatalf("state without the field = %+v, want LapsedSlides 0 and the rest kept", old)
	}
}
