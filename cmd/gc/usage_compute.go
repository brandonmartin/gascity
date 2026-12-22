package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/usage"
	"github.com/gastownhall/gascity/internal/worker"
)

// usageComputeEmittedAtKey marks the awake interval (by its awake_started_at
// value) whose compute Fact has already been recorded, so a later tick does
// not re-emit it. A new awake interval has a new awake_started_at, so emission
// across intervals is allowed.
const usageComputeEmittedAtKey = "usage_compute_emitted_at"

// usageModelSweptAtKey marks the awake interval (by its awake_started_at value)
// whose model-usage sweep has settled — recorded independently of the compute
// marker so a transient sweep miss (transcript not yet flushed, extraction tear,
// or sink failure) retries on the next tick instead of being permanently lost
// with the compute fact. Once stamped, the sweep is not re-run for the interval.
// Non-gc-prefixed to match its sibling usageComputeEmittedAtKey (both are
// session-interval accounting markers, not domain metadata).
const usageModelSweptAtKey = "usage_model_swept_at"

// liveModelSweepMinInterval floors per-session transcript discovery and tail
// reads across background usage passes, independently of the controller's
// tick cadence. The cursor-guarded sweep bills the whole pending batch on its
// next attempt; terminal intervals have their own persisted settle markers.
const liveModelSweepMinInterval = 30 * time.Second

// closedIntervalSweepGiveUp bounds how long a closed interval's unsettled
// model-usage sweep is retried past usage_closed_at: the first attempt at or
// after the deadline commits the compute fact and clears the close markers
// even when the sweep has still not settled, so a transcript that never
// resolves cannot keep the row listed forever.
const closedIntervalSweepGiveUp = 15 * time.Minute

// closedUsageListLimit caps the closed-session List one pass settles, oldest
// first, so a backlog of rows marked while the controller was down drains over
// passes instead of in one.
const closedUsageListLimit = 64

// isComputeTerminalState reports whether a session state marks the end of an
// awake interval, at which a compute fact should be emitted. It covers every
// non-running lifecycle endpoint the controller's open-bead scan can observe:
// idle-sleep (asleep), controller drain (drained), retirement (archived),
// operator suspend (suspended), and crash-loop quarantine (quarantined). A
// session closed directly from active never passes through one of these open
// states; its close marker routes the interval to settleClosedInterval.
func isComputeTerminalState(state string) bool {
	switch session.State(strings.TrimSpace(state)) {
	case session.StateAsleep, session.StateDrained, session.StateArchived,
		session.StateSuspended, session.StateQuarantined:
		return true
	}
	return false
}

// isLiveModelSweepState reports whether a session is currently awake and may
// still append model invocations to its transcript. It is deliberately
// disjoint from isComputeTerminalState.
func isLiveModelSweepState(state string) bool {
	switch session.State(strings.TrimSpace(state)) {
	case session.StateActive, session.StateAwake:
		return true
	}
	return false
}

