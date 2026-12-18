package taskrunner_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap/zaptest"

	"github.com/fil-forge/libforge/taskrunner"
)

// beforeRelease calls a hook once, before the next lease release sent on its
// own, another once, after the next statement that takes a lease for a Run
// caller has answered, a third once, before the next poll for due tasks is
// sent, and a fourth once, after the next Run caller's task is inserted.
type beforeRelease struct {
	taskrunner.DB
	mu          sync.Mutex
	hook        func()
	afterTake   func()
	beforePoll  func()
	afterInsert func()
	// polls counts the polls for due tasks sent.
	polls atomic.Int64
}

func (d *beforeRelease) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "SELECT d.subject FROM") {
		d.polls.Add(1)
		d.mu.Lock()
		before := d.beforePoll
		d.beforePoll = nil
		d.mu.Unlock()
		if before != nil {
			before()
		}
	}
	return d.DB.Query(ctx, sql, args...)
}

func (d *beforeRelease) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := d.DB.QueryRow(ctx, sql, args...)
	if strings.Contains(sql, "LEFT JOIN claimed ON true") {
		d.mu.Lock()
		after := d.afterTake
		d.afterTake = nil
		d.mu.Unlock()
		if after != nil {
			return pausedRow{Row: row, after: after}
		}
	}
	if strings.Contains(sql, "RETURNING seq, created") {
		d.mu.Lock()
		after := d.afterInsert
		d.afterInsert = nil
		d.mu.Unlock()
		if after != nil {
			return pausedRow{Row: row, after: after}
		}
	}
	return row
}

func (d *beforeRelease) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, "DELETE FROM") && strings.Contains(sql, "_leases") {
		d.mu.Lock()
		hook := d.hook
		d.hook = nil
		d.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	return d.DB.Exec(ctx, sql, args...)
}

// repollInterval is the poll interval of newRepollFixture's runner: long
// enough that a task run within repollWithin of becoming runnable was not
// found by the timer.
const (
	repollInterval = time.Minute
	repollWithin   = 5 * time.Second
)

// newRepollFixture returns a fixture whose runner polls on its timer only
// once a minute, so that what its workers run sooner they were woken for. Its
// queues have a worker to spare: a poll that fills every free worker has the
// workers poll again in any case.
func newRepollFixture(t *testing.T) (*fixture, *beforeRelease) {
	t.Helper()
	f := newFixture(t, 1)
	db := &beforeRelease{DB: f.env.DB}
	r, err := taskrunner.New(db, taskrunner.Options{
		Schema: f.env.Schema,
		Queues: []taskrunner.QueueOptions{
			{Name: qTop, Workers: 2}, {Name: qMiddle, Workers: 2}, {Name: qBottom, Workers: 2},
		},
		PollInterval: repollInterval,
		Logger:       zaptest.NewLogger(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.r = r
	return f, db
}

// awaitTask fails unless the task finishes within repollWithin.
func awaitTask(t *testing.T, f *fixture, id taskrunner.TaskID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), repollWithin)
	defer cancel()
	if _, err := f.r.Wait(ctx, qTop, id); err != nil {
		t.Fatalf("the task submitted to the held subject = %v after %v, want it run once the subject was let go of (the poll interval is %v)", err, repollWithin, repollInterval)
	}
}

// A task submitted to a subject while a Run caller holds it is passed over
// by the poll its submit asks for. The caller's release polls again, so the
// task does not wait for the poll timer.
func TestATaskSubmittedBehindARunCallerRunsWhenTheCallerLetsGo(t *testing.T) {
	f, _ := newRepollFixture(t)
	held, release := make(chan struct{}), make(chan struct{})
	f.handle(t, qTop, "hold", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
		close(held)
		<-release
		return nil, nil
	})
	f.handle(t, qTop, "step", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
		return nil, nil
	})
	f.start(t)
	ctx := waitCtx(t)
	done := make(chan error, 1)
	go func() {
		_, err := f.r.Run(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "hold"})
		done <- err
	}()
	<-held
	id, err := f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "step"})
	if err != nil {
		t.Fatal(err)
	}
	// Let the submit's poll pass over the held subject.
	time.Sleep(100 * time.Millisecond)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	awaitTask(t, f, id)
}

// A task submitted to a subject after its worker last looked for one, and
// before the worker lets the subject go, is passed over by the poll its
// submit asks for. The worker polls again once it has let go.
func TestATaskSubmittedAsAWorkerLetsGoRunsWithoutWaitingForThePollTimer(t *testing.T) {
	f, db := newRepollFixture(t)
	f.handle(t, qTop, "step", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
		return nil, nil
	})
	f.start(t)
	ctx := waitCtx(t)

	second := make(chan taskrunner.TaskID, 1)
	db.mu.Lock()
	db.hook = func() {
		id, err := f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "step"})
		if err != nil {
			t.Error(err)
		}
		// Let the submit's poll pass over the subject the worker still has.
		time.Sleep(100 * time.Millisecond)
		second <- id
	}
	db.mu.Unlock()
	first, err := f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "step"})
	if err != nil {
		t.Fatal(err)
	}
	awaitTask(t, f, first)
	select {
	case id := <-second:
		awaitTask(t, f, id)
	case <-time.After(repollWithin):
		t.Fatal("the worker never released the first task's lease")
	}
}

