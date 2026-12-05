package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/Stellar-Index/StellarIndex/internal/accounterasure"
	"github.com/Stellar-Index/StellarIndex/internal/aggregate/anomaly"
	"github.com/Stellar-Index/StellarIndex/internal/aggregate/freeze"
	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/platform"
	"github.com/Stellar-Index/StellarIndex/internal/platform/postgresstore"
	"github.com/Stellar-Index/StellarIndex/internal/storage/timescale"
)

type recordingClearer struct {
	calls     []string
	overrides []string
	err       error
}

func (c *recordingClearer) RecordOverride(_ context.Context, asset, quote canonical.Asset, actor, reason string) error {
	c.overrides = append(c.overrides, asset.String()+"/"+quote.String()+" "+actor+": "+reason)
	return nil
}

func (c *recordingClearer) Clear(_ context.Context, asset, quote canonical.Asset) error {
	c.calls = append(c.calls, asset.String()+"/"+quote.String())
	return c.err
}

type recordingRecoverer struct {
	calls []string
	by    []string
	err   error
}

func (r *recordingRecoverer) MarkRecovered(_ context.Context, asset, quote canonical.Asset, releasedBy string) error {
	r.calls = append(r.calls, asset.String()+"/"+quote.String())
	r.by = append(r.by, releasedBy)
	return r.err
}

func testPair(t *testing.T) (canonical.Asset, canonical.Asset) {
	t.Helper()
	asset, err := canonical.ParseAsset("native")
	if err != nil {
		t.Fatalf("parse native: %v", err)
	}
	quote, err := canonical.ParseAsset("USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN")
	if err != nil {
		t.Fatalf("parse quote: %v", err)
	}
	return asset, quote
}

// TestUnfreezePair_ClearsMarkerAndClosesDurableRow: manual unfreeze (ADR-0019) must do both halves, the Redis marker and the freeze_events row, or the two surfaces disagree.
func TestUnfreezePair_ClearsMarkerAndClosesDurableRow(t *testing.T) {
	asset, quote := testPair(t)
	clearer := &recordingClearer{}
	recoverer := &recordingRecoverer{}

	if err := unfreezePair(context.Background(), &recordingAudit{}, recoverer, clearer, unfreezeRequest{asset: asset, quote: quote, actor: "oncall", reason: "oracle recovered", dryRun: false}); err != nil {
		t.Fatalf("unfreezePair: %v", err)
	}
	want := asset.String() + "/" + quote.String()
	if len(clearer.calls) != 1 || clearer.calls[0] != want {
		t.Errorf("redis marker clear calls = %v, want exactly [%s]", clearer.calls, want)
	}
	if len(recoverer.calls) != 1 || recoverer.calls[0] != want {
		t.Errorf("MarkRecovered calls = %v, want exactly [%s]", recoverer.calls, want)
	}
	if len(recoverer.by) != 1 || recoverer.by[0] != "operator:oncall" {
		t.Errorf("released_by = %v, want exactly [operator:oncall]", recoverer.by)
	}
}

// TestUnfreezePair_MarkerFirstAndNothingElseOnFailure: if the Redis clear fails the pair is still frozen, so the durable row must not be closed.
func TestUnfreezePair_MarkerFirstAndNothingElseOnFailure(t *testing.T) {
	asset, quote := testPair(t)
	clearer := &recordingClearer{err: errors.New("redis: connection refused")}
	recoverer := &recordingRecoverer{}

	err := unfreezePair(context.Background(), &recordingAudit{}, recoverer, clearer, unfreezeRequest{asset: asset, quote: quote, actor: "oncall", reason: "why", dryRun: false})
	if err == nil {
		t.Fatal("a failed Redis clear must fail the run — the pair is still frozen")
	}
	if len(recoverer.calls) != 0 {
		t.Errorf("MarkRecovered must NOT run when the marker clear failed, got %v — that would close the timeline row for a pair the serving path still reports as frozen", recoverer.calls)
	}
	if !strings.Contains(err.Error(), "NOTHING was changed") {
		t.Errorf("the error must tell the operator no state changed, got: %v", err)
	}
}