// emitComputeFactForBead records one compute Fact for a session bead's
// completed awake interval, exactly once per awake_started_at epoch. Returns
// true when a fact was recorded. It is a no-op when the sink is discard/nil,
// when there is no awake_started_at (the session never confirmed a start), or
// when the interval was already recorded. Sink and marker write failures are
// reported through logf (when non-nil) rather than dropped silently.
//
// commit governs the interval-accounting side effects, decoupled from the fact
// write so the model-usage sweep can retry across ticks: when commit is true the
// usage_compute_emitted_at marker is stamped (closing the interval to further
// Gets); when false the fact is still recorded but the interval stays open, so a
// caller that has not yet settled the model sweep leaves the session a candidate
// for the next tick. Re-recording the fact on a later tick is collapsed by
// ComputeIdempotencyKey at read time.
//
// SessionID is stamped from bead.ID so compute facts carry the same session
// bead join key as model facts.
//
// wall_seconds is measured from awake_started_at to session.UsageIntervalEnd:
// the close a usage close marker records, else slept_at when present (the
// graceful-sleep end), else now (best-effort for other terminal transitions).
//
// RunID is resolved from the session bead's own run chain (workflow_id ||
// molecule_id || gc.root_bead_id-or-self || bead id). Per-work-bead attribution
// is deferred until a dispatch/claim writer exists, so pooled sessions roll up
// per-session for now (see engdocs/design/usage-facts-v0.md).
func emitComputeFactForBead(ctx context.Context, sink usage.Sink, store beads.SessionStore, bead beads.Bead, runtimeKind, city string, now time.Time, logf func(string, ...any), commit bool) bool {
	if ctx.Err() != nil || sink == nil || sink == usage.Discard || beads.IsNilStore(store) {
		return false
	}
	meta := bead.Metadata
	if meta == nil {
		return false
	}
	startRaw := strings.TrimSpace(meta["awake_started_at"])
	if startRaw == "" {
		return false
	}
	if strings.TrimSpace(meta[usageComputeEmittedAtKey]) == startRaw {
		return false // already emitted this interval
	}
	startedAt, err := time.Parse(time.RFC3339, startRaw)
	if err != nil {
		return false
	}
	// The interval ends at the session's close when a close marked it, else at
	// the recorded sleep time when that falls after this interval's start.
	// slept_at is refreshed by both SleepPatch and AcknowledgeDrainPatch, so for a
	// drained session the end is the drain-ack time rather than the reconcile
	// tick's now, and the After guard rejects a slept_at carried over from a PRIOR
	// awake interval (archive and quarantine exits don't refresh it). Otherwise
	// use now.
	end := session.UsageIntervalEnd(meta, startedAt, now)
	wall := end.Sub(startedAt).Seconds()
	if wall < 0 {
		wall = 0
	}
	runID := beadmeta.ResolveRunID(bead.Metadata, bead.ID, "")
	fact := usage.Fact{
		RunID: runID,
		// The reconcile snapshot hands us the session bead directly, so bead.ID IS
		// the session bead id — the same value RunID resolution and the idempotency
		// key already consume below. Stamp it so compute facts carry the session
		// join key symmetrically with model facts (a session-keyed cost rollup must
		// union both Kinds; an unset SessionID here would silently drop compute/wall
		// cost from the join).
		SessionID:      strings.TrimSpace(bead.ID),
		Worker:         strings.TrimSpace(meta["session_name"]),
		City:           city,
		Kind:           usage.KindCompute,
		Runtime:        runtimeKind,
		WallSeconds:    wall,
		UpstreamReqID:  bead.ID + ":" + startRaw,
		At:             now.UnixMilli(),
		IdempotencyKey: usage.ComputeIdempotencyKey(runID, bead.ID, startRaw),
	}
	if err := sink.Record(ctx, fact); err != nil {
		// Surface the failure instead of dropping it silently; leave the marker
		// unset so a later tick retries. The durable LocalSink's read-time dedup
		// by IdempotencyKey backstops a partial double-emit.
		if logf != nil {
			logf("usage: recording compute fact for session %s failed; will retry next tick: %v", bead.ID, err)
		}
		return false
	}
	if !commit {
		// The fact is durably recorded, but the interval is intentionally left open
		// (marker unset) so the model-usage sweep retries on a later tick. The
		// re-recorded fact is collapsed by IdempotencyKey.
		return true
	}
	if !usageMarkersCurrent(ctx, store, bead, logf) {
		return true // recorded, but a newer interval must keep its own markers
	}
	// Single-key marker → atomic on every store impl.
	if err := store.SetMetadata(bead.ID, usageComputeEmittedAtKey, startRaw); err != nil {
		// The fact is durably recorded; a missed marker only risks a re-emit that
		// IdempotencyKey collapses at read time. Still surface it.
		if logf != nil {
			logf("usage: marking compute fact emitted for session %s failed; may re-emit (deduped by idempotency key): %v", bead.ID, err)
		}
	}
	return true
}

// computeFactGetCandidate reports whether a session is worth a per-session store Get for
// a compute Fact, decided purely from its Info projection — BEFORE any Get. A session
// qualifies only when it is in a compute-terminal state, has an awake interval to account
// (awake_started_at set), and that interval is not already recorded
// (usage_compute_emitted_at != awake_started_at). This is the same short-circuit
// emitComputeFactForBead applies AFTER the Get, hoisted onto Info so a parked (idle/
// asleep) session whose interval is already accounted costs zero Gets — the common steady
// state. It is the pure, testable gate behind emitDueComputeFacts's per-session Get.
func computeFactGetCandidate(info session.Info) bool {
	if !isComputeTerminalState(info.MetadataState) {
		return false
	}
	start := strings.TrimSpace(info.AwakeStartedAt)
	if start == "" {
		return false
	}
	return strings.TrimSpace(info.UsageComputeEmittedAt) != start
}

