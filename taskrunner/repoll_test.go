package taskrunner_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap/zaptest"

	"github.com/fil-forge/libforge/taskrunner"
)

// beforeRelease calls a hook once, before the next lease release sent on its
// own.
type beforeRelease struct {
	taskrunner.DB
	mu   sync.Mutex
	hook func()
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
