package loop

import (
	"context"
	"fmt"
	"time"

	"github.com/hivecommons/buzzsaw/internal/unstick"
)

// Apply executes the first step of rep.Plan, one paced batch. The caller runs
// it again after the interval. Every action is checked against the allowlist
// and the kill switch immediately before it runs, and admissions are
// re-validated against fresh PR state. st is updated with the outcome and
// saved by the caller.
func Apply(ctx context.Context, h Host, cfg Config, rep *Report, st *State) error {
	cfg.fill()
	if Killed() {
		return ErrKilled
	}
	rep.Mode = unstick.ModeApply
	if len(rep.Plan.Steps) == 0 {
		return nil
	}
	for _, a := range rep.Plan.Steps[0].Actions {
		if Killed() {
			rep.Applied = append(rep.Applied, unstick.ApplyResult{PR: a.PR, Action: a.Action, Status: unstick.StatusSkipped, Detail: ErrKilled.Error()})
			return ErrKilled
		}
		rep.Applied = append(rep.Applied, applyOne(ctx, h, cfg, rep, st, a))
	}
	return nil
}

func applyOne(ctx context.Context, h Host, cfg Config, rep *Report, st *State, a unstick.PlanAction) unstick.ApplyResult {
	res := unstick.ApplyResult{PR: a.PR, Action: a.Action}
	fail := func(err error) unstick.ApplyResult {
		res.Status, res.Detail = unstick.StatusError, err.Error()
		return res
	}
	// warn records a side-effect failure that does not undo the primary
	// action: the action still reports applied, but the failure is surfaced
	// in the round report and logged on stderr instead of being discarded.
	warn := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		res.Warnings = append(res.Warnings, msg)
		cfg.Log.Printf("loop: pr %d %s: %s", a.PR, a.Action, msg)
	}
	if !cfg.allowed(a.Action) {
		res.Status, res.Detail = unstick.StatusSkipped, "action is not in the loop allowlist"
		return res
	}
	rec, ps := rep.recs[a.PR], st.pr(a.PR)
	now := cfg.Now()
	switch a.Action {
	case ActAdmit, ActReadmit:
		if err := unstick.Revalidate(ctx, h, cfg.Unstick, rep.Base, rec); err != nil {
			return fail(err)
		}
		if err := h.AddLabel(ctx, a.PR, cfg.Labels.Queue); err != nil {
			return fail(err)
		}
		if a.Action == ActReadmit {
			// Adding the queue label first means a failure here never loses the PR:
			// it still carries the failed label and so stays out of the queue.
			if err := h.RemoveLabel(ctx, a.PR, cfg.Labels.Failed); err != nil {
				return fail(err)
			}
			// The needs-author removal and the re-admit comment are side
			// effects: their failure does not undo the re-admission, so it is
			// recorded as a warning rather than failing the action.
			if err := h.RemoveLabel(ctx, a.PR, NeedsAuthorLabel); err != nil {
				warn("removing %s label: %v", NeedsAuthorLabel, err)
			}
			ps.Readmits++
			ps.EjectHead, ps.EjectAt = "", time.Time{}
			if err := h.Comment(ctx, a.PR, readmitComment(ps.Readmits, cfg.MaxReadmits)); err != nil {
				warn("posting re-admit comment: %v", err)
			}
		}
		ps.AdmitAt, ps.Touched, ps.TouchedHead = now, "", ""
	case ActRerunFailed, ActUpdateBranch:
		r := unstick.ApplyAction(ctx, h, cfg.Unstick, rep.Base, rec, a)
		if r.Status == unstick.StatusApplied {
			ps.Touched, ps.TouchedHead, ps.TouchedAt = a.Action, rec.Evidence.HeadSHA, now
			st.Ledger = append(st.Ledger, LedgerEntry{PR: a.PR, Action: a.Action, Head: rec.Evidence.HeadSHA, At: now})
		}
		return r
	case ActComment:
		if err := h.Comment(ctx, a.PR, diagnosisComment(rec)); err != nil {
			return fail(err)
		}
		if err := h.AddLabel(ctx, a.PR, NeedsAuthorLabel); err != nil {
			return fail(err)
		}
		ps.Commented = rec.Class + "@" + rec.Evidence.HeadSHA
	case ActPark:
		if err := h.AddLabel(ctx, a.PR, ParkedLabel); err != nil {
			return fail(err)
		}
		if err := h.Comment(ctx, a.PR, parkComment(ps.Readmits, cfg.MaxReadmits)); err != nil {
			return fail(err)
		}
		ps.Parked = true
	default:
		res.Status, res.Detail = unstick.StatusSkipped, "action has no executor"
		return res
	}
	res.Status = unstick.StatusApplied
	return res
}

func readmitComment(n, max int) string {
	return fmt.Sprintf("%s\nbuzzsaw loop: this PR is green again, so it was re-admitted to the merge queue (re-admission %d of %d).", commentMarker, n, max)
}

func diagnosisComment(rec unstick.Recommendation) string {
	return fmt.Sprintf("%s\nbuzzsaw loop: the merge queue ejected this PR. Classification: %s (%s). Recommended action: %s.\nIt carries the %s label and is re-admitted automatically once its checks are green at a new head.",
		commentMarker, rec.Class, rec.Reason, rec.RecommendedAction, NeedsAuthorLabel)
}

func parkComment(n, max int) string {
	return fmt.Sprintf("%s\nbuzzsaw loop: this PR was re-admitted %d times (max %d) and keeps coming back, so the loop stopped. A human should look. Remove the %s label to release it.",
		commentMarker, n, max, ParkedLabel)
}
