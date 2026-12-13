package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/calmcacil/sonarr-remediator/internal/config"
	"github.com/calmcacil/sonarr-remediator/internal/control"
	"github.com/calmcacil/sonarr-remediator/internal/policy"
	"github.com/calmcacil/sonarr-remediator/internal/sonarr"
	"github.com/calmcacil/sonarr-remediator/internal/state"
)

type Service struct {
	Config    config.Config
	Client    *sonarr.Client
	Store     *state.Store
	Log       *slog.Logger
	previous  time.Time
	Now       func() time.Time
	request   *control.Request
	report    *control.Report
	requests  chan manualCall
	admission chan struct{}
	summary   summaryState
}

func New(c config.Config, client *sonarr.Client, store *state.Store, log *slog.Logger) *Service {
	return &Service{Config: c, Client: client, Store: store, Log: log, Now: time.Now, requests: make(chan manualCall, 1), admission: make(chan struct{}, 1)}
}
func (s *Service) Run(ctx context.Context) error {
	st := &s.Store.Data.Status
	c := s.Config
	st.DryRun = c.DryRun
	st.Recovery = c.Recovery.Enabled
	st.Cleanup = c.Cleanup.Enabled
	st.Blocklist = c.Cleanup.Blocklist
	st.ReplacementSearch = c.Cleanup.ReplacementSearch
	st.PollInterval = c.PollInterval
	st.HourLimit = c.Limits.MutationsPerHour
	st.Ready = true
	if e := s.Store.Save(); e != nil {
		return e
	}
	s.Log.Info("service started", "dry_run", c.DryRun, "recovery", c.Recovery.Enabled, "cleanup_client_deletion", c.Cleanup.Enabled, "blocklist", c.Cleanup.Blocklist, "replacement_search", c.Cleanup.ReplacementSearch)
	defer func() { st.Ready = false; s.Store.Data.UpdateStatus(s.Now()); s.Store.Save() }()
	next := time.Now()
	for {
		if ctx.Err() != nil {
			return nil
		}
		// Automatic deadlines do not move when a manual request runs. An overdue
		// observation has priority, so repeated callers cannot starve the observer.
		if !time.Now().Before(next) {
			if e := s.Cycle(ctx); e != nil {
				return e
			}
			next = time.Now().Add(c.PollInterval)
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		case call := <-s.requests:
			timer.Stop()
			if !time.Now().Before(next) {
				if e := s.Cycle(ctx); e != nil {
					return e
				}
				next = time.Now().Add(c.PollInterval)
			}
			call.result <- s.Manual(call.ctx, call.request)
			<-s.admission
		}
	}
}
func group(queue []sonarr.QueueRow) map[string][]sonarr.QueueRow {
	g := map[string][]sonarr.QueueRow{}
	for _, q := range queue {
		if q.DownloadID != "" {
			g[q.DownloadID] = append(g[q.DownloadID], q)
		}
	}
	return g
}
func (s *Service) failed(now time.Time, e error) error {
	s.expirePending(now)
	s.previous = time.Time{}
	for _, issue := range s.Store.Data.Issues {
		issue.RejectedLastSeen = time.Time{}
	}
	st := &s.Store.Data.Status
	st.ReadFailure = e.Error()
	st.Connectivity = "degraded"
	s.Store.Data.UpdateStatus(now)
	s.Log.Warn("observation deferred", "reason", e.Error())
	if err := s.save(); err != nil {
		return err
	}
	if s.request != nil {
		return e
	}
	return nil
}

