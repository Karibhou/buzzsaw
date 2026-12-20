package unstick

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Apply result statuses.
const (
	StatusApplied = "applied"
	StatusSkipped = "skipped"
	StatusError   = "error"
	StatusDryRun  = "dry-run"
)

// ApplyResult is the outcome of one executed (or refused) action.
type ApplyResult struct {
	PR     int    `json:"pr"`
	Action string `json:"action"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	// Warnings lists side effects that failed after the primary action
	// succeeded: the status stays applied, but the failure is surfaced here
	// instead of being discarded.
	Warnings []string `json:"warnings,omitempty"`
}

// ErrKilled means the kill switch is engaged.
var ErrKilled = errors.New("unstick: kill switch engaged, no action taken")

// ErrOwnership means the profile names an external governor that was not
// acknowledged, so the run stays report-only.
var ErrOwnership = errors.New("unstick: ownership not acknowledged, no action taken")

// ownershipErr explains an ownership refusal, or returns nil when buzzsaw may
// apply actions under cfg.
func ownershipErr(cfg Config) error {
	o := cfg.Rules.Ownership
	if o.Acknowledged(cfg.OwnerAck) {
		return nil
	}
	return fmt.Errorf("%w: profile %s says %q owns red and merge management; pass --ack-owner %s (or set %s) to apply anyway",
		ErrOwnership, cfg.Rules.Name, o.Governor, o.Governor, OwnerAckEnv)
}

// Killed reports whether the kill switch is on: BUZZSAW_UNSTICK_DISABLE set to
// anything but 0 or false, or the file named by BUZZSAW_UNSTICK_KILL_FILE exists.
func Killed() bool {
	if v := strings.ToLower(os.Getenv(DisableEnv)); v != "" && v != "0" && v != "false" {
		return true
	}
	if p := os.Getenv(KillFileEnv); p != "" {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// Apply executes the first step of rep.Plan, one interval's worth. The caller
// runs it again after the interval; pacing lives outside so a cron job or the
// CLI --loop can drive it. Every action is checked against the allowlist and
// the kill switch immediately before it runs. A merge is re-validated against
// fresh state: the PR must still be merge-ready at the same head commit.
func Apply(ctx context.Context, f Forge, cfg Config, rep *Report) error {
	cfg.fill()
	if Killed() {
		return ErrKilled
	}
	if err := ownershipErr(cfg); err != nil {
		return err
	}
	rep.Mode = ModeApply
	rep.Ownership = cfg.ownership()
	if len(rep.Plan.Steps) == 0 {
		return nil
	}
	recs := map[int]Recommendation{}
	for _, r := range rep.Recommendations {
		recs[r.PR] = r
	}
	for _, a := range rep.Plan.Steps[0].Actions {
		if Killed() {
			rep.Applied = append(rep.Applied, ApplyResult{PR: a.PR, Action: a.Action, Status: StatusSkipped, Detail: ErrKilled.Error()})
			return ErrKilled
		}
		rep.Applied = append(rep.Applied, applyOne(ctx, f, cfg, rep.Base, recs[a.PR], a))
	}
	return nil
}

func applyOne(ctx context.Context, f Forge, cfg Config, base BaseRef, rec Recommendation, a PlanAction) ApplyResult {
	res := ApplyResult{PR: a.PR, Action: a.Action}
	if !cfg.Rules.Allowed(a.Action) {
		res.Status, res.Detail = StatusSkipped, "action is not in apply.allowed_actions"
		return res
	}
	if err := ownershipErr(cfg); err != nil {
		res.Status, res.Detail = StatusSkipped, err.Error()
		return res
	}
	head := rec.Evidence.HeadSHA
	var err error
	switch a.Action {
	case ActUpdateBranch:
		err = f.UpdateBranch(ctx, a.PR, head)
	case ActRerunFailed:
		err = rerunFailed(ctx, f, cfg.Rules, head)
	case ActMerge:
		if err = revalidate(ctx, f, cfg, base, rec); err == nil {
			err = f.Merge(ctx, a.PR, head, cfg.Rules.Merge.Method)
		}
	default:
		res.Status, res.Detail = StatusSkipped, "action has no executor"
		return res
	}
	if err != nil {
		res.Status, res.Detail = StatusError, err.Error()
		return res
	}
	res.Status = StatusApplied
	return res
}

func rerunFailed(ctx context.Context, f Forge, r *Rules, head string) error {
	cs, err := f.Checks(ctx, head)
	if err != nil {
		return err
	}
	seen := map[int64]bool{}
	for _, c := range cs {
		if c.Conclusion != CheckFailure || r.ignored(c.Name) || c.RunID == 0 || seen[c.RunID] {
			continue
		}
		seen[c.RunID] = true
		if err := f.RerunFailed(ctx, c.RunID); err != nil {
			return err
		}
	}
	if len(seen) == 0 {
		return errors.New("no failed run to re-run (head moved or checks have no run id)")
	}
	return nil
}

// revalidate refuses a merge unless the PR is still merge-ready at the head
// that was recommended. It re-reads the PR and its checks, bypassing the cache.
func revalidate(ctx context.Context, f Forge, cfg Config, base BaseRef, rec Recommendation) error {
	if rec.Class != ClassMergeReady {
		return fmt.Errorf("recommendation is %s, not merge-ready", rec.Class)
	}
	pr, err := f.PRDetail(ctx, rec.PR)
	if err != nil {
		return err
	}
	if pr.HeadSHA != rec.Evidence.HeadSHA {
		return errors.New("head moved since the recommendation, re-run unstick")
	}
	cs, err := f.Checks(ctx, pr.HeadSHA)
	if err != nil {
		return err
	}
	in := Input{PR: pr, Checks: cs, Base: base, Files: func() ([]string, error) { return f.Files(ctx, pr.Number) }}
	if now := cfg.Rules.Classify(in); now.Class != ClassMergeReady {
		return fmt.Errorf("no longer merge-ready: %s (%s)", now.Class, now.Reason)
	}
	return nil
}

// ApplyAction runs one planned action through the same allowlist and executors
// Apply uses. The loop command calls it for update-branch and rerun-failed so
// both commands share one code path.
func ApplyAction(ctx context.Context, f Forge, cfg Config, base BaseRef, rec Recommendation, a PlanAction) ApplyResult {
	cfg.fill()
	return applyOne(ctx, f, cfg, base, rec, a)
}

// Revalidate re-reads a PR and refuses unless it is still merge-ready at the
// head that was recommended. It bypasses the cache.
func Revalidate(ctx context.Context, f Forge, cfg Config, base BaseRef, rec Recommendation) error {
	cfg.fill()
	return revalidate(ctx, f, cfg, base, rec)
}