// TestUnfreezePair_AlreadyClosedRowIsNotAFailure: a row the recovery worker already closed, or a repeat unfreeze, is not an error.
func TestUnfreezePair_AlreadyClosedRowIsNotAFailure(t *testing.T) {
	asset, quote := testPair(t)
	clearer := &recordingClearer{}
	recoverer := &recordingRecoverer{err: timescale.ErrNotFound}

	if err := unfreezePair(context.Background(), &recordingAudit{}, recoverer, clearer, unfreezeRequest{asset: asset, quote: quote, actor: "oncall", reason: "repeat", dryRun: false}); err != nil {
		t.Fatalf("an already-closed freeze_events row must not fail the run: %v", err)
	}
	if len(clearer.calls) != 1 {
		t.Errorf("the marker must still be cleared: %v", clearer.calls)
	}
}

// TestUnfreezePair_DryRunTouchesNothing.
func TestUnfreezePair_DryRunTouchesNothing(t *testing.T) {
	asset, quote := testPair(t)
	clearer := &recordingClearer{}
	recoverer := &recordingRecoverer{}

	if err := unfreezePair(context.Background(), &recordingAudit{}, recoverer, clearer, unfreezeRequest{asset: asset, quote: quote, actor: "oncall", reason: "look only", dryRun: true}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(clearer.calls) != 0 || len(recoverer.calls) != 0 {
		t.Errorf("-dry-run must touch nothing, got clear=%v recover=%v", clearer.calls, recoverer.calls)
	}
}

// TestFreezeUnfreeze_RequiresReasonForAMutation: an unfreeze overrides a safety control on a money surface, so the CLI refuses without a reason before opening Postgres or Redis, like the admin API.
func TestFreezeUnfreeze_RequiresReasonForAMutation(t *testing.T) {
	err := FreezeUnfreeze([]string{
		"-config", "/nonexistent/stellarindex.toml",
		"-asset", "native",
		"-quote", "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN",
	})
	if err == nil {
		t.Fatal("expected a refusal with no -reason")
	}
	if !strings.Contains(err.Error(), "-reason is required") {
		t.Errorf("expected the missing-reason refusal (and BEFORE any config load), got: %v", err)
	}

	// Whitespace is not a reason.
	err = FreezeUnfreeze([]string{
		"-config", "/nonexistent/stellarindex.toml",
		"-asset", "native",
		"-quote", "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN",
		"-reason", "   ",
	})
	if err == nil || !strings.Contains(err.Error(), "-reason is required") {
		t.Errorf("a whitespace-only -reason must be refused, got: %v", err)
	}
}

// TestFreezeUnfreeze_RequiresPairOrList: with neither a pair nor -list the command must not fall back to a default target.
func TestFreezeUnfreeze_RequiresPairOrList(t *testing.T) {
	err := FreezeUnfreeze([]string{"-config", "/nonexistent/stellarindex.toml"})
	if err == nil || !strings.Contains(err.Error(), "-asset and -quote are required") {
		t.Errorf("expected the missing-pair refusal, got: %v", err)
	}
}

// TestFreezeUnfreeze_UnconfiguredRedisIsAnErrorNotAPanic: redis_addr is optional and redisclient.Build returns nil, so the command must report it (before any Postgres connect), not die on a nil Close.
func TestFreezeUnfreeze_UnconfiguredRedisIsAnErrorNotAPanic(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "stellarindex.toml")
	body := "[stellar]\nnetwork = \"pubnet\"\n\n[storage]\npostgres_dsn = \"postgres://u:p@127.0.0.1:1/db?connect_timeout=1\"\nredis_addr = \"\"\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-config", cfgPath, "-list"},
		{"-config", cfgPath, "-asset", "native", "-quote", "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN", "-reason", "test"},
	} {
		err := FreezeUnfreeze(args)
		if err == nil || !strings.Contains(err.Error(), "redis is not configured") {
			t.Errorf("FreezeUnfreeze(%v): want the redis-not-configured refusal, got: %v", args, err)
		}
	}
}

