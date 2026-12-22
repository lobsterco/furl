package repo

import "context"

// mergeAcceptOurs merges ref and resolves any conflicts by keeping the current
// working-tree bytes (ours), matching the historical test-simulator behavior
// while exercising the real pending-merge -> resolve -> auto-commit lifecycle.
func mergeAcceptOurs(ctx context.Context, r *Repo, ref, message string) error {
	rep, err := r.Merge(ctx, MergeOptions{Ref: ref, Message: message})
	if err != nil {
		return err
	}
	if rep.Pending {
		if _, err := r.ResolveMerge(ctx, nil); err != nil {
			return err
		}
	}
	return nil
}
