package dispatch

import (
	"log/slog"
	"slices"
	"time"
)

// The job history (jobs.json) is rewritten whole on every change, so it must not grow with every
// job grove ever ran. expireHistory drops a finished job's record once it ended
// DefaultHistoryRetention ago, and the oldest finished ones beyond DefaultHistoryMax. A record is never dropped within
// PoisonMemory of its end (the quarantine memory reads the history), while it isn't terminal, or
// while sweepNotDispatched may still be looking for a copy Nomad made of it. Its artifacts and
// attempt record expire on their own (expireArtifacts treats a job it no longer knows as failed).
const (
	DefaultHistoryRetention = 30 * 24 * time.Hour
	DefaultHistoryMax       = 5000
)

// historyRetention and historyMax are the bounds expireHistory applies; tests lower them.
var (
	historyRetention = DefaultHistoryRetention
	historyMax       = DefaultHistoryMax
)

// historyEnd is when a record counts as ended for expiry.
func historyEnd(r *record) time.Time {
	if r.FinishedAt != nil && r.FinishedAt.After(r.SubmittedAt) {
		return *r.FinishedAt
	}
	return r.SubmittedAt
}

// expirable says whether r may be dropped from the history at all.
func expirable(r *record, now time.Time) bool {
	if !isTerminal(r.Status) {
		return false
	}
	if r.SweepUntil != nil && now.Before(*r.SweepUntil) {
		return false
	}
	return now.Sub(historyEnd(r)) > PoisonMemory
}

// expireHistory removes the records that historyRetention and historyMax say to, each under its
// job's lock and re-checked there, and writes the history once. The reconcile sweep runs it with
// the other retention (expireArtifacts).
func (s *service) expireHistory(now time.Time) {
	retention, maxJobs := historyRetention, historyMax
	recs := s.store.list()
	var candidates []*record
	for i := range recs {
		if expirable(&recs[i], now) {
			candidates = append(candidates, &recs[i])
		}
	}
	if len(candidates) == 0 {
		return
	}
	slices.SortFunc(candidates, func(a, b *record) int { return historyEnd(a).Compare(historyEnd(b)) })
	over := len(recs) - maxJobs
	var drop []string
	for _, r := range candidates {
		if over > 0 || now.Sub(historyEnd(r)) > retention {
			drop = append(drop, r.ID)
			over--
		}
	}
	removed := 0
	for _, id := range drop {
		unlock := s.lockJob(id)
		if rec, ok := s.store.get(id); ok && expirable(rec, now) {
			s.store.forget(id)
			s.mu.Lock()
			delete(s.cache, id)
			s.mu.Unlock()
			removed++
		}
		unlock()
	}
	if removed == 0 {
		return
	}
	if err := s.store.persist(); err != nil {
		slog.Warn("dispatch: writing the trimmed job history failed", "err", err)
		return
	}
	slog.Info("dispatch: dropped old jobs from the history", "count", removed, "kept", len(recs)-removed)
}