// ─── the operator-override vs aggregator-rehydrate race ─────────

// fakeLadderStore is an in-memory freeze.LadderStore mirroring the SQL in timescale.FreezeEventSink: SaveLadder UPDATEs the
// open row (zero State nulls hold_until); LoadLadder reports absent once closed (recovered_at) or retired (hold_until NULL).
type fakeLadderStore struct {
	states map[string]freeze.State
	closed map[string]bool
}

func newFakeLadderStore() *fakeLadderStore {
	return &fakeLadderStore{states: map[string]freeze.State{}, closed: map[string]bool{}}
}

func (f *fakeLadderStore) key(asset, quote canonical.Asset) string {
	return asset.String() + "|" + quote.String()
}

func (f *fakeLadderStore) SaveLadder(_ context.Context, asset, quote canonical.Asset, st freeze.State) error {
	k := f.key(asset, quote)
	if f.closed[k] {
		return nil // UPDATE ... WHERE recovered_at IS NULL matches nothing
	}
	f.states[k] = st
	return nil
}

func (f *fakeLadderStore) LoadLadder(_ context.Context, asset, quote canonical.Asset) (freeze.State, bool, error) {
	k := f.key(asset, quote)
	if f.closed[k] {
		return freeze.State{}, false, nil
	}
	st, ok := f.states[k]
	if ok && st.HoldUntil.IsZero() { // mirrors `hold_until IS NOT NULL`
		return freeze.State{}, false, nil
	}
	return st, ok, nil
}

// markRecovered is the durable half of the override (recovered_at).
func (f *fakeLadderStore) markRecovered(asset, quote canonical.Asset) {
	f.closed[f.key(asset, quote)] = true
}

// tickProbingRecoverer stands in for MarkRecovered and, before stamping recovered_at, does the read an aggregator tick would do (freeze.Writer.LoadState), which is the race window after Clear.
type tickProbingRecoverer struct {
	aggregator *freeze.Writer
	ladder     *fakeLadderStore
	sawFrozen  bool
	probed     bool
}

func (r *tickProbingRecoverer) MarkRecovered(ctx context.Context, asset, quote canonical.Asset, _ string) error {
	_, present, err := r.aggregator.LoadState(ctx, asset, quote)
	if err != nil {
		return err
	}
	r.probed, r.sawFrozen = true, present
	r.ladder.markRecovered(asset, quote)
	return nil
}