// liveModelSweepCandidate reports whether an open snapshot row is worth
// loading for an incremental transcript sweep. Unlike terminal compute
// accounting, a live session remains a candidate every tick; the persisted
// invocation cursor makes repeated sweeps idempotent.
func liveModelSweepCandidate(info session.Info) bool {
	return isLiveModelSweepState(info.MetadataState) &&
		strings.TrimSpace(info.AwakeStartedAt) != ""
}

// usageAccountingInputs binds one pass to the config/provider and store handles
// seen at launch. Its factory and trace closures never read cr.cfg or cr.sp:
// reload publishes replacements while a pass is still reading transcripts.
type usageAccountingInputs struct {
	store       beads.SessionStore
	sink        usage.Sink
	now         time.Time
	runtimeKind string
	factory     func() (*worker.Factory, error)
	trace       func() *sessionReconcilerTraceCycle
}

func (cr *CityRuntime) captureUsageAccountingInputs() *usageAccountingInputs {
	if cr.cs == nil {
		return nil
	}
	sink := cr.cs.UsageSink()
	if sink == nil || sink == usage.Discard {
		return nil
	}
	store := cr.sessionsBeadStore()
	if beads.IsNilStore(store) {
		return nil
	}
	cfg, sp := cr.serviceProviderSnapshot()
	runtimeKind := ""
	if cfg != nil {
		runtimeKind = cfg.Session.Provider
		if runtimeKind == "" {
			runtimeKind = sessionProviderRuntimeDefault
		}
	}
	// Capture handles now, but leave suspension-file and attribution reads
	// lazy on the background pass. Nothing in that resolver reads cr.cfg.
	bindings, refused := residencyBindingsFromRoutes(cr.storageRoutes)
	work := cr.cityBeadStore()
	rigs := cr.rigBeadStores() // residency:allow — captured constructor input to assembleResidencyTopology, not a residency answer
	topo := assembleResidencyTopology(cfg, work, nil, bindings, refused)
	var topologyOnce sync.Once
	resolve := func(id string) (beads.Bead, error) {
		topologyOnce.Do(func() {
			serving := rigs
			if cfg != nil {
				serving = servingRigStores(cfg, rigs, buildSuspendedRigPathsForCity(cfg, cr.cityPath))
			}
			topo = assembleResidencyTopology(cfg, work, serving, bindings, refused)
		})
		return byIDBeadForTopology(topo, id)
	}
	memo := cr.formulaMemo()
	tracer := cr.trace
	return &usageAccountingInputs{
		store: store, sink: sink, now: cr.usageClock().UTC(), runtimeKind: runtimeKind,
		factory: func() (*worker.Factory, error) {
			if cfg == nil {
				return nil, nil
			}
			return workerFactoryWithAttribution(cr.cityPath, store, sp, cfg, nil, resolve, memo)
		},
		trace: func() *sessionReconcilerTraceCycle {
			return tracer.beginCycle(sessionReconcilerTraceCycleInfo{TickTrigger: "usage", TriggerDetail: "accounting", CityPath: cr.cityPath}, cfg, nil)
		},
	}
}

// startUsageAccounting starts at most one background pass. A busy pass is
// joined, never queued: the next tick after it finishes supplies a fresh
// snapshot. Only the scalar candidate projection is copied; no background
// goroutine retains the tick's mutable snapshot slice.
func (cr *CityRuntime) startUsageAccounting(ctx context.Context, sessions []session.Info, bootReconcile bool) <-chan struct{} {
	cr.usagePassMu.Lock()
	defer cr.usagePassMu.Unlock()
	if cr.usagePassStopped || ctx.Err() != nil {
		return nil
	}
	if cr.usagePassDone != nil {
		select {
		case <-cr.usagePassDone:
		default:
			return cr.usagePassDone
		}
	}
	inputs := cr.captureUsageAccountingInputs()
	if inputs == nil {
		return nil
	}
	rows := make([]session.Info, len(sessions))
	for i, row := range sessions {
		rows[i] = session.Info{
			ID: row.ID, MetadataState: row.MetadataState, AwakeStartedAt: row.AwakeStartedAt,
			UsageComputeEmittedAt: row.UsageComputeEmittedAt, UsageClosePending: row.UsageClosePending,
		}
	}
	passCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	cr.usagePassDone, cr.usagePassCancel = done, cancel
	go func() {
		defer close(done)
		defer cancel()
		cr.safeTick(func() { cr.emitUsageAccounting(passCtx, rows, bootReconcile, inputs) }, "usage-accounting")
	}()
	return done
}

