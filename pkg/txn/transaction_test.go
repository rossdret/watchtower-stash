package txn

import (
	"context"
	"errors"
	"testing"
)

type refusingCommit struct {
	calls      int
	rolledBack bool
	err        error
}

func (m *refusingCommit) Begin(ctx context.Context, _ bool) (context.Context, error) { return ctx, nil }
func (m *refusingCommit) Commit(context.Context) error                               { m.calls++; return m.err }
func (m *refusingCommit) Rollback(context.Context) error                             { m.rolledBack = true; return nil }
func (m *refusingCommit) IsLocked(error) bool                                        { return false }

func TestFailedCommitReportsFailureAndSuppressesPublication(t *testing.T) {
	diskError := errors.New("failed to persist transaction")
	for _, tt := range []struct {
		name   string
		before bool
	}{{"precommit", true}, {"commit", false}} {
		t.Run(tt.name, func(t *testing.T) {
			mgr := &refusingCommit{err: diskError}
			published, rolled, completed := false, false, false
			err := WithTxn(context.Background(), mgr, func(ctx context.Context) error {
				if tt.before {
					AddPreCommitHook(ctx, func(context.Context) error { return diskError })
				}
				AddPostCommitHook(ctx, func(context.Context) { published = true })
				AddPostRollbackHook(ctx, func(context.Context) { rolled = true })
				AddPostCompleteHook(ctx, func(context.Context) { completed = true })
				return nil
			})
			if !errors.Is(err, diskError) || published || !rolled || !completed || !mgr.rolledBack || (mgr.calls == 0) != tt.before {
				t.Fatalf("err=%v commits=%d published=%t rolledBack=%t rollbackHook=%t completed=%t", err, mgr.calls, published, mgr.rolledBack, rolled, completed)
			}
		})
	}
}