// TestUnfreezePair_OperatorWinsTheRehydrateRace: Clear must retire the durable ladder with the marker (newFreezeWriterForOps), so a tick between unfreeze steps cannot rehydrate the freeze.
func TestUnfreezePair_OperatorWinsTheRehydrateRace(t *testing.T) {
	asset, quote := testPair(t)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	ladder := newFakeLadderStore()

	// The aggregator's writer — always ladder-aware. Its LoadState is the
	// read the racing tick performs.
	aggregator, err := freeze.NewWriter(rdb, 0, freeze.WithLadderStore(ladder, 0))
	if err != nil {
		t.Fatalf("aggregator writer: %v", err)
	}

	// A pair that spent the whole ADR-0019 ladder and escalated: the exact
	// case that "stays active until manual unfreeze", i.e. the only reason
	// this subcommand exists.
	now := time.Now().UTC()
	escalated := freeze.State{
		FiredAt:        now.Add(-2*time.Hour - 5*time.Minute),
		HoldUntil:      now.Add(25 * time.Minute),
		ExtensionsUsed: freeze.DefaultMaxExtensions,
		Escalated:      true,
		Corroborated:   true,
	}
	if err := aggregator.MarkHold(context.Background(), asset, quote, "0.87",
		anomaly.Decision{Action: anomaly.ActionFreeze, Reason: "phase2:3_signal_AND"},
		escalated, 30*time.Minute); err != nil {
		t.Fatalf("MarkHold: %v", err)
	}
	if _, present, err := aggregator.LoadState(context.Background(), asset, quote); err != nil || !present {
		t.Fatalf("precondition: the pair must start frozen (present=%v, err=%v)", present, err)
	}

	// The operator's writer, built exactly as FreezeUnfreeze() builds it.
	opsWriter, err := newFreezeWriterForOps(rdb, ladder)
	if err != nil {
		t.Fatalf("newFreezeWriterForOps: %v", err)
	}
	recoverer := &tickProbingRecoverer{aggregator: aggregator, ladder: ladder}

	if err := unfreezePair(context.Background(), &recordingAudit{}, recoverer, opsWriter, unfreezeRequest{
		asset: asset, quote: quote, actor: "oncall", reason: "oracle recovered, verified by hand",
	}); err != nil {
		t.Fatalf("unfreezePair: %v", err)
	}

	if !recoverer.probed {
		t.Fatal("MarkRecovered never ran — the race window was never reached")
	}
	if recoverer.sawFrozen {
		t.Error("a concurrent aggregator tick would still see this pair as FROZEN between Clear and " +
			"MarkRecovered: it rehydrates the escalated ladder from the durable row, re-writes the marker, " +
			"and the operator's unfreeze is silently undone")
	}

	// End state: both authorities agree the freeze is over.
	if _, present, err := aggregator.LoadState(context.Background(), asset, quote); err != nil || present {
		t.Errorf("after the unfreeze the pair still reads frozen (present=%v, err=%v)", present, err)
	}
	// The aggregator must be able to count this release as an operator one.
	if recorded, err := aggregator.OverrideRecorded(context.Background(), asset, quote); err != nil || !recorded {
		t.Errorf("no override tombstone after the unfreeze (recorded=%v, err=%v): the aggregator "+
			"cannot tell this release from a lapse", recorded, err)
	}
}

// TestUnfreezePair_AuditsWhoAndWhyBeforeTheServingPathChanges: an audit_log row naming actor and reason must land before anything changes; with no row, nothing changes.
func TestUnfreezePair_AuditsWhoAndWhyBeforeTheServingPathChanges(t *testing.T) {
	asset, quote := testPair(t)
	audit := &recordingAudit{}
	clearer := &recordingClearer{}
	req := unfreezeRequest{asset: asset, quote: quote, actor: "alice", reason: "oracle recovered"}

	if err := unfreezePair(context.Background(), audit, &recordingRecoverer{}, clearer, req); err != nil {
		t.Fatalf("unfreezePair: %v", err)
	}
	if len(audit.entries) != 1 {
		t.Fatalf("audit_log rows = %d, want 1", len(audit.entries))
	}
	e := audit.entries[0]
	target := asset.String() + "/" + quote.String()
	if e.Action != "freeze.unfreeze" || e.ActorKind != platform.ActorStaff || e.TargetKind != "freeze_pair" || e.TargetID != target {
		t.Errorf("audit row = %s/%s/%s/%s, want freeze.unfreeze/staff/freeze_pair/%s",
			e.Action, e.ActorKind, e.TargetKind, e.TargetID, target)
	}
	var meta map[string]any
	if err := json.Unmarshal(e.Metadata, &meta); err != nil || meta["actor"] != "alice" || meta["reason"] != "oracle recovered" {
		t.Errorf("audit metadata = %s (err %v), want actor alice and the reason", e.Metadata, err)
	}
	if want := target + " alice: oracle recovered"; len(clearer.overrides) != 1 || clearer.overrides[0] != want {
		t.Errorf("override tombstones = %v, want [%s]", clearer.overrides, want)
	}

	failing := &recordingAudit{err: errors.New("postgres: connection refused")}
	clearer, recoverer := &recordingClearer{}, &recordingRecoverer{}
	err := unfreezePair(context.Background(), failing, recoverer, clearer, req)
	if err == nil || !strings.Contains(err.Error(), "NOTHING was changed") {
		t.Fatalf("an unaudited unfreeze must be refused with nothing changed, got: %v", err)
	}
	if len(clearer.calls)+len(clearer.overrides)+len(recoverer.calls) != 0 {
		t.Errorf("state changed without an audit row: clear=%v override=%v recover=%v",
			clearer.calls, clearer.overrides, recoverer.calls)
	}
}