// stopUsageAccounting fences future launches and joins the current pass before
// shutdown closes its trace sink or stores. Store/file I/O has no context, so
// cancellation takes effect between those operations, not by abandoning them.
func (cr *CityRuntime) stopUsageAccounting() {
	cr.usagePassMu.Lock()
	cr.usagePassStopped = true
	done, cancel := cr.usagePassDone, cr.usagePassCancel
	if cancel != nil {
		cancel()
	}
	cr.usagePassMu.Unlock()
	if done != nil {
		<-done
	}
}

type usageAccountingCounts struct {
	candidates int
	liveSweeps int
	terminal   int
	closed     int
}

// emitDueComputeFacts drives a usage pass synchronously for direct callers.
// Controller tick paths use startUsageAccounting instead.
func (cr *CityRuntime) emitDueComputeFacts(ctx context.Context, sessions []session.Info, bootReconcile bool) {
	if inputs := cr.captureUsageAccountingInputs(); inputs != nil {
		cr.emitUsageAccounting(ctx, sessions, bootReconcile, inputs)
	}
}

// emitUsageAccounting accounts terminal intervals and sweeps live transcripts
// using the tick's candidate projection and fresh edge reads. Boot passes keep
// their terminal-only exclusions; closed intervals settle on steady passes.
func (cr *CityRuntime) emitUsageAccounting(ctx context.Context, sessions []session.Info, bootReconcile bool, inputs *usageAccountingInputs) {
	sessionsStore, sink, now, runtimeKind := inputs.store, inputs.sink, inputs.now, inputs.runtimeKind
	store := sessionsStore
	started := time.Now()
	trace := inputs.trace()
	var counts usageAccountingCounts
	defer func() {
		outcome, completion := TraceOutcomeComplete, TraceCompletionCompleted
		if ctx.Err() != nil {
			outcome, completion = TraceOutcomeCanceled, TraceCompletionAborted
		}
		trace.RecordControllerOperation(TraceSiteControllerTickPhase, TraceReasonRetained, outcome,
			"bead_reconcile.emit_due_compute_facts", time.Since(started), map[string]any{
				"candidate_count": counts.candidates, "live_sweep_count": counts.liveSweeps,
				"terminal_count": counts.terminal, "closed_count": counts.closed, "boot_reconcile": bootReconcile,
			})
		trace.end(completion, traceRecordPayload{"phase": "usage"})
	}()
	// Throttle sink-failure noise: a persistently broken sink would otherwise log
	// once per terminal bead per tick. One line per tick is enough signal that
	// the sink is failing without flooding the controller log.
	logged := false
	logf := func(format string, args ...any) {
		if logged || cr.stderr == nil {
			return
		}
		logged = true
		fmt.Fprintf(cr.stderr, format+"\n", args...) //nolint:errcheck // best-effort stderr
	}
	// Lazily built worker factory for the end-of-interval model-usage sweep. It is
	// constructed at most once per pass, and only when a terminal session actually
	// needs it, so a steady fleet of parked sessions builds nothing. A build
	// failure (or nil cfg) degrades to compute-only accounting for this pass.
	var (
		sweepFactory      *worker.Factory
		sweepFactoryTried bool
	)
	modelSweepFactory := func() *worker.Factory {
		if sweepFactoryTried {
			return sweepFactory
		}
		sweepFactoryTried = true
		if ctx.Err() != nil {
			return nil
		}
		f, ferr := inputs.factory()
		if ferr != nil {
			logf("usage: building worker factory for model-usage sweep failed: %v", ferr)
			return nil
		}
		sweepFactory = f
		return sweepFactory
	}
	liveLane := !bootReconcile
	processSessionBead := func(b beads.Bead) {
		if b.Metadata == nil {
			return
		}
		state := b.Metadata["state"]
		if isLiveModelSweepState(state) {
			// Routed off the FRESH bead, so a session that woke since the snapshot
			// lands here too — and on the boot pass it is skipped just like a
			// snapshot-live one.
			if liveLane {
				if cr.sweepLiveSessionModelUsage(ctx, b, now, logf, modelSweepFactory) {
					counts.liveSweeps++
				}
			}
			return
		}
		// Re-check the terminal state from the FRESH bead: a session that re-awoke in
		// the window since the snapshot was taken must not mint a tiny-wall fact for its
		// just-STARTED interval and suppress the real end-of-interval emission. Best-
		// effort accounting, the same NDI class as the sync-tail re-list delta.
		if !isComputeTerminalState(state) {
			return
		}
		counts.terminal++
		awakeStart := strings.TrimSpace(b.Metadata["awake_started_at"])
		// Model-usage lane FIRST, symmetric to and beside the compute fact: recover the
		// terminal interval's trailing model-token usage that the prompt-op seam never
		// recorded (pool-routed, hook-self-driven agents self-drive after the claim
		// nudge). It runs before the compute commit so its settle result gates whether
		// the interval closes this tick. Best-effort — a sweep error never
		// fails the reconcile tick; overlap with the prompt-op seam is collapsed at read
		// time by the shared usage.ModelIdempotencyKey.
		//
		// The sweep is gated by its OWN per-interval marker (usageModelSweptAtKey),
		// distinct from the compute marker, so a transient miss retries on a later tick
		// instead of being lost. sweepSettled defaults true so a nil factory / no-op
		// sink never blocks the compute commit.
		sweepSettled := true
		if factory := modelSweepFactory(); factory != nil && awakeStart != "" &&
			strings.TrimSpace(b.Metadata[usageModelSweptAtKey]) != awakeStart {
			_, settled, serr := factory.SweepSessionModelUsage(ctx, b.ID, b.Metadata, now)
			if serr != nil {
				logf("usage: model-usage sweep for session %s failed; will retry: %v", b.ID, serr)
			}
			sweepSettled = settled
			if settled && usageMarkersCurrent(ctx, store, b, logf) {
				if merr := store.SetMetadata(b.ID, usageModelSweptAtKey, awakeStart); merr != nil {
					logf("usage: marking model-usage swept for session %s failed; may re-sweep (deduped by idempotency key): %v", b.ID, merr)
				}
			}
		}
		// Commit the interval (stamp usage_compute_emitted_at) only once the sweep
		// has settled — an unsettled sweep leaves the interval a
		// candidate so both lanes retry next tick. The compute fact itself is always
		// recorded (idempotent), so wall-time accounting is never delayed by a pending
		// sweep.
		emitComputeFactForBead(ctx, sink, store, b, runtimeKind, cr.cityName, now, logf, sweepSettled)
	}
	for _, info := range sessions {
		// A canceled tick (controller shutdown, reconcile deadline) stops here
		// rather than working through the rest of the fleet: every remaining
		// session is picked up idempotently by the next tick.
		if ctx.Err() != nil {
			return
		}
		liveCandidate := liveLane && liveModelSweepCandidate(info)
		if info.UsageClosePending != "true" && !computeFactGetCandidate(info) && !liveCandidate {
			continue
		}
		counts.candidates++
		b, err := store.Get(info.ID)
		if err != nil {
			logf("usage: loading session %s for usage facts failed: %v", info.ID, err)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		// A reopened row still holding a close marker settles the closed
		// interval first: its live and terminal branches would read the
		// reopened state, not the interval the close ended.
		if b.Metadata[session.MetadataKeyUsageClosePending] == "true" {
			counts.closed++
			cr.settleClosedInterval(ctx, sink, sessionsStore, b, runtimeKind, now, logf, modelSweepFactory)
			continue
		}
		processSessionBead(b)
	}
	// Closed rows are listed off the boot pass, like the live lane: they
	// settle from the first steady-state tick, ending at usage_closed_at.
	// The List is floored at once per liveModelSweepMinInterval whatever its
	// outcome, which also bounds a failing store's retry rate.
	if ctx.Err() != nil || bootReconcile || now.UnixNano() < cr.nextClosedUsageListAt.Load() {
		return
	}
	cr.nextClosedUsageListAt.Store(now.Add(liveModelSweepMinInterval).UnixNano())
	marked, err := store.List(closedUsageListQuery())
	if err != nil {
		logf("usage: listing closed sessions with unsettled usage failed: %v", err)
		return
	}
	for _, b := range marked {
		if ctx.Err() != nil {
			return
		}
		counts.closed++
		cr.settleClosedInterval(ctx, sink, sessionsStore, b, runtimeKind, now, logf, modelSweepFactory)
	}
}

// closedUsageListQuery lists the session rows whose usage close is pending,
// the closedUsageListLimit oldest first. Its every predicate (the session
// label and the marker equality, over all statuses and both tiers) is one a
// store pushes to its backing, so the limit rides down with them: on
// NativeDoltStore a typed or status-filtered List reads every marked row and
// cuts the page in Go (nativeListLimitPushdown). The marked rows a reopen left
// open come back too, and settleClosedInterval settles them as the open
// snapshot does.
func closedUsageListQuery() beads.ListQuery {
	return beads.ListQuery{
		Label:         session.LabelSession,
		IncludeClosed: true,
		TierMode:      beads.TierBoth,
		Metadata:      map[string]string{session.MetadataKeyUsageClosePending: "true"},
		Limit:         closedUsageListLimit,
		Sort:          beads.SortCreatedAsc,
	}
}

// settleClosedInterval accounts the awake interval a session close marked
// (session.UsageClosePatch): a close straight from a live state never passes
// through an open terminal state, so the terminal branch never sees it. The
// interval is the row's as session.UsageClosedIntervalMetadata reads it, so a
// row a reopen has since started again still settles the interval its close
// ended. It sweeps the interval's model usage and records its compute fact,
// ending at usage_closed_at, then clears the close markers in one write once
// the sweep has settled, or at the first attempt at or after usage_closed_at +
// closedIntervalSweepGiveUp; the same write commits the interval while it is
// still the row's current one. Attempts run at most once per
// liveModelSweepMinInterval per session; a sink failure keeps the markers.
//
// A marked row with nothing to account only has its markers cleared: one with
// no awake interval, one whose interval is already committed, one awake on a
// newer interval than the close ended with no start kept by a reopen (the
// closed interval's start is gone, so its usage is lost and logged), and an
// open row still live on the closed interval's start, which the live and
// terminal branches go on accounting.
func (cr *CityRuntime) settleClosedInterval(
	ctx context.Context,
	sink usage.Sink,
	store beads.SessionStore,
	b beads.Bead,
	runtimeKind string,
	now time.Time,
	logf func(string, ...any),
	modelSweepFactory func() *worker.Factory,
) {
	interval := session.UsageClosedIntervalMetadata(b.Metadata)
	awakeStart := strings.TrimSpace(interval["awake_started_at"])
	startedAt, startErr := time.Parse(time.RFC3339, awakeStart)
	if startErr != nil || strings.TrimSpace(b.Metadata[usageComputeEmittedAtKey]) == awakeStart {
		clearUsageCloseMarkers(ctx, store, b, logf)
		return
	}
	closedAt, closedErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(b.Metadata[session.MetadataKeyUsageClosedAt]))
	if closedErr == nil && startedAt.After(closedAt) {
		cr.usageOutcomef("usage: session %s woke on a new interval before its closed interval was settled; that interval's usage is lost", b.ID)
		clearUsageCloseMarkers(ctx, store, b, logf)
		return
	}
	// current: the row has not started a newer interval since the close.
	current := awakeStart == strings.TrimSpace(b.Metadata["awake_started_at"])
	if current && b.Status != "closed" && isLiveModelSweepState(b.Metadata["state"]) {
		clearUsageCloseMarkers(ctx, store, b, logf)
		return
	}
	// One attempt per liveModelSweepMinInterval per session; the first is never
	// floored, whatever the live lane's memo for the interval says.
	memo := cr.liveSweepMemoFor(b.ID, awakeStart, strings.TrimSpace(interval["session_key"]))
	if memo.settleAttempted && now.Before(memo.nextSweepAt) {
		return
	}
	memo.settleAttempted = true
	memo.nextSweepAt = now.Add(liveModelSweepMinInterval)
	cr.storeLiveSweepMemo(b.ID, memo)
	giveUp := closedErr != nil || !now.Before(closedAt.Add(closedIntervalSweepGiveUp))
	sweepSettled, swept := cr.sweepClosedInterval(ctx, b, interval, memo.path, now, logf, modelSweepFactory)
	closed := b
	closed.Metadata = interval
	if !emitComputeFactForBead(ctx, sink, store, closed, runtimeKind, cr.cityName, now, logf, false) {
		return
	}
	if !sweepSettled {
		if !giveUp {
			return
		}
		cr.usageOutcomef("usage: model-usage sweep for closed session %s did not settle within %s of its close; committing its compute fact without it", b.ID, closedIntervalSweepGiveUp)
	}
	patch := map[string]string(session.UsageCloseClearPatch())
	// The interval markers name the row's current interval, so a row started
	// again since the close keeps its own.
	if current {
		patch[usageComputeEmittedAtKey] = awakeStart
		if swept {
			patch[usageModelSweptAtKey] = awakeStart
		}
	}
	if !usageMarkersCurrent(ctx, store, b, logf) {
		return
	}
	if err := store.SetMetadataBatch(b.ID, patch); err != nil {
		logf("usage: settling closed session %s failed; will retry (deduped by idempotency key): %v", b.ID, err)
		return
	}
	cr.liveSweepMemos.Delete(b.ID)
}