// A task submitted to a subject just after a Run caller's lease on it lands,
// before the caller has its hold in hand, is passed over like any submitted
// later, and the caller's release polls again for it too.
func TestATaskSubmittedAsARunCallerTakesItsLeaseRunsWhenTheCallerLetsGo(t *testing.T) {
	f, db := newRepollFixture(t)
	f.handle(t, qTop, "step", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
		return nil, nil
	})
	f.start(t)
	ctx := waitCtx(t)

	behind := make(chan taskrunner.TaskID, 1)
	db.mu.Lock()
	db.afterTake = func() {
		id, err := f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "step"})
		if err != nil {
			t.Error(err)
		}
		// Let the submit's poll pass over the leased subject.
		time.Sleep(100 * time.Millisecond)
		behind <- id
	}
	db.mu.Unlock()
	if _, err := f.r.Run(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "step"}); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-behind:
		awaitTask(t, f, id)
	default:
		t.Fatal("the Run caller took no lease")
	}
}

// A task can be submitted behind a Run caller's own before the caller takes
// its subject's lease, and the poll its submit asks for run once the lease
// is in place and pass over the subject. The caller's release polls again
// for it.
func TestAPollThatRunsAsARunCallerTakesItsLeaseIsRunAgainWhenTheCallerLetsGo(t *testing.T) {
	f, db := newRepollFixture(t)
	f.handle(t, qTop, "step", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
		return nil, nil
	})
	f.start(t)
	ctx := waitCtx(t)
	// The runner's first poll, made as it starts, is over.
	time.Sleep(200 * time.Millisecond)

	// The task is submitted once the caller's own is queued, and the poll
	// that asks for waits until the caller's lease is in.
	polling, leased := make(chan struct{}), make(chan struct{})
	behind := make(chan taskrunner.TaskID, 1)
	db.mu.Lock()
	db.afterInsert = func() {
		id, err := f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "step"})
		if err != nil {
			t.Error(err)
		}
		behind <- id
		select {
		case <-polling:
		case <-ctx.Done():
			t.Error("the submit asked for no poll")
		}
	}
	db.beforePoll = func() {
		close(polling)
		<-leased
	}
	db.afterTake = func() {
		close(leased)
		// Let the poll pass over the leased subject.
		time.Sleep(100 * time.Millisecond)
	}
	db.mu.Unlock()

	if _, err := f.r.Run(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "step"}); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-behind:
		awaitTask(t, f, id)
	default:
		t.Fatal("the Run caller queued no task")
	}
}

// Letting go of a subject that nothing was submitted on costs no poll, even
// when polls ran for other subjects while it was held.
func TestLettingGoOfASubjectNothingWaitsOnDoesNotPoll(t *testing.T) {
	f, db := newRepollFixture(t)
	started, finish := make(chan struct{}), make(chan struct{})
	f.handle(t, qTop, "hold", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
		close(started)
		<-finish
		return nil, nil
	})
	f.handle(t, qTop, "step", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
		return nil, nil
	})
	f.start(t)
	ctx := waitCtx(t)

	held := make(chan error, 1)
	go func() {
		_, err := f.r.Run(ctx, taskrunner.Spec{Queue: qTop, Subject: "held", Action: "hold"})
		held <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the Run caller's task never started")
	}
	// A worker runs another subject's task meanwhile, and lets go of it.
	id, err := f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "other", Action: "step"})
	if err != nil {
		t.Fatal(err)
	}
	awaitTask(t, f, id)
	time.Sleep(300 * time.Millisecond)
	before := db.polls.Load()

	close(finish)
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if got := db.polls.Load() - before; got != 0 {
		t.Errorf("%d polls after the subject was let go of, want none: nothing was submitted on it", got)
	}
}

// A task that holds a subject for a sync child, submits a task on that
// subject and checkpoints has the task passed over by the poll its
// checkpoint asks for. Letting go of the child's subject polls again for it.
func TestATaskATreeCheckpointsOnItsChildsSubjectRunsWhenTheTreeLetsGo(t *testing.T) {
	f, db := newRepollFixture(t)
	f.handle(t, qMiddle, "child", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
		return nil, nil
	})
	ran := make(chan struct{})
	f.handle(t, qMiddle, "step", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
		close(ran)
		return nil, nil
	})
	f.handle(t, qTop, "parent", func(ctx context.Context, ex *taskrunner.Exec, _ taskrunner.Task) ([]byte, error) {
		if _, err := ex.Run(ctx, taskrunner.Spec{Queue: qMiddle, Subject: "c", Action: "child"}); err != nil {
			return nil, err
		}
		if _, err := ex.Submit(ctx, taskrunner.Spec{Queue: qMiddle, Subject: "c", Action: "step"}); err != nil {
			return nil, err
		}
		polled := make(chan struct{})
		db.mu.Lock()
		db.beforePoll = func() { close(polled) }
		db.mu.Unlock()
		if err := ex.Checkpoint(ctx); err != nil {
			return nil, err
		}
		// Keep the child's subject until the checkpoint's poll has passed
		// over it.
		select {
		case <-polled:
			time.Sleep(100 * time.Millisecond)
		case <-ctx.Done():
			return nil, errors.New("the checkpoint asked for no poll")
		}
		return nil, nil
	})
	f.start(t)
	ctx := waitCtx(t)
	// The runner's first polls, made as it starts, are over.
	time.Sleep(200 * time.Millisecond)

	if _, err := f.r.Run(ctx, taskrunner.Spec{Queue: qTop, Subject: "p", Action: "parent"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ran:
	case <-time.After(repollWithin):
		t.Fatalf("the task submitted on the child's subject had not run after %v, want it run once the tree let go (the poll interval is %v)", repollWithin, repollInterval)
	}
}