// TestNewFreezeWriterForOps_ReadsTheDurableLadder: -list's ladder column must survive a Redis flush instead of printing EXTS 0 / ESCALATED false for an evaporated marker.
func TestNewFreezeWriterForOps_ReadsTheDurableLadder(t *testing.T) {
	asset, quote := testPair(t)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	ladder := newFakeLadderStore()
	now := time.Now().UTC()
	want := freeze.State{
		FiredAt:        now.Add(-3 * time.Hour),
		HoldUntil:      now.Add(20 * time.Minute),
		ExtensionsUsed: freeze.DefaultMaxExtensions,
		Escalated:      true,
	}
	if err := ladder.SaveLadder(context.Background(), asset, quote, want); err != nil {
		t.Fatalf("SaveLadder: %v", err)
	}
	mr.FlushAll() // Redis lost the marker; the durable row is untouched.

	writer, err := newFreezeWriterForOps(rdb, ladder)
	if err != nil {
		t.Fatalf("newFreezeWriterForOps: %v", err)
	}
	got, present, err := writer.LoadState(context.Background(), asset, quote)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if !present {
		t.Fatal("-list would report MARKER GONE with a zero ladder after a Redis flush")
	}
	if !got.Escalated || got.ExtensionsUsed != freeze.DefaultMaxExtensions {
		t.Errorf("ladder = {escalated:%v exts:%d}, want {escalated:true exts:%d}",
			got.Escalated, got.ExtensionsUsed, freeze.DefaultMaxExtensions)
	}
}

// TestListOpenFreezes_DistinguishesRehydratedFromGone: the STATE column must tell a lost marker with a held ladder apart from GONE and from a live marker, since LoadState falls back to the ladder.
func TestListOpenFreezes_DistinguishesRehydratedFromGone(t *testing.T) {
	asset, quote := testPair(t)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	ladder := newFakeLadderStore()
	writer, err := newFreezeWriterForOps(rdb, ladder)
	if err != nil {
		t.Fatalf("newFreezeWriterForOps: %v", err)
	}
	looker, err := freeze.NewLooker(rdb)
	if err != nil {
		t.Fatalf("NewLooker: %v", err)
	}
	lister := &fakeOpenLister{pairs: []freeze.OpenFreezePair{{Asset: asset, Quote: quote}}}

	now := time.Now().UTC()
	escalated := freeze.State{
		FiredAt:        now.Add(-2*time.Hour - 5*time.Minute),
		HoldUntil:      now.Add(25 * time.Minute),
		ExtensionsUsed: freeze.DefaultMaxExtensions,
		Escalated:      true,
	}
	if err := writer.MarkHold(context.Background(), asset, quote, "0.87",
		anomaly.Decision{Action: anomaly.ActionFreeze}, escalated, 30*time.Minute); err != nil {
		t.Fatalf("MarkHold: %v", err)
	}

	// Marker present → live.
	if out := captureStdout(t, func() {
		if err := listOpenFreezes(context.Background(), lister, writer, looker); err != nil {
			t.Fatalf("listOpenFreezes: %v", err)
		}
	}); !strings.Contains(out, "live") || strings.Contains(out, "rehydrated") {
		t.Errorf("with the marker present the STATE column should be `live`, got:\n%s", out)
	}

	// Redis flushed, ladder still holding → rehydrated (NOT GONE, NOT live).
	mr.FlushAll()
	out := captureStdout(t, func() {
		if err := listOpenFreezes(context.Background(), lister, writer, looker); err != nil {
			t.Fatalf("listOpenFreezes: %v", err)
		}
	})
	if !strings.Contains(out, "rehydrated") {
		t.Errorf("a flushed marker with a live durable ladder must print `rehydrated`, got:\n%s", out)
	}
	if strings.Contains(out, "GONE") {
		t.Errorf("printed GONE for a pair that is still frozen to every API caller:\n%s", out)
	}
	// The ladder itself must still be reported truthfully.
	if !strings.Contains(out, "true") {
		t.Errorf("ESCALATED column lost after the flush:\n%s", out)
	}

	// Ladder retired as well → GONE.
	if err := writer.Clear(context.Background(), asset, quote); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if out := captureStdout(t, func() {
		if err := listOpenFreezes(context.Background(), lister, writer, looker); err != nil {
			t.Fatalf("listOpenFreezes: %v", err)
		}
	}); !strings.Contains(out, "GONE") {
		t.Errorf("with neither authority holding it the STATE column should be `GONE`, got:\n%s", out)
	}
}

