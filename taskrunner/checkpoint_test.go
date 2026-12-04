package taskrunner_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/libforge/taskrunner/taskrunnertest"
)

func noopHandler(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) { return nil, nil }

// queued returns the rows of queue, oldest first.
func (f *fixture) queued(t *testing.T, queue string) []taskrunnertest.QueuedTask {
	t.Helper()
	tasks, err := taskrunnertest.Tasks(context.Background(), f.env.DB, f.env.Schema, queue)
	if err != nil {
		t.Fatal(err)
	}
	return tasks
}

// A checkpoint commits the task's writes and spawns so far, so a failure
// after it leaves them in place, while what came after it is dropped with
// the failed task.
func TestCheckpointOutlivesAFailure(t *testing.T) {
	f := newFixture(t, 1)
	boom := errors.New("boom")
	f.handle(t, qMiddle, "noop", noopHandler)
	f.handle(t, qTop, "add", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
		if err := ex.Write(ctx, `INSERT INTO `+f.env.Table("items")+` (k, v) VALUES ('a', 1) ON CONFLICT (k) DO NOTHING`); err != nil {
			return nil, err
		}
		later := time.Now().Add(time.Hour)
		if _, err := ex.Submit(ctx, taskrunner.Spec{Queue: qMiddle, Subject: "s", Action: "noop", NotBefore: &later}); err != nil {
			return nil, err
		}
		if err := ex.Checkpoint(ctx); err != nil {
			return nil, err
		}
		if err := ex.Write(ctx, `INSERT INTO `+f.env.Table("items")+` (k, v) VALUES ('b', 2)`); err != nil {
			return nil, err
		}
		return nil, boom
	})
	f.start(t)
	ctx := waitCtx(t)

	_, err := f.r.Run(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "add"})
	if !errors.Is(err, boom) {
		t.Fatalf("Run error %v, want boom", err)
	}

	if v, ok := f.item(t, "a"); !ok || v != 1 {
		t.Errorf("item a = %d, %v; want 1, true: the checkpointed write", v, ok)
	}
	if _, ok := f.item(t, "b"); ok {
		t.Error("the failed task's write after the checkpoint committed")
	}
	spawned := f.queued(t, qMiddle)
	if len(spawned) != 1 || spawned[0].State != "pending" {
		t.Errorf("spawned tasks = %+v, want one pending noop", spawned)
	}
}

// A tree run again after a failed commit lists its checkpointed writes and
// spawns again, and they land once: a spawn gets the ID it got before, so
// its row is kept rather than inserted twice.
func TestCheckpointRunsAgainOnce(t *testing.T) {
	f := newFixture(t, 1)
	f.handle(t, qMiddle, "noop", noopHandler)
	var runs atomic.Int32
	var ids []taskrunner.TaskID
	f.handle(t, qTop, "add", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
		run := runs.Add(1)
		if err := ex.Write(ctx, `INSERT INTO `+f.env.Table("items")+` (k, v) VALUES ('a', $1) ON CONFLICT (k) DO UPDATE SET v = EXCLUDED.v`, run); err != nil {
			return nil, err
		}
		later := time.Now().Add(time.Hour)
		id, err := ex.Submit(ctx, taskrunner.Spec{Queue: qMiddle, Subject: "s", Action: "noop", NotBefore: &later})
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
		if err := ex.Checkpoint(ctx); err != nil {
			return nil, err
		}
		if run == 1 {
			// Affects no row, so the commit fails and the tree runs again.
			if err := ex.WriteConditional(ctx, `UPDATE `+f.env.Table("items")+` SET v = v WHERE k = 'missing'`); err != nil {
				return nil, err
			}
		}
		return []byte("ok"), ex.Write(ctx, `INSERT INTO `+f.env.Table("items")+` (k, v) VALUES ('c', 1)`)
	})
	f.start(t)
	ctx := waitCtx(t)

	res, err := f.r.Run(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "add"})
	if err != nil || string(res) != "ok" {
		t.Fatalf("Run = %q, %v; want ok", res, err)
	}

	if n := runs.Load(); n != 2 {
		t.Fatalf("handler ran %d times, want 2", n)
	}
	if len(ids) != 2 || ids[0] != ids[1] {
		t.Errorf("spawn IDs across runs = %v, want the same ID twice", ids)
	}
	if v, ok := f.item(t, "a"); !ok || v != 2 {
		t.Errorf("item a = %d, %v; want 2, true: the second run's checkpoint", v, ok)
	}
	if _, ok := f.item(t, "c"); !ok {
		t.Error("the task's final write did not commit")
	}
	spawned := f.queued(t, qMiddle)
	if len(spawned) != 1 || spawned[0].ID != ids[0] {
		t.Errorf("spawned tasks = %+v, want the one noop", spawned)
	}
}

