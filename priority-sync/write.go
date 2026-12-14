package main

import "time"

// Persist only the affected account and its lease transition before PUT.
// Unconfirmed requests are reconciled with the next database snapshot.
type priorityWrite struct {
	Account accountState      `json:"account"`
	Start   *explorationState `json:"start,omitempty"`
	End     bool              `json:"end,omitempty"`
}

func startLease(state *accountState, recommendation *Recommendation, now time.Time, priorityChanged bool) *explorationState {
	state.LastExploredAt = timePtr(now)
	if recommendation.recoveryProgressive && priorityChanged {
		state.RecoveryOriginalPriority = recommendation.CurrentPriority
	}
	lease := &explorationState{
		AccountID:                    recommendation.ID,
		OriginalPriority:             recommendation.CurrentPriority,
		StartedAt:                    timePtr(now),
		Recovery:                     recommendation.Recovery,
		RecoveryAnchorCostPerMillion: recommendation.RecoveryAnchorCostPerMillion,
		RecoveryPeerCount:            recommendation.RecoveryPeerCount,
		RecoveryTargetPriority:       recommendation.AnchorPriority,
		RecoveryBaselineFailures:     recommendation.recoveryBaselineFailures,
		RecoveryProgressive:          recommendation.recoveryProgressive,
		RecoveryPriority:             recommendation.RecommendedPriority,
		RecoveryLastSuccessAt:        cloneTimePtr(recommendation.recoveryLastSuccessAt),
		RecoveryLastFailureAt:        cloneTimePtr(recommendation.recoveryLastFailureAt),
	}
	if recommendation.recoveryProgressive && state.RecoveryOriginalPriority > recommendation.CurrentPriority {
		lease.OriginalPriority = state.RecoveryOriginalPriority
		// Insufficient samples may accumulate at the same written
		// priority; successful steps start a fresh observation period.
		if state.LastAppliedAt != nil {
			lease.StartedAt = cloneTimePtr(state.LastAppliedAt)
		}
	}
	return lease
}

func (r *Runner) planPriorityWrite(rec *Recommendation, priority int, now time.Time, state accountState) priorityWrite {
	recordReliabilityObservation(&state, rec, now)
	state.LastAppliedAt = timePtr(now)
	state.LastApplied = priority
	state.CandidatePriority = 0
	state.CandidateCount = 0
	state.CandidateSince = nil
	var intent priorityWrite
	lease := r.state.Exploration
	switch {
	case rec.explorationStart:
		intent.Start = startLease(&state, rec, now, true)
	case rec.Exploration && rec.explorationEnd && lease != nil && lease.AccountID == rec.ID:
		finishLease(lease, rec, &state, now)
		intent.End = true
	case rec.applyImmediately && rec.Recovery && rec.recoveryOutcome != "":
		recordRecoveryOutcome(&state, rec.recoveryOutcome, now, true)
	}
	intent.Account = state
	return intent
}

func (r *Runner) commitPriorityWrite(id int64, intent priorityWrite) {
	r.state.Accounts[id] = intent.Account
	if intent.Start != nil {
		r.state.Exploration = intent.Start
		r.state.ExplorationCursor = id
	} else if intent.End && r.state.Exploration != nil && r.state.Exploration.AccountID == id {
		r.state.Exploration = nil
	}
	delete(r.state.PendingWrites, id)
}

func (r *Runner) reconcilePriorityWrites(accounts []AccountMetrics, now time.Time) {
	for _, account := range accounts {
		intent, ok := r.state.PendingWrites[account.ID]
		if !ok {
			continue
		}
		if account.CurrentPriority == intent.Account.LastApplied {
			r.commitPriorityWrite(account.ID, intent)
		} else {
			// Re-evaluate against observed state, including manual changes.
			delete(r.state.PendingWrites, account.ID)
		}
	}
	for id, intent := range r.state.PendingWrites {
		if at := intent.Account.LastAppliedAt; at != nil && now.Sub(*at) >= stateRetentionDuration {
			delete(r.state.PendingWrites, id)
		}
	}
}

func (s *syncState) recordWriteHealth(recommendations []Recommendation) {
	for _, rec := range recommendations {
		if rec.ApplyStatus == "failed" || rec.ApplyStatus == "missing-key" {
			s.WriteFailureCycles++
			return
		}
	}
	s.WriteFailureCycles = 0
}