// fakeOpenLister is the -list source.
type fakeOpenLister struct{ pairs []freeze.OpenFreezePair }

func (l *fakeOpenLister) ListOpen(context.Context) ([]freeze.OpenFreezePair, error) {
	return l.pairs, nil
}

// captureStdout runs fn with os.Stdout redirected to a pipe and returns what
// it wrote. listOpenFreezes prints the table to stdout by design (it is an
// operator report), so asserting on it means asserting on the pipe.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	fn()
	_ = w.Close()
	os.Stdout = orig
	return <-done
}

// recordingAudit is the in-memory keys.AuditSink the freeze-unfreeze tests use.
type recordingAudit struct {
	entries []platform.AuditEntry
	err     error
}

func (r *recordingAudit) Append(_ context.Context, e platform.AuditEntry) error {
	if r.err != nil {
		return r.err
	}
	r.entries = append(r.entries, e)
	return nil
}

type fakeAccountEraser struct {
	erased     []uuid.UUID
	actor      platform.ActorKind
	finish     []string
	planned    []uuid.UUID
	erasedSlug bool
}

func (f *fakeAccountEraser) Erase(_ context.Context, id uuid.UUID, actor platform.ActorKind) (accounterasure.Report, error) {
	f.erased, f.actor = append(f.erased, id), actor
	return accounterasure.Report{Counts: postgresstore.ErasureCounts{Users: 2}}, nil
}

func (f *fakeAccountEraser) FinishBySlug(_ context.Context, slug string) (accounterasure.Report, error) {
	f.finish = append(f.finish, slug)
	return accounterasure.Report{}, nil
}

func (f *fakeAccountEraser) PlanErasure(_ context.Context, id uuid.UUID) (postgresstore.ErasurePlan, error) {
	f.planned = append(f.planned, id)
	return postgresstore.ErasurePlan{AccountID: id, Emails: []string{"owner@acme.example"}, UserIDs: []uuid.UUID{uuid.New()}}, nil
}

func (f *fakeAccountEraser) SlugErased(context.Context, string) (bool, error) {
	return f.erasedSlug, nil
}

// TestAccountErase_DryRunWritesNothingAndPrintsNoAddress: the default pass only plans and never prints an email.
func TestAccountErase_DryRunWritesNothingAndPrintsNoAddress(t *testing.T) {
	f := &fakeAccountEraser{}
	var out bytes.Buffer
	id := uuid.New()
	if err := runAccountEraseWith(context.Background(), &out, f, f, id, "", true); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(f.erased) != 0 || len(f.planned) != 1 {
		t.Errorf("dry run erased %d / planned %d, want 0 / 1", len(f.erased), len(f.planned))
	}
	if strings.Contains(out.String(), "@") {
		t.Errorf("output carries an address: %s", out.String())
	}
}