// A batch has no task of its own to name its spawns by, so it cannot
// checkpoint.
func TestCheckpointRefusedInABatch(t *testing.T) {
	f := newFixture(t, 1)
	err := f.r.HandleBatch(qTop, "register", 3, func(ctx context.Context, ex *taskrunner.Exec, tasks []taskrunner.Task) ([]taskrunner.Outcome, error) {
		return nil, taskrunner.Permanent(ex.Checkpoint(ctx))
	})
	if err != nil {
		t.Fatal(err)
	}
	f.migrate(t)
	ctx := waitCtx(t)
	id, err := f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "space", Action: "register"})
	if err != nil {
		t.Fatal(err)
	}
	f.start(t)

	var failed *taskrunner.HandlerError
	if _, err := f.r.Wait(ctx, qTop, id); !errors.As(err, &failed) || !strings.Contains(failed.Message, taskrunner.ErrNoCheckpoint.Error()) {
		t.Fatalf("Wait error %v, want the handler's ErrNoCheckpoint", err)
	}
}

// A sync child's writes commit with its parent, so it cannot checkpoint.
func TestCheckpointRefusedInAChild(t *testing.T) {
	f := newFixture(t, 1)
	f.handle(t, qMiddle, "child", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
		return nil, ex.Checkpoint(ctx)
	})
	f.handle(t, qTop, "parent", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
		return ex.Run(ctx, taskrunner.Spec{Queue: qMiddle, Subject: "c", Action: "child"})
	})
	f.start(t)

	_, err := f.r.Run(waitCtx(t), taskrunner.Spec{Queue: qTop, Subject: "p", Action: "parent"})
	if !errors.Is(err, taskrunner.ErrNoCheckpoint) {
		t.Fatalf("Run error %v, want ErrNoCheckpoint", err)
	}
}

// RunTask returns the task's ID with its outcome, whichever that is.
func TestRunTaskReturnsTheID(t *testing.T) {
	f := newFixture(t, 1)
	boom := errors.New("boom")
	f.handle(t, qTop, "put", f.put())
	f.handle(t, qTop, "fail", func(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) { return nil, boom })
	f.start(t)
	ctx := waitCtx(t)

	id, res, err := f.r.RunTask(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "put", Args: []byte("7")})
	if err != nil || string(res) != "7" {
		t.Fatalf("RunTask = %q, %v; want 7", res, err)
	}
	failedID, _, err := f.r.RunTask(ctx, taskrunner.Spec{Queue: qTop, Subject: "s", Action: "fail"})
	if !errors.Is(err, boom) {
		t.Fatalf("RunTask error %v, want boom", err)
	}

	states := map[taskrunner.TaskID]string{}
	for _, task := range f.queued(t, qTop) {
		states[task.ID] = task.State
	}
	if states[id] != "succeeded" || states[failedID] != "failed" {
		t.Errorf("states by returned ID = %v; want %s succeeded and %s failed", states, id, failedID)
	}
}

// A handler may read a row it checkpointed: it is committed, so both of the
// own-writes check's runs see it.
func TestCheckOwnWritesAllowsReadsAfterACheckpoint(t *testing.T) {
	taskrunnertest.CheckOwnWrites(t, taskrunnertest.Case{
		Queues: []taskrunner.QueueOptions{{Name: qTop}},
		Setup: func(ctx context.Context, env taskrunnertest.Env, r *taskrunner.Runner) error {
			if _, err := env.DB.Exec(ctx, `CREATE TABLE `+env.Table("items")+` (k text PRIMARY KEY, v int NOT NULL)`); err != nil {
				return err
			}
			return r.Handle(qTop, "add", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
				if err := ex.Write(ctx, `INSERT INTO `+env.Table("items")+` (k, v) VALUES ('a', 1) ON CONFLICT (k) DO NOTHING`); err != nil {
					return nil, err
				}
				if err := ex.Checkpoint(ctx); err != nil {
					return nil, err
				}
				var v int
				if err := ex.DB().QueryRow(ctx, `SELECT v FROM `+env.Table("items")+` WHERE k = 'a'`).Scan(&v); err != nil {
					return nil, err
				}
				return []byte{byte(v)}, ex.Write(ctx, `INSERT INTO `+env.Table("items")+` (k, v) VALUES ('b', $1)`, v+1)
			})
		},
		Spec: taskrunner.Spec{Queue: qTop, Subject: "s", Action: "add"},
		State: func(ctx context.Context, env taskrunnertest.Env) (any, error) {
			var a, b int
			err := env.DB.QueryRow(ctx, `SELECT a.v, b.v FROM `+env.Table("items")+` a, `+env.Table("items")+` b WHERE a.k = 'a' AND b.k = 'b'`).Scan(&a, &b)
			return [2]int{a, b}, err
		},
	})
}

