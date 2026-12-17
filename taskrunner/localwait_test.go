package taskrunner_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap/zaptest"

	"github.com/fil-forge/libforge/taskrunner"
)

// taskReads counts the reads of task rows that waiters make.
type taskReads struct {
	taskrunner.DB
	n atomic.Int64
}

func (d *taskReads) count(sql string) {
	if strings.Contains(sql, "state, result, error, node FROM") {
		d.n.Add(1)
	}
}

func (d *taskReads) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	d.count(sql)
	return d.DB.QueryRow(ctx, sql, args...)
}

func (d *taskReads) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	d.count(sql)
	return d.DB.Query(ctx, sql, args...)
}

// localWaitNode is the node of the runner newLocalWaitFixture returns.
const localWaitNode = "a"

// newLocalWaitFixture returns a fixture whose runner is named localWaitNode,
// polls every 20ms, and checks tasks placed on its node every local. Its
// waiters' reads of task rows are counted.
func newLocalWaitFixture(t *testing.T, local time.Duration) (*fixture, *taskReads) {
	t.Helper()
	f := newFixture(t, 1)
	db := &taskReads{DB: f.env.DB}
	r, err := taskrunner.New(db, taskrunner.Options{
		Schema: f.env.Schema,
		Queues: []taskrunner.QueueOptions{
			{Name: qTop, Workers: 1}, {Name: qMiddle, Workers: 1}, {Name: qBottom, Workers: 1},
		},
		LeaseTTL:          time.Second,
		PollInterval:      20 * time.Millisecond,
		LocalPollInterval: local,
		Node:              localWaitNode,
		Logger:            zaptest.NewLogger(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.r = r
	return f, db
}

// A Run caller behind another on its subject reads its task once a poll
// interval, to find a cancel made by another instance. For a task placed on
// its own node it reads once, and is woken for its turn.
func TestRunBehindAnotherReadsATaskPlacedHereOnce(t *testing.T) {
	here := localWaitNode
	for _, tc := range []struct {
		name string
		node *string
		ok   func(reads int64) bool
		want string
	}{
		{"placed here", &here, func(n int64) bool { return n <= 2 }, "at most 2"},
		{"placed nowhere", nil, func(n int64) bool { return n >= 5 }, "at least 5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, db := newLocalWaitFixture(t, time.Hour)
			started, release := make(chan struct{}, 2), make(chan struct{})
			f.handle(t, qTop, "step", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
				started <- struct{}{}
				<-release
				return nil, nil
			})
			f.start(t)
			ctx := waitCtx(t)
			spec := taskrunner.Spec{Queue: qTop, Subject: "s", Action: "step", Node: tc.node}
			errs := make(chan error, 2)
			go func() { _, err := f.r.Run(ctx, spec); errs <- err }()
			<-started
			before := db.n.Load()
			go func() { _, err := f.r.Run(ctx, spec); errs <- err }()

			time.Sleep(300 * time.Millisecond)
			if n := db.n.Load() - before; !tc.ok(n) {
				t.Errorf("the caller behind read its task %d times in 15 poll intervals, want %s", n, tc.want)
			}
			close(release)
			for range 2 {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// Wait and WaitAll back off to the local interval for a task placed on this
// node, and are still woken when the task ends in this process.
func TestWaitBacksOffFurtherForATaskPlacedHere(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait func(ctx context.Context, r *taskrunner.Runner, id taskrunner.TaskID) error
	}{
		{"Wait", func(ctx context.Context, r *taskrunner.Runner, id taskrunner.TaskID) error {
			_, err := r.Wait(ctx, qTop, id)
			return err
		}},
		{"WaitAll", func(ctx context.Context, r *taskrunner.Runner, id taskrunner.TaskID) error {
			got, err := r.WaitAll(ctx, qTop, id)
			if err != nil {
				return err
			}
			return got[id].Err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, db := newLocalWaitFixture(t, time.Hour)
			f.handle(t, qTop, "step", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
				return nil, nil
			})
			f.start(t)
			ctx := waitCtx(t)
			here, later := localWaitNode, time.Now().Add(time.Hour)
			id, err := f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "step", Node: &here, NotBefore: &later})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- tc.wait(ctx, f.r, id) }()

			// The waits double from 5ms, so 500ms holds 7 reads; at the poll
			// interval it would hold more than 20.
			time.Sleep(500 * time.Millisecond)
			if n := db.n.Load(); n > 10 {
				t.Errorf("read the task %d times in 500ms, want at most 10", n)
			}
			// The wait after the eighth read lasts 640ms, so a cancel made as
			// that wait starts ends it within 300ms only by waking the waiter.
			for db.n.Load() < 8 {
				time.Sleep(time.Millisecond)
			}
			if err := f.r.Cancel(ctx, qTop, id); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if !errors.Is(err, taskrunner.ErrCancelled) {
					t.Fatalf("the wait ended with %v, want ErrCancelled", err)
				}
			case <-time.After(300 * time.Millisecond):
				t.Fatal("the wait was not woken by a cancel in its own process")
			}
		})
	}
}

// A cancel made by another process wakes no waiter here: the waiter's own
// check finds it, within the local interval.
func TestWaitFindsAnotherProcessCancelOfATaskPlacedHere(t *testing.T) {
	f, _ := newLocalWaitFixture(t, 100*time.Millisecond)
	f.handle(t, qTop, "step", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
		return nil, nil
	})
	f.start(t)
	ctx := waitCtx(t)
	here, later := localWaitNode, time.Now().Add(time.Hour)
	id, err := f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "step", Node: &here, NotBefore: &later})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := f.r.Wait(ctx, qTop, id); done <- err }()

	time.Sleep(400 * time.Millisecond)
	if err := f.peer(t, "b", 0).Cancel(ctx, qTop, id); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, taskrunner.ErrCancelled) {
			t.Fatalf("the wait ended with %v, want ErrCancelled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not find the cancel")
	}
}