// TestAccountErase_WriteErasesAsStaff: an operator erasure is recorded as a staff action.
func TestAccountErase_WriteErasesAsStaff(t *testing.T) {
	f := &fakeAccountEraser{}
	var out bytes.Buffer
	id := uuid.New()
	if err := runAccountEraseWith(context.Background(), &out, f, f, id, "", false); err != nil {
		t.Fatalf("erase: %v", err)
	}
	if len(f.erased) != 1 || f.erased[0] != id || f.actor != platform.ActorStaff {
		t.Errorf("erased %v as %q, want %s as staff", f.erased, f.actor, id)
	}
}

// TestAccountErase_FinishDryRunRefusesALiveSlug: the dry run says what -write would refuse.
func TestAccountErase_FinishDryRunRefusesALiveSlug(t *testing.T) {
	f := &fakeAccountEraser{}
	if err := runAccountEraseWith(context.Background(), &bytes.Buffer{}, f, f, uuid.Nil, "acme", true); err == nil {
		t.Error("dry-run -finish-slug accepted a slug that was never erased")
	}
	f.erasedSlug = true
	if err := runAccountEraseWith(context.Background(), &bytes.Buffer{}, f, f, uuid.Nil, "acme", false); err != nil || len(f.finish) != 1 {
		t.Errorf("finish = %v, calls %v; want one FinishBySlug", err, f.finish)
	}
}

// TestAccountErase_FlagValidation — exactly one target.
func TestAccountErase_FlagValidation(t *testing.T) {
	for _, args := range [][]string{
		{"-config", "x.toml"},
		{"-config", "x.toml", "-account-id", uuid.NewString(), "-finish-slug", "a"},
		{"-config", "x.toml", "-account-id", "not-a-uuid"},
	} {
		if err := Erase(args); err == nil {
			t.Errorf("Erase(%v) accepted", args)
		}
	}
}

type fixedLister struct {
	open []freeze.OpenFreezePair
	err  error
}

func (l fixedLister) ListOpen(context.Context) ([]freeze.OpenFreezePair, error) { return l.open, l.err }

// pairFailingRecoverer fails MarkRecovered for one pair only.
type pairFailingRecoverer struct {
	recordingRecoverer
	failFor string
}

func (r *pairFailingRecoverer) MarkRecovered(ctx context.Context, asset, quote canonical.Asset, releasedBy string) error {
	_ = r.recordingRecoverer.MarkRecovered(ctx, asset, quote, releasedBy)
	if asset.String()+"/"+quote.String() == r.failFor {
		return errors.New("postgres: connection reset")
	}
	return nil
}

// -all lifts every open freeze with its own audit row and override record; one pair failing does not stop the others, and the run still fails.
func TestUnfreezeAll_LiftsEveryOpenFreezeAndReportsTheFailures(t *testing.T) {
	asset, quote := testPair(t)
	open := []freeze.OpenFreezePair{{Asset: asset, Quote: quote}, {Asset: quote, Quote: asset}, {Asset: asset, Quote: asset}}
	failing := open[1].Asset.String() + "/" + open[1].Quote.String()
	clearer := &recordingClearer{}
	recoverer := &pairFailingRecoverer{failFor: failing}
	audit := &recordingAudit{}

	err := unfreezeAll(context.Background(), audit, fixedLister{open: open}, recoverer, clearer,
		unfreezeRequest{actor: "oncall", reason: "feed verified by hand"})
	if err == nil || !strings.Contains(err.Error(), failing) {
		t.Fatalf("err = %v, want a failure naming %s", err, failing)
	}
	if len(clearer.calls) != 3 || len(clearer.overrides) != 3 || len(recoverer.calls) != 3 {
		t.Errorf("clears = %d, override records = %d, row closes = %d; want 3 each: a failed pair must not stop the rest",
			len(clearer.calls), len(clearer.overrides), len(recoverer.calls))
	}
	if got := len(audit.entries); got != 3 {
		t.Errorf("audit rows = %d, want one per pair (3)", got)
	}
}