// A spawn's ID names the spawn itself, so a batch run again with another
// member, or with its spawns in another order, keeps every spawn: here a
// fails before spawning while b spawns, then a's retry runs with c, and all
// three spawns are queued.
func TestBatchSpawnsAreKeptAcrossRuns(t *testing.T) {
	f := newFixture(t, 1)
	f.handle(t, qMiddle, "noop", noopHandler)
	var runs atomic.Int32
	retry := taskrunner.RetryPolicy{First: 200 * time.Millisecond, Attempts: 2, HoldsSubject: true}
	err := f.r.HandleBatch(qTop, "register", 3, func(ctx context.Context, ex *taskrunner.Exec, tasks []taskrunner.Task) ([]taskrunner.Outcome, error) {
		run := runs.Add(1)
		outcomes := make([]taskrunner.Outcome, len(tasks))
		for i, task := range tasks {
			if run == 1 && string(task.Args) == "a" {
				outcomes[i].Err = errors.New("not yet")
				continue
			}
			later := time.Now().Add(time.Hour)
			if _, err := ex.Submit(ctx, taskrunner.Spec{Queue: qMiddle, Subject: string(task.Args), Action: "noop", Args: task.Args, NotBefore: &later}); err != nil {
				return nil, err
			}
		}
		return outcomes, nil
	}, taskrunner.WithRetry(retry))
	if err != nil {
		t.Fatal(err)
	}
	f.migrate(t)
	ctx := waitCtx(t)
	ids := map[string]taskrunner.TaskID{}
	for _, a := range []string{"a", "b"} {
		if ids[a], err = f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "space", Action: "register", Args: []byte(a)}); err != nil {
			t.Fatal(err)
		}
	}
	f.start(t)
	if _, err := f.r.Wait(ctx, qTop, ids["b"]); err != nil {
		t.Fatal(err)
	}
	// c waits behind a's retry, and runs in its batch.
	if ids["c"], err = f.r.Submit(ctx, taskrunner.Spec{Queue: qTop, Subject: "space", Action: "register", Args: []byte("c")}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"a", "c"} {
		if _, err := f.r.Wait(ctx, qTop, ids[a]); err != nil {
			t.Fatalf("wait for %s: %v", a, err)
		}
	}

	if n := runs.Load(); n != 2 {
		t.Fatalf("batch handler ran %d times, want 2", n)
	}
	var spawned []string
	for _, task := range f.queued(t, qMiddle) {
		spawned = append(spawned, string(task.Args))
	}
	slices.Sort(spawned)
	if want := []string{"a", "b", "c"}; !slices.Equal(spawned, want) {
		t.Errorf("spawned noops = %v, want %v", spawned, want)
	}
}

// A checkpointed replacement's child may run before the tree commits. A run
// of the tree again then submits the same ID, which names a row the
// replacement's own conflict no longer matches, and the row is kept.
func TestCheckpointedReplacementIsKeptOnceItsChildRan(t *testing.T) {
	f := newFixture(t, 1)
	f.handle(t, qMiddle, "noop", noopHandler)
	var runs atomic.Int32
	f.handle(t, qTop, "add", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
		run := runs.Add(1)
		now := time.Now()
		id, err := ex.Submit(ctx, taskrunner.Spec{Queue: qMiddle, Subject: "r", Action: "noop", NotBefore: &now, Replace: true})
		if err != nil {
			return nil, err
		}
		if err := ex.Checkpoint(ctx); err != nil {
			return nil, err
		}
		if run == 1 {
			if _, err := f.r.Wait(ctx, qMiddle, id); err != nil {
				return nil, err
			}
			// Affects no row, so the commit fails and the tree runs again.
			if err := ex.WriteConditional(ctx, `UPDATE `+f.env.Table("items")+` SET v = v WHERE k = 'missing'`); err != nil {
				return nil, err
			}
		}
		return []byte("ok"), nil
	})
	f.start(t)

	res, err := f.r.Run(waitCtx(t), taskrunner.Spec{Queue: qTop, Subject: "s", Action: "add"})
	if err != nil || string(res) != "ok" {
		t.Fatalf("Run = %q, %v; want ok", res, err)
	}
	if n := runs.Load(); n != 2 {
		t.Fatalf("handler ran %d times, want 2", n)
	}
	spawned := f.queued(t, qMiddle)
	if len(spawned) != 1 || spawned[0].State != "succeeded" {
		t.Errorf("spawned tasks = %+v, want the one noop, succeeded", spawned)
	}
}