// sweepClosedInterval runs the model-usage sweep of interval, the interval a
// close of b ended, and reports whether its sweep is settled and whether this
// attempt settled it. memoPath is the transcript the live lane's memo resolved
// for the interval, read rather than repeating discovery. Without a worker
// factory, or with the interval's sweep already settled, there is nothing to
// sweep.
func (cr *CityRuntime) sweepClosedInterval(
	ctx context.Context,
	b beads.Bead,
	interval map[string]string,
	memoPath string,
	now time.Time,
	logf func(string, ...any),
	modelSweepFactory func() *worker.Factory,
) (settled, swept bool) {
	factory := modelSweepFactory()
	if factory == nil || strings.TrimSpace(b.Metadata[usageModelSweptAtKey]) == strings.TrimSpace(interval["awake_started_at"]) {
		return true, false
	}
	var err error
	if memoPath != "" {
		_, settled, err = factory.SweepSessionModelUsageAtPath(ctx, b.ID, interval, memoPath, now)
	} else {
		_, settled, err = factory.SweepClosedIntervalModelUsage(ctx, b.ID, interval, now)
	}
	if err != nil {
		logf("usage: model-usage sweep for closed session %s failed; will retry: %v", b.ID, err)
	}
	return settled, settled
}

// clearUsageCloseMarkers drops a row's usage close markers without accounting
// an interval.
func clearUsageCloseMarkers(ctx context.Context, store beads.SessionStore, b beads.Bead, logf func(string, ...any)) {
	if !usageMarkersCurrent(ctx, store, b, logf) {
		return
	}
	if err := store.SetMetadataBatch(b.ID, session.UsageCloseClearPatch()); err != nil {
		logf("usage: clearing the usage close marker of session %s failed; will retry: %v", b.ID, err)
	}
}