func (s *Service) expirePending(now time.Time) {
	for j := range s.Store.Data.Attempts {
		a := &s.Store.Data.Attempts[j]
		if a.Pending() && a.Outcome != "partial" && now.Sub(a.Started) >= 10*time.Minute {
			a.Outcome = "uncertain"
			a.Reason = "verification deadline exceeded; required evidence unavailable; no automatic replay"
			if i := s.Store.Data.Issues[a.DownloadID]; i != nil {
				s.setIssue(i, "uncertain", a.Reason)
			}
		}
	}
}
func (s *Service) Cycle(parent context.Context) error {
	outcomes := map[int64]string{}
	if s.request == nil || s.request.Execute {
		for _, attempt := range s.Store.Data.Attempts {
			if !attempt.DryRun {
				outcomes[attempt.ID] = attempt.Outcome
			}
		}
		defer func() {
			s.collectSummaryOutcomes(outcomes)
			s.logSummary()
		}()
	}
	ctx, cancel := context.WithTimeout(parent, 50*time.Second)
	defer cancel()
	now := s.Now()
	version, e := s.Client.Version(ctx)
	if e != nil {
		if errors.Is(e, sonarr.ErrUnsupportedVersion) {
			return e
		}
		return s.failed(now, e)
	}
	queue, e := s.Client.Queue(ctx)
	if e != nil {
		return s.failed(now, e)
	}
	groups := group(queue)
	if s.request != nil {
		if err := s.initializeReport(queue, groups); err != nil {
			return err
		}
	}
	data := &s.Store.Data
	data.Status.Version = version
	data.Status.Connectivity = "connected"
	data.Status.ReadFailure = ""
	// Build required candidate observations before publishing a successful scan.
	observations := map[string]policy.Observation{}
	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !s.selected(id) {
			continue
		}
		rows := groups[id]
		if !policy.Eligible(rows) {
			continue
		}
		o, e := s.observe(ctx, id, rows, queue)
		if e != nil {
			return s.failed(now, e)
		}
		observations[id] = o
	}
	if ctx.Err() != nil {
		return s.failed(now, errors.New("cycle deadline exhausted"))
	}
	for id, rows := range groups {
		i := data.Issues[id]
		identity := policy.QueueIdentity(rows)
		eligible := policy.Eligible(rows)
		o, observed := observations[id]
		rejectedDecision, rejected := policy.RejectedCleanup(s.Config, o)
		rejected = observed && rejected
		if i == nil {
			if !eligible {
				continue
			}
			i = &state.Issue{DownloadID: id, FirstSeen: now}
			data.Issues[id] = i
		}
		if identity != i.Identity || !eligible || !i.Eligible || i.State == "resolved" {
			i.EligibleSince = now
			i.Elapsed = 0
			i.Rejected, i.RejectedElapsed = false, 0
			i.RejectedLastSeen = time.Time{}
			i.RecoveryDue = time.Time{}
			i.CleanupDue = time.Time{}
		}
		if eligible && i.EligibleSince.IsZero() {
			i.EligibleSince = i.FirstSeen
		}
		if eligible && i.Eligible && identity == i.Identity && !s.previous.IsZero() && now.After(s.previous) && now.Sub(s.previous) <= 2*s.Config.PollInterval && i.LastSeen.Equal(s.previous) {
			delta := now.Sub(s.previous)
			if delta > s.Config.PollInterval {
				delta = s.Config.PollInterval
			}
			i.Elapsed += delta
		}
		// Selected manual cycles must not consume another download's rejected wait.
		if rejected && i.Rejected && !s.previous.IsZero() && now.After(i.RejectedLastSeen) && now.Sub(i.RejectedLastSeen) <= 2*s.Config.PollInterval {
			i.RejectedElapsed += min(s.Config.PollInterval, now.Sub(i.RejectedLastSeen))
		}
		if observed {
			if !rejected {
				i.RejectedElapsed = 0
				i.RejectedLastSeen = time.Time{}
			} else {
				i.RejectedLastSeen = now
			}
			i.Rejected = rejected
		}
		if i.Elapsed < s.Config.Recovery.Wait {
			i.RecoveryDue = time.Time{}
		} else if i.RecoveryDue.IsZero() {
			i.RecoveryDue = now
		}
		if cleanupElapsed(i) < s.cleanupWait(rejectedDecision) {
			i.CleanupDue = time.Time{}
		} else if i.CleanupDue.IsZero() {
			i.CleanupDue = now
		}
		i.Identity = identity
		i.Rows = rows
		i.Title = rows[0].Title
		i.Eligible = eligible
		i.LastSeen = now
		i.ResolvedAt = time.Time{}
		if !eligible && !s.hasPending(id) {
			s.setIssue(i, "policy-blocked", "protected or noneligible tracked state")
		}
	}
	for id, i := range data.Issues {
		if _, ok := groups[id]; !ok && i.State != "resolved" && !s.hasPending(id) {
			i.Eligible = false
			i.Elapsed = 0
			i.Rejected, i.RejectedElapsed = false, 0
			i.RejectedLastSeen = time.Time{}
			i.ResolvedAt = now
			s.setIssue(i, "resolved", "externally resolved; complete queue scan shows absence")
		}
	}
	s.previous = now
	data.Status.CompleteScan = now
	for j := range data.Attempts {
		a := &data.Attempts[j]
		if a.Pending() {
			if e := s.verify(ctx, a, queue, now); e != nil {
				data.Status.ReadFailure = e.Error()
				s.Log.Warn("verification deferred", "download_id", a.DownloadID, "reason", e.Error())
			}
		}
	}
	// Reconciliation can create a search continuation after its queue row has
	// disappeared. Include that work in the report before allocating submissions.
	if s.request != nil {
		if err := s.initializeReport(queue, groups); err != nil {
			return err
		}
	}
	candidates := data.SortedIssues(false)
	dueAt := func(i *state.Issue) time.Time {
		if o, ok := observations[i.DownloadID]; ok {
			d := s.decision(o)
			if d.Kind == "import" {
				return i.RecoveryDue
			}
			if d.Kind == "remove_redundant" || d.Kind == "remove_unusable" || d.Kind == "remove_blocked" {
				return i.CleanupDue
			}
		}
		return time.Time{}
	}
	sort.SliceStable(candidates, func(a, b int) bool {
		x, y := dueAt(candidates[a]), dueAt(candidates[b])
		if x.IsZero() != y.IsZero() {
			return !x.IsZero()
		}
		if !x.Equal(y) {
			return x.Before(y)
		}
		if x.IsZero() && s.request != nil && s.request.OverrideWait && !candidates[a].EligibleSince.Equal(candidates[b].EligibleSince) {
			return candidates[a].EligibleSince.Before(candidates[b].EligibleSince)
		}
		return candidates[a].DownloadID < candidates[b].DownloadID
	})
	var plans []plannedAction
	for _, i := range candidates {
		if !s.selected(i.DownloadID) {
			continue
		}
		if item := s.reportItem(i.DownloadID); item != nil && item.Disposition == "not_present" {
			continue
		}
		o, ok := observations[i.DownloadID]
		var d policy.Decision
		if ok {
			d = s.decision(o)
			s.describe(i, o, d)
		}
		if s.hasPending(i.DownloadID) {
			status, reason := "in-progress", "pending/uncertain action protects this download and episodes"
			for _, a := range data.Attempts {
				if a.DownloadID == i.DownloadID && (a.Outcome == "uncertain" || a.Outcome == "partial") {
					status, reason = "uncertain", a.Reason
				}
			}
			s.setIssue(i, status, reason)
			s.itemBlocked(i.DownloadID, "blocked", reason)
			continue
		}
		if !ok {
			continue
		}
		i.Fingerprint = d.Fingerprint
		i.Decision = d
		if d.Kind == "defer" {
			s.setIssue(i, "policy-blocked", d.Reason)
			s.itemBlocked(i.DownloadID, "blocked", s.previewReason(o, d.Reason))
			continue
		}
		wait := s.Config.Recovery.Wait
		if d.Kind != "import" {
			wait = s.cleanupWait(d)
		}
		elapsed := i.Elapsed
		if d.Kind != "import" {
			elapsed = cleanupElapsed(i)
		}
		if elapsed < wait && !(s.request != nil && s.request.OverrideWait) {
			s.setIssue(i, "waiting", fmt.Sprintf("%s; observed eligibility %s of %s", d.Reason, elapsed, wait))
			s.itemBlocked(i.DownloadID, "waiting", i.Reason)
			continue
		}
		if why := s.gate(i.DownloadID, d, now, 0); why != "" {
			status := "retry-waiting"
			if strings.Contains(why, "exhausted") {
				status = "exhausted"
			}
			s.setIssue(i, status, why)
			disposition := "blocked"
			if strings.Contains(why, "rolling hour") {
				disposition = "limited"
			}
			s.itemBlocked(i.DownloadID, disposition, why)
			continue
		}
		s.setIssue(i, "recoverable", d.Reason)
		if s.request == nil && s.Config.DryRun {
			s.recommend(i, d, now)
			continue
		}
		if data.Status.ReadFailure != "" || ctx.Err() != nil {
			s.itemBlocked(i.DownloadID, "blocked", "required reads or request deadline prevent submission")
			continue
		}
		if why := s.planGate(d, plans, now); why != "" {
			s.itemBlocked(i.DownloadID, "limited", why)
			continue
		}
		plans = append(plans, plannedAction{issue: i, decision: d})
		s.itemBlocked(i.DownloadID, "would_"+d.Kind, d.Reason)
	}
	// A continuation is durable, independent of whether its old queue row still exists.
	for _, id := range sortedOperations(data.Operations) {
		op := data.Operations[id]
		if op.State != "pending-search" || !s.selected(id) || (s.request == nil && s.Config.DryRun) {
			continue
		}
		d, e := s.searchDecision(ctx, op)
		if e != nil {
			return e
		}
		if d.Kind == "" {
			disposition := "blocked"
			if strings.Contains(op.Reason, "rolling hour") {
				disposition = "limited"
			}
			s.itemBlocked(id, disposition, op.Reason)
			continue
		}
		if item := s.reportItem(id); item != nil {
			item.Action = "search"
			item.Episodes = d.EpisodeIDs
		}
		if why := s.planGate(d, plans, now); why != "" {
			s.itemBlocked(id, "limited", why)
			continue
		}
		plans = append(plans, plannedAction{issue: data.Issues[id], decision: d, operation: op})
		s.itemBlocked(id, "would_search", d.Reason)
	}
	if e := s.checkReportSize(); e != nil {
		return e
	}
	if s.request == nil || s.request.Execute {
		for _, plan := range plans {
			if ctx.Err() != nil || data.Status.ReadFailure != "" {
				s.itemBlocked(plan.issue.DownloadID, "blocked", "required reads or request deadline prevent submission")
				continue
			}
			before := len(data.Attempts)
			var e error
			if plan.operation != nil {
				e = s.search(ctx, plan.operation, now)
			} else {
				e = s.execute(ctx, plan.issue, plan.decision, now)
			}
			s.recordEffects(plan.issue.DownloadID, before)
			if e != nil {
				return e
			}
			if len(data.Attempts) == before {
				s.itemBlocked(plan.issue.DownloadID, "blocked", plan.issue.Reason)
			}
		}
	}
	// Capture transitions before retention can remove completed attempts.
	s.collectSummaryOutcomes(outcomes)
	data.Prune(now, s.Config.HistoryRetention, s.Config.Limits.EpisodeCooldown)
	data.UpdateStatus(now)
	if s.request != nil && data.Status.ReadFailure != "" {
		return errors.New(data.Status.ReadFailure)
	}
	return s.save()
}
func sortedOperations(m map[string]*state.Operation) []string {
	var ids []string
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func cleanupElapsed(i *state.Issue) time.Duration {
	if i.Rejected {
		return i.RejectedElapsed
	}
	return i.Elapsed
}

func (s *Service) cleanupWait(d policy.Decision) time.Duration {
	if d.Kind == "remove_blocked" && (d.EpisodeMismatch || d.ExecutableWarning) {
		return 0
	}
	return s.Config.Cleanup.Wait
}

func (s *Service) decision(o policy.Observation) policy.Decision {
	if policy.HasExecutableWarning(o.Rows) {
		d, _ := policy.RejectedCleanup(s.Config, o)
		if d.Reason == "" {
			d.Reason = "executable warning cleanup identity or scope unresolved"
		}
		return d
	}
	d := policy.Evaluate(s.Config, o)
	if d.Kind == "defer" {
		if rejected, present := policy.RejectedCleanup(s.Config, o); present {
			return rejected
		}
	}
	return d
}

func (s *Service) setIssue(i *state.Issue, status, reason string) {
	if i.State != status || i.Reason != reason {
		s.Log.Debug("issue decision", "download_id", i.DownloadID, "episodes", i.Decision.EpisodeIDs, "state", status, "reason", reason)
	}
	i.State = status
	i.Reason = reason
}
func (s *Service) hasPending(id string) bool {
	for _, a := range s.Store.Data.Attempts {
		if a.DownloadID == id && a.Pending() {
			return true
		}
	}
	return false
}
func (s *Service) observe(ctx context.Context, id string, rows, queue []sonarr.QueueRow) (policy.Observation, error) {
	o := policy.Observation{DownloadID: id, Rows: rows, Queue: queue, Episodes: map[int]sonarr.Episode{}, Files: map[int]sonarr.EpisodeFile{}, Series: map[int]sonarr.Series{}, Profiles: map[int]sonarr.Profile{}}
	p, e := s.Client.Preview(ctx, id)
	if e != nil {
		return o, e
	}
	o.Preview = p
	intended := map[int]int{}
	conflictingSeries := false
	add := func(episode, series int) {
		if episode <= 0 {
			return
		}
		found := intended[episode]
		if found > 0 && series > 0 && found != series {
			conflictingSeries = true
		}
		intended[episode] = max(found, series)
	}
	for _, r := range rows {
		if r.EpisodeID != nil {
			series := 0
			if r.SeriesID != nil {
				series = *r.SeriesID
			}
			add(*r.EpisodeID, series)
		}
	}
	pack := len(intended) > 1 || len(p) > 1
	for _, f := range p {
		if f.ReleaseType == "seasonPack" || f.ReleaseType == "multiSeasonPack" || f.ReleaseType == "multiEpisode" || len(f.Episodes) > 1 {
			pack = true
		}
		for _, ep := range f.Episodes {
			add(ep.ID, ep.SeriesID)
			if f.Series != nil {
				add(ep.ID, f.Series.ID)
			}
		}
	}
	o.MembershipComplete = len(intended) > 0 && len(p) > 0
	if pack {
		history, e := s.Client.History(ctx, id)
		if e != nil {
			return o, e
		}
		grabbed := false
		for _, h := range history {
			if h.EventType == "grabbed" {
				if h.EpisodeID <= 0 || h.SeriesID <= 0 {
					o.MembershipComplete = false
					continue
				}
				grabbed = true
				add(h.EpisodeID, h.SeriesID)
			}
		}
		o.MembershipComplete = o.MembershipComplete && grabbed
	}
	if conflictingSeries {
		return o, errors.New("conflicting Sonarr episode series in queue, preview, or history")
	}
	for id := range intended {
		o.Intended = append(o.Intended, id)
	}
	sort.Ints(o.Intended)
	for _, eid := range o.Intended {
		ep, e := s.Client.Episode(ctx, eid)
		if e != nil {
			return o, e
		}
		o.Episodes[eid] = ep
		if series := intended[eid]; series > 0 && series != ep.SeriesID {
			return o, errors.New("Sonarr episode series disagrees with current library")
		}
		if ep.SeriesID <= 0 {
			continue
		}
		if _, ok := o.Series[ep.SeriesID]; !ok {
			series, e := s.Client.Series(ctx, ep.SeriesID)
			if e != nil {
				return o, e
			}
			o.Series[ep.SeriesID] = series
			if series.QualityProfileID > 0 {
				if _, ok := o.Profiles[series.QualityProfileID]; !ok {
					profile, e := s.Client.Profile(ctx, series.QualityProfileID)
					if e != nil {
						return o, e
					}
					o.Profiles[profile.ID] = profile
				}
			}
		}
		if ep.HasFile != nil && *ep.HasFile && ep.EpisodeFileID != nil && *ep.EpisodeFileID > 0 {
			if _, ok := o.Files[*ep.EpisodeFileID]; !ok {
				f, e := s.Client.EpisodeFile(ctx, *ep.EpisodeFileID)
				if e != nil {
					return o, e
				}
				o.Files[f.ID] = f
			}
		}
	}
	media, e := s.Client.Media(ctx)
	if e != nil {
		return o, e
	}
	o.Propers = media.Propers
	return o, nil
}
func (s *Service) gate(id string, d policy.Decision, now time.Time, parent int64) string {
	if s.Store.Data.Budget(now) >= s.Config.Limits.MutationsPerHour {
		return "rolling hour mutation budget exhausted"
	}
	count := 0
	var last time.Time
	for _, a := range s.Store.Data.Attempts {
		if a.DryRun {
			continue
		}
		same := id != "" && a.DownloadID == id
		overlap := false
		for _, eid := range d.EpisodeIDs {
			if slices.Contains(a.Decision.EpisodeIDs, eid) {
				overlap = true
			}
		}
		if (same || overlap) && a.Pending() {
			return "pending/uncertain action protects download or episode"
		}
		if a.ID != parent && (same || overlap) && (a.Outcome == "verified" || a.Outcome == "submitted") && now.Sub(a.Finished) < s.Config.Limits.EpisodeCooldown && !(s.request != nil && s.request.OverrideWait) {
			return "episode cooldown"
		}
		if same && d.Kind == "import" && a.Kind == "import" && a.Fingerprint == d.Fingerprint {
			count++
			finished := a.Finished
			if finished.IsZero() {
				finished = a.Started
			}
			if finished.After(last) {
				last = finished
			}
		}
	}
	if d.Kind == "import" {
		if count >= s.Config.Recovery.MaxAttempts {
			return "recovery attempt budget exhausted"
		}
		if !last.IsZero() && now.Sub(last) < s.Config.Recovery.RetryInterval {
			return "known failed import retry interval"
		}
	}
	return ""
}
func (s *Service) recommend(i *state.Issue, d policy.Decision, now time.Time) {
	for j := len(s.Store.Data.Attempts) - 1; j >= 0; j-- {
		a := s.Store.Data.Attempts[j]
		if a.DownloadID == i.DownloadID && a.DryRun && a.Fingerprint == d.Fingerprint && a.Kind == d.Kind {
			return
		}
	}
	s.Store.Data.Attempts = append(s.Store.Data.Attempts, state.Attempt{ID: s.nextID(), DownloadID: i.DownloadID, Fingerprint: d.Fingerprint, Kind: d.Kind, Reason: d.Reason, DryRun: true, Started: now, Finished: now, Outcome: "recommended", Decision: d})
	s.summary.recommendations++
}
func (s *Service) nextID() int64 {
	var n int64
	for _, a := range s.Store.Data.Attempts {
		if a.ID > n {
			n = a.ID
		}
	}
	return n + 1
}
func (s *Service) reserve(i *state.Issue, d policy.Decision, now time.Time, before map[int]int) (int, error) {
	a := state.Attempt{ID: s.nextID(), Fingerprint: d.Fingerprint, Kind: d.Kind, Reason: d.Reason, Started: now, Outcome: "intent", Decision: d, BeforeFiles: before}
	if i != nil {
		a.DownloadID, a.Title = i.DownloadID, i.Title
		s.setIssue(i, "in-progress", "durable intent recorded before transmission")
	}
	if s.request != nil {
		a.Source, a.RequestID, a.WaitOverride = "manual", s.request.ID, s.request.OverrideWait
		receipt := s.Store.Data.Triggers[s.request.ID]
		if receipt == nil {
			return 0, errors.New("manual receipt missing; mutation refused")
		}
		receipt.AttemptIDs = append(receipt.AttemptIDs, a.ID)
		receipt.Report = *s.report
	}
	s.Store.Data.Attempts = append(s.Store.Data.Attempts, a)
	if e := s.Store.Save(); e != nil {
		return 0, e
	}
	return len(s.Store.Data.Attempts) - 1, nil
}
func (s *Service) execute(ctx context.Context, i *state.Issue, planned policy.Decision, now time.Time) error {
	s.Client.BeginCycle()
	queue, e := s.Client.Queue(ctx)
	if e != nil {
		s.Store.Data.Status.ReadFailure = e.Error()
		return nil
	}
	rows := group(queue)[i.DownloadID]
	if !policy.Eligible(rows) || policy.QueueIdentity(rows) != i.Identity {
		s.setIssue(i, "policy-blocked", "identity/eligibility changed during fresh execution checks")
		return nil
	}
	o, e := s.observe(ctx, i.DownloadID, rows, queue)
	if e != nil {
		s.Store.Data.Status.ReadFailure = e.Error()
		return nil
	}
	d := s.decision(o)
	if d.Kind != planned.Kind || d.Fingerprint != planned.Fingerprint {
		s.setIssue(i, "policy-blocked", "candidate or policy changed during fresh execution checks")
		return nil
	}
	now = s.Now()
	if why := s.gate(i.DownloadID, d, now, 0); why != "" {
		s.setIssue(i, "retry-waiting", why)
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	before := map[int]int{}
	for id, ep := range o.Episodes {
		if ep.EpisodeFileID != nil {
			before[id] = *ep.EpisodeFileID
		}
	}
	idx, e := s.reserve(i, d, now, before)
	if e != nil {
		return e
	}
	a := &s.Store.Data.Attempts[idx]
	if d.Kind == "import" {
		cmd, e := s.Client.Submit(ctx, sonarr.ImportCommand{Name: "ManualImport", ImportMode: "auto", Files: d.Files})
		if e == nil {
			a.Ack = true
			a.CommandID = cmd.ID
		}
		s.response(a, e)
	} else {
		e = s.Client.Remove(ctx, rows[0].ID, d.Blocklist)
		if e == nil {
			a.Ack = true
		}
		s.response(a, e)
	}
	s.logMutation(a)
	return s.Store.Save()
}
func (s *Service) response(a *state.Attempt, e error) {
	if e != nil {
		a.Outcome = "uncertain"
		a.Reason = "ambiguous mutation result: " + e.Error()
	} else {
		a.Outcome = "pending"
		a.Reason = "acknowledged; awaiting correlated verification"
	}
}