func TestUnfreezeAll_ListFailureChangesNothing(t *testing.T) {
	clearer := &recordingClearer{}
	err := unfreezeAll(context.Background(), &recordingAudit{}, fixedLister{err: errors.New("postgres: down")},
		&recordingRecoverer{}, clearer, unfreezeRequest{actor: "oncall", reason: "why"})
	if err == nil || !strings.Contains(err.Error(), "NOTHING was changed") {
		t.Fatalf("err = %v, want a refusal saying nothing changed", err)
	}
	if len(clearer.calls)+len(clearer.overrides) != 0 {
		t.Errorf("the serving path was touched after a failed list: %v %v", clearer.calls, clearer.overrides)
	}
}

func TestUnfreezeAll_DryRunTouchesNothing(t *testing.T) {
	asset, quote := testPair(t)
	clearer := &recordingClearer{}
	audit := &recordingAudit{}
	if err := unfreezeAll(context.Background(), audit, fixedLister{open: []freeze.OpenFreezePair{{Asset: asset, Quote: quote}}},
		&recordingRecoverer{}, clearer, unfreezeRequest{actor: "oncall", reason: "why", dryRun: true}); err != nil {
		t.Fatalf("unfreezeAll: %v", err)
	}
	if len(clearer.calls)+len(clearer.overrides)+len(audit.entries) != 0 {
		t.Error("a dry run wrote something")
	}
}

// The database-down path records who and why in the override record, then clears the marker; a failed clear says nothing changed.
func TestUnfreezePairRedisOnly_RecordsTheOverrideThenClears(t *testing.T) {
	asset, quote := testPair(t)
	clearer := &recordingClearer{}
	if err := unfreezePairRedisOnly(context.Background(), clearer,
		unfreezeRequest{asset: asset, quote: quote, actor: "oncall", reason: "database down, feed verified"}); err != nil {
		t.Fatalf("unfreezePairRedisOnly: %v", err)
	}
	want := asset.String() + "/" + quote.String()
	if len(clearer.overrides) != 1 || clearer.overrides[0] != want+" oncall: database down, feed verified" {
		t.Errorf("override records = %v, want one carrying the actor and reason", clearer.overrides)
	}
	if len(clearer.calls) != 1 || clearer.calls[0] != want {
		t.Errorf("marker clears = %v, want [%s]", clearer.calls, want)
	}

	failing := &recordingClearer{err: errors.New("redis: connection refused")}
	err := unfreezePairRedisOnly(context.Background(), failing, unfreezeRequest{asset: asset, quote: quote, actor: "oncall", reason: "why"})
	if err == nil || !strings.Contains(err.Error(), "NOTHING was changed on the serving path") {
		t.Errorf("err = %v, want a failure saying the serving path is unchanged", err)
	}

	dry := &recordingClearer{}
	if err := unfreezePairRedisOnly(context.Background(), dry,
		unfreezeRequest{asset: asset, quote: quote, actor: "oncall", reason: "why", dryRun: true}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(dry.calls)+len(dry.overrides) != 0 {
		t.Error("a dry run wrote something")
	}
}

func TestFreezeUnfreeze_BulkAndRedisOnlyFlagRules(t *testing.T) {
	const usdc = "USDC-GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"all with a pair", []string{"-all", "-asset", "native", "-quote", usdc, "-reason", "why"}, "-all takes no -asset/-quote"},
		{"all with list", []string{"-all", "-list"}, "-all takes no -asset/-quote"},
		{"all with redis-only", []string{"-all", "-redis-only", "-reason", "why"}, "-all takes no -asset/-quote"},
		{"all without a reason", []string{"-all"}, "-reason is required"},
		{"redis-only list", []string{"-redis-only", "-list"}, "-redis-only cannot list"},
		{"redis-only without a pair", []string{"-redis-only", "-reason", "why"}, "-asset and -quote are required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := FreezeUnfreeze(append([]string{"-config", "/nonexistent/stellarindex.toml"}, tc.args...))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}