// usageMarkersCurrent re-reads the interval identity immediately before a
// marker write. Transcript discovery and sink writes may outlive a wake,
// reopen, or another close; those changes leave the new interval untouched.
// This is a freshness check, not a compare-and-swap against lifecycle writers.
func usageMarkersCurrent(ctx context.Context, store beads.SessionStore, expected beads.Bead, logf func(string, ...any)) bool {
	if ctx.Err() != nil {
		return false
	}
	current, err := store.Get(expected.ID)
	if err != nil {
		if logf != nil {
			logf("usage: checking session %s before marking usage failed; will retry: %v", expected.ID, err)
		}
		return false
	}
	if ctx.Err() != nil || current.Status != expected.Status {
		return false
	}
	for _, key := range []string{
		"state", "awake_started_at", "session_key",
		session.MetadataKeyUsageClosePending, session.MetadataKeyUsageClosedAt,
		session.MetadataKeyUsageClosedAwakeStartedAt, session.MetadataKeyUsageClosedSessionKey,
	} {
		if current.Metadata[key] != expected.Metadata[key] {
			return false
		}
	}
	return true
}

// usageOutcomef reports a closed interval's one-time settle outcome, an
// interval lost or committed without its model usage, on the controller's
// stderr. It bypasses the pass's one-line throttle: an earlier failure in the
// same pass must not drop the only record of an accounting loss.
func (cr *CityRuntime) usageOutcomef(format string, args ...any) {
	if cr.stderr == nil {
		return
	}
	fmt.Fprintf(cr.stderr, format+"\n", args...) //nolint:errcheck // best-effort stderr
}