// A handler may checkpoint more than once: each checkpoint commits what was
// listed since the last, and a failure after the second keeps both.
func TestCheckpointTwice(t *testing.T) {
	f := newFixture(t, 1)
	boom := errors.New("boom")
	f.handle(t, qMiddle, "noop", noopHandler)
	f.handle(t, qTop, "add", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
		later := time.Now().Add(time.Hour)
		for _, step := range []string{"a", "b"} {
			if err := ex.Write(ctx, `INSERT INTO `+f.env.Table("items")+` (k, v) VALUES ($1, 1) ON CONFLICT (k) DO NOTHING`, step); err != nil {
				return nil, err
			}
			if _, err := ex.Submit(ctx, taskrunner.Spec{Queue: qMiddle, Subject: step, Action: "noop", NotBefore: &later}); err != nil {
				return nil, err
			}
			if err := ex.Checkpoint(ctx); err != nil {
				return nil, err
			}
		}
		if err := ex.Write(ctx, `INSERT INTO `+f.env.Table("items")+` (k, v) VALUES ('c', 1)`); err != nil {
			return nil, err
		}
		return nil, boom
	})
	f.start(t)

	_, err := f.r.Run(waitCtx(t), taskrunner.Spec{Queue: qTop, Subject: "s", Action: "add"})
	if !errors.Is(err, boom) {
		t.Fatalf("Run error %v, want boom", err)
	}

	for _, k := range []string{"a", "b"} {
		if _, ok := f.item(t, k); !ok {
			t.Errorf("checkpointed item %s missing", k)
		}
	}
	if _, ok := f.item(t, "c"); ok {
		t.Error("the failed task's write after the second checkpoint committed")
	}
	var spawned []string
	for _, task := range f.queued(t, qMiddle) {
		spawned = append(spawned, task.Subject)
	}
	slices.Sort(spawned)
	if want := []string{"a", "b"}; !slices.Equal(spawned, want) {
		t.Errorf("spawned noops = %v, want %v", spawned, want)
	}
}

// A spawn's ID is derived from the task that submits it, so two sync
// children submitting the same spec keep both, even when the first skips
// its spawn on a run of the tree again, having found its checkpointed rows
// in place.
func TestChildrenSpawnsAreTheirOwn(t *testing.T) {
	f := newFixture(t, 1)
	f.handle(t, qBottom, "noop", noopHandler)
	later := time.Now().Add(time.Hour)
	follow := taskrunner.Spec{Queue: qBottom, Subject: "s", Action: "noop", NotBefore: &later}
	f.handle(t, qMiddle, "first", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
		if _, done := f.item(t, "first"); done {
			return nil, nil // the checkpoint committed this child's work
		}
		if err := ex.Write(ctx, `INSERT INTO `+f.env.Table("items")+` (k, v) VALUES ('first', 1)`); err != nil {
			return nil, err
		}
		_, err := ex.Submit(ctx, follow)
		return nil, err
	})
	f.handle(t, qMiddle, "second", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
		_, err := ex.Submit(ctx, follow)
		return nil, err
	})
	var runs atomic.Int32
	f.handle(t, qTop, "parent", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
		if _, err := ex.Run(ctx, taskrunner.Spec{Queue: qMiddle, Subject: "a", Action: "first"}); err != nil {
			return nil, err
		}
		if err := ex.Checkpoint(ctx); err != nil {
			return nil, err
		}
		if _, err := ex.Run(ctx, taskrunner.Spec{Queue: qMiddle, Subject: "b", Action: "second"}); err != nil {
			return nil, err
		}
		if runs.Add(1) == 1 {
			// Affects no row, so the commit fails and the tree runs again.
			return nil, ex.WriteConditional(ctx, `UPDATE `+f.env.Table("items")+` SET v = v WHERE k = 'missing'`)
		}
		return nil, nil
	})
	f.start(t)

	if _, err := f.r.Run(waitCtx(t), taskrunner.Spec{Queue: qTop, Subject: "p", Action: "parent"}); err != nil {
		t.Fatal(err)
	}
	if n := runs.Load(); n != 2 {
		t.Fatalf("parent ran %d times, want 2", n)
	}
	if spawned := f.queued(t, qBottom); len(spawned) != 2 {
		t.Errorf("spawned noops = %+v, want one for each child", spawned)
	}
}
