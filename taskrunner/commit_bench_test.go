package taskrunner_test

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/libforge/taskrunner/taskrunnertest"
	"go.uber.org/zap"
)

// BenchmarkCommit runs a root task whose handler makes n writes and one
// spawn, through a sync Run, and measures the whole run: the lease, the
// handler, and the commit of its write list.
func BenchmarkCommit(b *testing.B) {
	for _, n := range []int{1, 4, 16, 64} {
		b.Run(fmt.Sprintf("writes=%d", n), func(b *testing.B) {
			env := taskrunnertest.NewEnv(b)
			ctx := context.Background()
			r, err := taskrunner.New(env.DB, taskrunner.Options{
				Schema: env.Schema,
				Queues: []taskrunner.QueueOptions{
					{Name: qTop, Workers: 1},
					{Name: qMiddle, Workers: 0},
				},
				LeaseTTL:     10 * time.Second,
				PollInterval: 10 * time.Millisecond,
				Logger:       zap.NewNop(),
			})
			if err != nil {
				b.Fatal(err)
			}
			if _, err := env.DB.Exec(ctx, `CREATE TABLE `+env.Table("items")+` (k text PRIMARY KEY, v int NOT NULL)`); err != nil {
				b.Fatal(err)
			}
			later := time.Now().Add(time.Hour)
			err = r.Handle(qTop, "put", func(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
				for i := 0; i < n; i++ {
					if err := ex.Write(ctx, `INSERT INTO `+env.Table("items")+` (k, v) VALUES ($1, $2)
						ON CONFLICT (k) DO UPDATE SET v = EXCLUDED.v`, task.Subject+"/"+strconv.Itoa(i), i); err != nil {
						return nil, err
					}
				}
				_, err := ex.Submit(ctx, taskrunner.Spec{Queue: qMiddle, Subject: task.Subject, Action: "noop", NotBefore: &later})
				return nil, err
			})
			if err != nil {
				b.Fatal(err)
			}
			if err := r.Handle(qMiddle, "noop", noopHandler); err != nil {
				b.Fatal(err)
			}
			if err := r.Migrate(ctx); err != nil {
				b.Fatal(err)
			}
			if err := r.Start(ctx); err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = r.Stop(context.Background()) })

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := r.Run(ctx, taskrunner.Spec{Queue: qTop, Subject: "s" + strconv.Itoa(i%8), Action: "put"}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