// usageClock is the usage lane's clock: usageNow when set, else time.Now.
func (cr *CityRuntime) usageClock() time.Time {
	if cr.usageNow != nil {
		return cr.usageNow()
	}
	return time.Now()
}

// liveSweepMemo is one awake session's live model-usage sweep state, held for
// the process lifetime because the worker factory is rebuilt every pass.
//
// awakeStart and sessionKey stamp the epoch and conversation the memo describes:
// a re-wake or a replacement conversation invalidates it, so it resolves its own
// rollout rather than sweeping a stale path. Keying the map by session id (with
// the epoch inside the value) means a long-lived session replaces its memo on
// each wake instead of accumulating one entry per epoch forever.
type liveSweepMemo struct {
	awakeStart string
	sessionKey string
	// path is the resolved transcript, empty until discovery succeeds.
	path string
	// settledMiss records a DEFINITIVE discovery miss — there is nothing to find
	// for this epoch, so discovery is never re-attempted for it.
	settledMiss bool
	// nextSweepAt floors the sweep cadence (liveModelSweepMinInterval). It also
	// backs off an unsettled discovery miss, so a session whose transcript cannot
	// be resolved yet re-attempts discovery on that same floor instead of on
	// every tick forever, and floors a closed interval's settle retries.
	nextSweepAt time.Time
	// settleAttempted records that the closed interval's settle has run once,
	// so its first attempt is never floored by the live lane's cadence.
	settleAttempted bool
}

// sweepLiveSessionModelUsage incrementally records model usage for an awake
// session without closing its compute interval or stamping the terminal sweep
// marker. Transcript discovery and the transcript read are both memoized and
// throttled per session (see liveSweepMemo and liveModelSweepMinInterval), so a
// live fleet costs at most one bounded discovery plus one tail read per session
// per liveModelSweepMinInterval no matter how fast the reconcile tick spins.
func (cr *CityRuntime) sweepLiveSessionModelUsage(
	ctx context.Context,
	b beads.Bead,
	now time.Time,
	logf func(string, ...any),
	modelSweepFactory func() *worker.Factory,
) bool {
	if ctx.Err() != nil || b.Metadata == nil || !isLiveModelSweepState(b.Metadata["state"]) {
		return false
	}
	awakeStart := strings.TrimSpace(b.Metadata["awake_started_at"])
	if awakeStart == "" {
		return false
	}
	memo := cr.liveSweepMemoFor(b.ID, awakeStart, strings.TrimSpace(b.Metadata["session_key"]))
	if memo.settledMiss || now.Before(memo.nextSweepAt) {
		return false
	}
	factory := modelSweepFactory()
	if factory == nil {
		return false
	}
	if memo.path == "" {
		// A settled miss is definitive for this epoch (unregistered provider family;
		// a keyless codex session whose CLEAN workdir+window scan found nothing —
		// ambiguity, an out-of-window filename, or a TZ shift, none of which a retry
		// resolves; or a keyless claude session whose transcript lookup cleanly
		// REFUSED an ambiguous shared workdir, which stays ambiguous while the pool
		// shares it — note an unambiguous claude session whose transcript is merely
		// not written yet is NOT settled, so the live lane keeps rediscovering it).
		// Record it so the scan is never repeated; the session's usage is
		// still recovered by the terminal sweep when its interval ends, and a re-wake
		// starts a fresh epoch that discovers again.
		path, settled := factory.DiscoverSweepTranscript(b.ID, b.Metadata, now)
		memo.path = path
		memo.settledMiss = path == "" && settled
	}
	// Persist the memo BEFORE the miss return: an unsettled miss must still take
	// the interval floor, or discovery repeats on every tick for a session whose
	// transcript never resolves.
	memo.nextSweepAt = now.Add(liveModelSweepMinInterval)
	cr.storeLiveSweepMemo(b.ID, memo)
	if ctx.Err() != nil || memo.path == "" {
		return true
	}
	if _, _, err := factory.SweepSessionModelUsageAtPath(ctx, b.ID, b.Metadata, memo.path, now); err != nil {
		logf("usage: live model-usage sweep for session %s failed; will retry: %v", b.ID, err)
	}
	return true
}

// liveSweepMemoFor returns the session's memo for the given awake epoch and
// provider session key, or a fresh one stamped with that identity when none is
// held or the held one describes a superseded epoch or conversation.
func (cr *CityRuntime) liveSweepMemoFor(sessionID, awakeStart, sessionKey string) liveSweepMemo {
	if value, ok := cr.liveSweepMemos.Load(sessionID); ok {
		if memo, isMemo := value.(liveSweepMemo); isMemo &&
			memo.awakeStart == awakeStart && memo.sessionKey == sessionKey {
			return memo
		}
	}
	return liveSweepMemo{awakeStart: awakeStart, sessionKey: sessionKey}
}

func (cr *CityRuntime) storeLiveSweepMemo(sessionID string, memo liveSweepMemo) {
	cr.liveSweepMemos.Store(sessionID, memo)
}
