package taskrunner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/zap"

	"github.com/fil-forge/libforge/taskrunner/internal/testhook"
)

func init() {
	testhook.ApplyWritesImmediately = func(o any) { o.(*Options).applyWritesImmediately = true }
}

// TaskID identifies a task within its queue.
type TaskID = uuid.UUID

// Task is a task as its handler sees it.
type Task struct {
	// ID identifies the task within its queue.
	ID TaskID
	// Queue is the queue the task belongs to.
	Queue string
	// Subject is what the task is serialized on: at most one task per
	// (queue, subject) runs at a time.
	Subject string
	// Action selects the handler that runs the task.
	Action string
	// Created is when the task was queued. A tree is as old as its first
	// task, and of two trees contending for the same subjects the older wins.
	Created time.Time
	// NotBefore, when set, is the earliest time the task may run.
	NotBefore *time.Time
	// Expires, when set, is the latest time the task may start. A task found
	// after it is recorded as expired without running.
	Expires *time.Time
	// Args are the action's arguments, which the runner never interprets.
	Args []byte
	// Attempt is how many earlier runs of the task failed and were retried.
	Attempt int
	// Node, when set, is the only instance that may run the task.
	Node *string

	seq  int64
	sync bool
}

// Spec describes a task to submit or spawn.
type Spec struct {
	// Queue is the queue to add the task to.
	Queue string
	// Subject is what the task is serialized on.
	Subject string
	// Action selects the handler, which must be registered with Handle.
	Action string
	// Args are the action's arguments.
	Args []byte
	// NotBefore, when set, delays the task. Only async tasks may be delayed.
	NotBefore *time.Time
	// Expires, when set, is the latest time the task may start.
	Expires *time.Time
	// Node, when set, places the task on one instance, the runner whose
	// Options.Node matches. Other instances never run it, and while it is its
	// subject's oldest due task they run none of the tasks behind it either.
	// Until its NotBefore passes it holds up nothing, as any delayed task. A
	// task that touches one instance's local state is placed there.
	Node *string
	// Replace submits the task as a replacement, which needs a NotBefore: if a
	// replacement with the same subject and action is pending and has not
	// started, whichever has the later NotBefore is kept and the other is
	// dropped.
	Replace bool
}

// Handler runs one task. ex records the task's writes and spawns, and runs
// its sync children. The returned bytes are the task's result, stored with it
// and returned to whoever runs or waits on it.
type Handler func(ctx context.Context, ex *Exec, task Task) ([]byte, error)

// DB is the database the runner keeps its queues in. *pgxpool.Pool satisfies
// it.
type DB interface {
	Querier
	Begin(ctx context.Context) (pgx.Tx, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Querier is what a handler reads through.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// QueueOptions configures one queue.
type QueueOptions struct {
	// Name names the queue: up to 40 lowercase letters, digits and hyphens,
	// starting with a letter.
	Name string
	// Workers is the most async tasks of the queue this process runs at once.
	// Zero runs none, leaving the queue's async tasks to other processes.
	Workers int
	// Retention is how long a task that succeeded, expired, was cancelled or
	// was resubmitted is kept after it finished. Defaults to 24 hours, and
	// must not be negative.
	Retention time.Duration
	// FailedRetention is how long a failed task is kept after it failed, for
	// inspection and replay. Zero keeps it until it is resubmitted, and it
	// must not be negative.
	FailedRetention time.Duration
}

// TasksTable returns the quoted name of queueName's tasks table in schema,
// for a reader outside the runner, such as a measurement of the queue. The
// columns are the runner's own and change only by a migration step.
func TasksTable(schema, queueName string) string {
	return pgx.Identifier{schema, tableStem(queueName) + "_tasks"}.Sanitize()
}

// tableStem is the stem of queueName's table and index names.
func tableStem(queueName string) string {
	return strings.ReplaceAll(queueName, "-", "_")
}

// Options configures a Runner.
type Options struct {
	// Schema is the Postgres schema the queue tables are created in.
	Schema string
	// Queues lists the queues in order. A task may run sync children only in
	// queues later in the list.
	Queues []QueueOptions
	// LeaseTTL is how long a subject's lease lasts without renewal. A crashed
	// process's tasks are resumed once it passes. Defaults to 30 seconds, and
	// must be at least a millisecond; a fraction of one is dropped.
	LeaseTTL time.Duration
	// PollInterval is how often each queue is checked for due tasks, and the
	// longest a waiter goes between checks of a task in another process.
	// Defaults to 1 second.
	PollInterval time.Duration
	// LocalPollInterval is the longest a waiter goes between checks of a
	// task placed on this runner's node. Only this process runs such a task,
	// and it wakes the task's waiters when the task ends, so the check is
	// left to find what no wake reports: a cancel made by another process or
	// in a caller's transaction (CancelTx), and a pending task a replacement
	// took. Defaults to 10 seconds, and is never less than PollInterval.
	LocalPollInterval time.Duration
	// RetentionInterval is how often finished tasks past their queue's
	// retention are deleted. Defaults to 1 minute.
	RetentionInterval time.Duration
	// DrainLimit is the most handler runs a worker makes on one subject
	// before releasing its lease. A batch is one run, whatever its size.
	// Defaults to 100.
	DrainLimit int
	// CommitAttempts is how many times a tree is run when its final commit
	// fails, before the task is left for resumption. Defaults to 3.
	CommitAttempts int
	// applyWritesImmediately runs each write as a handler makes it, in a
	// transaction held open for the whole tree, and routes the handlers'
	// reads through it. Only taskrunnertest.CheckOwnWrites sets it, through
	// testhook.
	applyWritesImmediately bool
	// Node names this instance for placement: the runner runs tasks placed
	// on it and tasks placed nowhere. Empty runs only tasks placed nowhere.
	Node string
	// Logger receives task failures and background errors. Defaults to a
	// no-op logger.
	Logger *zap.Logger
	// MeterProvider receives the runner's metrics. Defaults to the global
	// OpenTelemetry provider, which is a no-op until one is installed.
	MeterProvider metric.MeterProvider
}

var (
	// ErrExpired is returned for a task that passed its Expires before it ran.
	ErrExpired = errors.New("task expired before it ran")
	// ErrQueueOrder is returned when a task runs a sync child in its own queue
	// or an earlier one.
	ErrQueueOrder = errors.New("a sync child must be in a later queue than its parent")
	// ErrRecursion is returned when a task spawns, directly or through its
	// children, a task with its own queue and action.
	ErrRecursion = errors.New("a task may not spawn its own action")
	// ErrConflict is returned when a conditional write affects no rows.
	ErrConflict = errors.New("a conditional write affected no rows")
	// ErrNotFound is returned by Wait, and reported by WaitAll, for a task its
	// queue does not hold.
	ErrNotFound = errors.New("task not found")
	// ErrSyncTask is returned by Resubmit for a task that ran sync: its
	// caller has had its failure, and a handler written for a caller may
	// depend on what only the caller holds.
	ErrSyncTask = errors.New("a sync task cannot be resubmitted")
	// ErrOtherNode is returned when a sync task is placed on another
	// instance, which is the only one that may run it.
	ErrOtherNode = errors.New("task is placed on another instance")
	// ErrNotStarted is returned by Run before Start or after Stop.
	ErrNotStarted = errors.New("task runner is not running")
)

// HandlerError is the outcome of a task whose handler returned an error, as
// read back from its row.
type HandlerError struct {
	// Queue is the task's queue.
	Queue string
	// Task is the task.s ID.
	Task TaskID
	// Message is the handler's error text.
	Message string
}

func (e *HandlerError) Error() string {
	return fmt.Sprintf("task %s/%s failed: %s", e.Queue, e.Task, e.Message)
}

// queueName bounds names so that every identifier derived from one, such as
// "<name>_tasks_pending", fits Postgres's 63-byte limit.
var queueName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

// Runner runs the tasks of a fixed set of queues.
type Runner struct {
	db      DB
	opts    Options
	log     *zap.Logger
	metrics *metrics
	order   []*queue
	byName  map[string]*queue

	handlersMu sync.RWMutex
	handlers   map[actionKey]*action

	mu      sync.Mutex
	running bool
	// ctx is cancelled by Stop, ending workers and inline runs alike.
	ctx    context.Context
	cancel context.CancelFunc
	holds  map[uuid.UUID]*hold
	// waiting maps each sync task whose caller is waiting in Run to its queue,
	// so the renewer keeps its claim live.
	waiting map[TaskID]*queue
	waiters map[TaskID]map[chan struct{}]struct{}
	freed   map[subjectKey]*freeSub
	// lines holds each subject's Run callers in this process in their tasks'
	// order (see runLine).
	lines map[subjectKey][]*runTurn
	// engaged counts, by subject, the Run calls in progress on it and the
	// trees holding it for a sync child (see want).
	engaged map[subjectKey]int

	// wg counts pollers and workers, inline the Run calls in progress.
	wg     sync.WaitGroup
	inline sync.WaitGroup
	// renewDone closes when the renewer has stopped.
	renewDone chan struct{}
	stopRenew context.CancelFunc
	// stopped closes when the shutdown Stop began has finished. It is nil
	// before the first Stop.
	stopped chan struct{}
}

type queue struct {
	name    string
	idx     int
	table   string
	tasks   string
	leases  string
	workers int
	// retention and failedRetention are QueueOptions' namesakes.
	retention       time.Duration
	failedRetention time.Duration
	poke            chan struct{}
	// inflight is the set of subjects this process's workers have taken or
	// are about to take, guarded by Runner.mu.
	inflight map[string]bool
	// saturated is set when the last poll found a due subject for every free
	// worker, so more may be waiting, guarded by Runner.mu.
	saturated bool
	// wanted is the set of subjects a task was submitted on while this
	// process was busy with them, guarded by Runner.mu (see want).
	wanted map[string]bool
}

type actionKey struct{ queue, action string }

type subjectKey struct{ queue, subject string }

// New returns a runner over db. Register handlers with Handle, create the
// tables with Migrate, then call Start.
func New(db DB, opts Options) (*Runner, error) {
	if opts.Schema == "" {
		return nil, errors.New("task runner: no schema")
	}
	if len(opts.Queues) == 0 {
		return nil, errors.New("task runner: no queues")
	}
	if opts.LeaseTTL == 0 {
		opts.LeaseTTL = 30 * time.Second
	}
	// Leases are stored to the millisecond, so the TTL is cut to one: the
	// runner then times a lease by the period the database gives it.
	if opts.LeaseTTL < time.Millisecond {
		return nil, fmt.Errorf("task runner: lease TTL %v is under a millisecond", opts.LeaseTTL)
	}
	opts.LeaseTTL = opts.LeaseTTL.Truncate(time.Millisecond)
	if opts.PollInterval <= 0 {
		opts.PollInterval = time.Second
	}
	if opts.LocalPollInterval <= 0 {
		opts.LocalPollInterval = 10 * time.Second
	}
	opts.LocalPollInterval = max(opts.LocalPollInterval, opts.PollInterval)
	if opts.RetentionInterval <= 0 {
		opts.RetentionInterval = time.Minute
	}
	if opts.DrainLimit <= 0 {
		opts.DrainLimit = 100
	}
	if opts.CommitAttempts <= 0 {
		opts.CommitAttempts = 3
	}
	if opts.Logger == nil {
		opts.Logger = zap.NewNop()
	}
	r := &Runner{
		db:       db,
		opts:     opts,
		log:      opts.Logger,
		byName:   map[string]*queue{},
		handlers: map[actionKey]*action{},
		holds:    map[uuid.UUID]*hold{},
		waiters:  map[TaskID]map[chan struct{}]struct{}{},
		waiting:  map[TaskID]*queue{},
		freed:    map[subjectKey]*freeSub{},
		lines:    map[subjectKey][]*runTurn{},
		engaged:  map[subjectKey]int{},
	}
	// Metrics never stop the runner: instruments the provider refuses leave
	// it reporting nothing.
	m, err := newMetrics(opts.MeterProvider)
	if err != nil {
		r.log.Warn("task runner metrics not created; reporting none", zapErr(err))
		if m, err = newMetrics(noop.NewMeterProvider()); err != nil {
			return nil, fmt.Errorf("task runner: no-op metrics: %w", err)
		}
	}
	r.metrics = m
	for i, qo := range opts.Queues {
		if !queueName.MatchString(qo.Name) {
			return nil, fmt.Errorf("task runner: invalid queue name %q", qo.Name)
		}
		if _, dup := r.byName[qo.Name]; dup {
			return nil, fmt.Errorf("task runner: queue %q listed twice", qo.Name)
		}
		// A negative age would put the prune's cutoff in the future.
		if qo.Retention < 0 || qo.FailedRetention < 0 {
			return nil, fmt.Errorf("task runner: queue %q has a negative retention", qo.Name)
		}
		table := tableStem(qo.Name)
		q := &queue{
			name:            qo.Name,
			idx:             i,
			table:           table,
			tasks:           TasksTable(opts.Schema, qo.Name),
			leases:          pgx.Identifier{opts.Schema, table + "_leases"}.Sanitize(),
			workers:         qo.Workers,
			retention:       cmp.Or(qo.Retention, 24*time.Hour),
			failedRetention: qo.FailedRetention,
			poke:            make(chan struct{}, 1),
			inflight:        map[string]bool{},
			wanted:          map[string]bool{},
		}
		r.order = append(r.order, q)
		r.byName[q.name] = q
	}
	return r, nil
}

// Handle registers the handler for an action of a queue.
func (r *Runner) Handle(queueName, name string, h Handler, opts ...HandleOption) error {
	return r.register(queueName, name, &action{handler: h}, opts)
}

// HandleBatch registers a batching handler for an action of a queue. One run
// takes the subject's oldest due task and the due tasks straight after it
// with the same action, up to limit, stopping at the first with a different
// action so the subject's order holds. A task already past its Expires is
// recorded as expired and left out of the batch. Only async tasks batch: the
// action cannot be run sync.
func (r *Runner) HandleBatch(queueName, name string, limit int, h BatchHandler, opts ...HandleOption) error {
	if limit < 1 {
		return fmt.Errorf("task runner: %s.%s: batch limit %d", queueName, name, limit)
	}
	return r.register(queueName, name, &action{batch: h, limit: limit}, opts)
}

func (r *Runner) register(queueName, name string, a *action, opts []HandleOption) error {
	if _, ok := r.byName[queueName]; !ok {
		return fmt.Errorf("task runner: unknown queue %q", queueName)
	}
	if name == "" {
		return errors.New("task runner: empty action")
	}
	for _, o := range opts {
		o(a)
	}
	r.handlersMu.Lock()
	defer r.handlersMu.Unlock()
	k := actionKey{queueName, name}
	if _, dup := r.handlers[k]; dup {
		return fmt.Errorf("task runner: %s.%s registered twice", queueName, name)
	}
	r.handlers[k] = a
	return nil
}

func (r *Runner) handler(k actionKey) (*action, bool) {
	r.handlersMu.RLock()
	defer r.handlersMu.RUnlock()
	h, ok := r.handlers[k]
	return h, ok
}

// Start starts the lease renewer and each queue's poller and workers. Tasks
// already in the queues, including ones a crashed process left behind, are
// picked up once due and free.
func (r *Runner) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return errors.New("task runner: already started")
	}
	if r.stopped != nil {
		select {
		case <-r.stopped:
		default:
			return errors.New("task runner: still stopping")
		}
	}
	base := context.WithoutCancel(ctx)
	r.ctx, r.cancel = context.WithCancel(base)
	r.running = true
	// The renewer outlives the workers and inline runs: Stop ends it only
	// once they have all returned, so no lease lapses under a running task.
	renewCtx, stopRenew := context.WithCancel(base)
	r.renewDone = make(chan struct{})
	go r.renewLoop(renewCtx)
	for _, q := range r.order {
		if q.workers > 0 {
			r.wg.Add(1)
			go r.pollLoop(r.ctx, q)
		}
	}
	r.wg.Add(1)
	go r.retentionLoop(r.ctx)
	r.stopRenew = stopRenew
	// Metrics never stop the runner: a failure to register leaves the
	// gauges unreported.
	if err := r.startCollecting(); err != nil {
		r.log.Warn("task queue gauges not registered", zapErr(err))
	}
	return nil
}

// Stop cancels the workers and the Run calls in progress, and waits for them.
// A lease take one has in flight runs on for up to the lease TTL first.
// A Stop that returns early because ctx ended leaves the shutdown running: a
// later Stop waits for it, and Start fails until it has finished.
// A task interrupted by Stop stays pending and is resumed by the next process
// to take its subject.
func (r *Runner) Stop(ctx context.Context) error {
	r.mu.Lock()
	done := r.stopped
	// The gauge callback takes r.mu, and unregistering waits for a
	// collection in progress, so the callback is unregistered after r.mu is
	// released.
	var collecting metric.Registration
	if r.running {
		r.running = false
		r.cancel()
		collecting, r.metrics.collecting = r.metrics.collecting, nil
		done = make(chan struct{})
		r.stopped = done
		stopRenew, renewDone := r.stopRenew, r.renewDone
		go func() {
			r.wg.Wait()
			r.inline.Wait()
			stopRenew()
			<-renewDone
			close(done)
		}()
	}
	r.mu.Unlock()
	if collecting != nil {
		_ = collecting.Unregister()
	}
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// enterInline registers a Run call, returning a ctx that Stop also cancels,
// and the func that ends the registration. It fails once Stop has begun.
func (r *Runner) enterInline(ctx context.Context) (context.Context, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.running {
		return nil, nil, ErrNotStarted
	}
	r.inline.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(r.ctx, cancel)
	return ctx, func() {
		unhook()
		cancel()
		r.inline.Done()
	}, nil
}

// mayRun reports whether this instance may run a task placed on node.
func (r *Runner) mayRun(node *string) bool {
	return node == nil || *node == r.opts.Node
}

// placedHere reports whether a task with the given node is placed on this
// runner's node, so that no other runner may run it.
func (r *Runner) placedHere(node *string) bool {
	return node != nil && *node == r.opts.Node
}

// checkInterval is the longest a waiter goes between checks of a task: the
// poll interval, or the longer local one for a task placed on this runner's
// node.
func (r *Runner) checkInterval(local bool) time.Duration {
	if local {
		return r.opts.LocalPollInterval
	}
	return r.opts.PollInterval
}

func (r *Runner) checkSpec(s Spec) (*queue, error) {
	q, ok := r.byName[s.Queue]
	if !ok {
		return nil, fmt.Errorf("task runner: unknown queue %q", s.Queue)
	}
	if s.Subject == "" {
		return nil, fmt.Errorf("task runner: %s.%s: empty subject", s.Queue, s.Action)
	}
	// A trailing * marks a prefix in Expedite, so a subject with one could
	// never be matched exactly.
	if strings.HasSuffix(s.Subject, "*") {
		return nil, fmt.Errorf("task runner: %s.%s: subject %q ends in *", s.Queue, s.Action, s.Subject)
	}
	if _, ok := r.handler(actionKey{s.Queue, s.Action}); !ok {
		return nil, fmt.Errorf("task runner: no handler for %s.%s", s.Queue, s.Action)
	}
	if s.Replace && s.NotBefore == nil {
		return nil, fmt.Errorf("task runner: %s.%s: a replacement needs a NotBefore", s.Queue, s.Action)
	}
	// An empty node would match every runner left unnamed, and none once
	// they are all named.
	if s.Node != nil && *s.Node == "" {
		return nil, fmt.Errorf("task runner: %s.%s: empty node name", s.Queue, s.Action)
	}
	return q, nil
}

// checkSync checks s can run as a sync task.
func (r *Runner) checkSync(s Spec) (*queue, error) {
	q, err := r.checkSpec(s)
	if err != nil {
		return nil, err
	}
	if s.NotBefore != nil {
		return nil, fmt.Errorf("task runner: %s.%s: a sync task cannot be delayed", s.Queue, s.Action)
	}
	if a, _ := r.handler(actionKey{s.Queue, s.Action}); a.batch != nil {
		return nil, fmt.Errorf("task runner: %s.%s batches, so it cannot run sync", s.Queue, s.Action)
	}
	if !r.mayRun(s.Node) {
		return nil, fmt.Errorf("task runner: %s.%s on node %q: %w", s.Queue, s.Action, *s.Node, ErrOtherNode)
	}
	return q, nil
}

// insertTask inserts a task, keeping a row its ID already names: a tree run
// again gives its spawns the IDs it gave them before (tree.nextID).
const insertTask = `INSERT INTO %s (id, subject, action, not_before, expires, args, sync, node)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	ON CONFLICT (id) DO NOTHING`

// Node returns the name this runner places its instance's tasks under
// (Options.Node), or empty if it has none.
func (r *Runner) Node() string {
	return r.opts.Node
}

// Submit adds an async task and commits it straight away. A worker runs it
// once it is due and its subject is free.
func (r *Runner) Submit(ctx context.Context, s Spec) (TaskID, error) {
	id, err := r.submit(ctx, r.db, s)
	if err == nil {
		q := r.byName[s.Queue]
		r.want(q, s.Subject)
		r.pokeQueue(q)
	}
	return id, err
}

// SubmitTx adds an async task inside tx, so it commits or rolls back with the
// caller's own writes. Workers find it at their next poll after the commit.
func (r *Runner) SubmitTx(ctx context.Context, tx pgx.Tx, s Spec) (TaskID, error) {
	return r.submit(ctx, tx, s)
}

// SubmitAllTx is SubmitTx for many tasks of one queue, in one statement however
// many there are, and returns their IDs in the order of specs. Of two
// replacements in specs with the same subject and action, the one with the
// later NotBefore is kept, as it would be had they been submitted one by one,
// and both are given its ID.
func (r *Runner) SubmitAllTx(ctx context.Context, tx pgx.Tx, specs []Spec) ([]TaskID, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	q, err := r.checkSpec(specs[0])
	if err != nil {
		return nil, err
	}
	for _, s := range specs[1:] {
		sq, err := r.checkSpec(s)
		if err != nil {
			return nil, err
		}
		if sq != q {
			return nil, fmt.Errorf("task runner: SubmitAllTx: tasks of %s and %s", q.name, sq.name)
		}
	}
	ids, sql, args, err := insertSpecs(q, specs, freshID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return nil, fmt.Errorf("submit %d %s tasks: %w", len(specs), q.name, err)
	}
	return ids, nil
}

// SubmitAll adds async tasks and commits them straight away, in one
// transaction with one statement for each queue they are on however many
// there are, and returns their IDs in the order of specs. Of two replacements
// in specs with the same subject and action, the one with the later NotBefore
// is kept, as it would be had they been submitted one by one, and both are
// given its ID.
func (r *Runner) SubmitAll(ctx context.Context, specs []Spec) ([]TaskID, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("submit %d tasks: %w", len(specs), err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var spawned []*queue
	ids, err := r.submitAll(specs, freshID, func(q *queue, sql string, args []any) error {
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			return fmt.Errorf("submit %s tasks: %w", q.name, err)
		}
		spawned = append(spawned, q)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("submit %d tasks: %w", len(specs), err)
	}
	for _, s := range specs {
		r.want(r.byName[s.Queue], s.Subject)
	}
	for _, q := range spawned {
		r.pokeQueue(q)
	}
	return ids, nil
}

// submitAll checks specs and hands exec the statement for each queue they
// are on, in the order the queues first appear, and returns the tasks' IDs in
// the order of specs.
func (r *Runner) submitAll(specs []Spec, newID func(Spec) TaskID, exec func(q *queue, sql string, args []any) error) ([]TaskID, error) {
	var order []*queue
	byQueue := map[*queue][]int{}
	for i, s := range specs {
		q, err := r.checkSpec(s)
		if err != nil {
			return nil, err
		}
		if _, ok := byQueue[q]; !ok {
			order = append(order, q)
		}
		byQueue[q] = append(byQueue[q], i)
	}
	ids := make([]TaskID, len(specs))
	for _, q := range order {
		idx := byQueue[q]
		group := make([]Spec, len(idx))
		for j, i := range idx {
			group[j] = specs[i]
		}
		gids, sql, args, err := insertSpecs(q, group, newID)
		if err != nil {
			return nil, err
		}
		if err := exec(q, sql, args); err != nil {
			return nil, err
		}
		for j, i := range idx {
			ids[i] = gids[j]
		}
	}
	return ids, nil
}

// insertSpecs returns the IDs of specs, async tasks of queue q, in their
// order, and the one statement that adds them. Of two replacements in specs
// with the same subject and action, the one with the later NotBefore is
// added, and both are given its ID: one statement cannot replace a row it
// inserted.
func insertSpecs(q *queue, specs []Spec, newID func(Spec) TaskID) ([]TaskID, string, []any, error) {
	ids := make([]TaskID, len(specs))
	// kept is, for each replacement's (subject, action), the index of the
	// spec that stands for it.
	type key struct{ subject, action string }
	kept := map[key]int{}
	for i, s := range specs {
		ids[i] = newID(s)
		if !s.Replace {
			continue
		}
		k := key{s.Subject, s.Action}
		if j, ok := kept[k]; !ok || specs[j].NotBefore.Before(*s.NotBefore) {
			kept[k] = i
		}
	}
	var cols struct {
		ids                []TaskID
		subjects, actions  []string
		notBefore, expires []*time.Time
		args               [][]byte
		nodes              []*string
		replaceable        []bool
	}
	for i, s := range specs {
		if s.Replace {
			j := kept[key{s.Subject, s.Action}]
			ids[i] = ids[j]
			if j != i {
				continue
			}
		}
		cols.ids = append(cols.ids, ids[i])
		cols.subjects = append(cols.subjects, s.Subject)
		cols.actions = append(cols.actions, s.Action)
		cols.notBefore = append(cols.notBefore, s.NotBefore)
		cols.expires = append(cols.expires, s.Expires)
		cols.args = append(cols.args, s.Args)
		cols.nodes = append(cols.nodes, s.Node)
		cols.replaceable = append(cols.replaceable, s.Replace)
	}
	// A row an ID already names is kept (see insertTask); a replacement
	// cannot say so in a second ON CONFLICT, so the select leaves it out.
	return ids, `INSERT INTO ` + q.tasks + ` AS t (id, subject, action, not_before, expires, args, sync, node, replaceable)
	SELECT u.id, u.subject, u.action, u.not_before, u.expires, u.args, false, u.node, u.replaceable
	FROM unnest($1::uuid[], $2::text[], $3::text[], $4::timestamptz[], $5::timestamptz[], $6::bytea[], $7::text[], $8::boolean[])
		WITH ORDINALITY AS u(id, subject, action, not_before, expires, args, node, replaceable, i)
	WHERE NOT EXISTS (SELECT 1 FROM ` + q.tasks + ` e WHERE e.id = u.id)
	ORDER BY u.i
	ON CONFLICT (subject, action) WHERE state = 'pending' AND replaceable AND started IS NULL
	DO UPDATE SET id = EXCLUDED.id, seq = DEFAULT, created = EXCLUDED.created,
		not_before = EXCLUDED.not_before, expires = EXCLUDED.expires, args = EXCLUDED.args,
		node = EXCLUDED.node
	WHERE t.not_before < EXCLUDED.not_before`,
		[]any{cols.ids, cols.subjects, cols.actions, cols.notBefore, cols.expires, cols.args, cols.nodes, cols.replaceable}, nil
}

// freshID returns a new task ID for a top-level submission.
func freshID(Spec) TaskID {
	return uuid.Must(uuid.NewV7())
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func (r *Runner) submit(ctx context.Context, db execer, s Spec) (TaskID, error) {
	q, err := r.checkSpec(s)
	if err != nil {
		return TaskID{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return TaskID{}, err
	}
	sql, args := insertSpec(q, id, s, false)
	if _, err := db.Exec(ctx, sql, args...); err != nil {
		return TaskID{}, fmt.Errorf("submit %s.%s: %w", s.Queue, s.Action, err)
	}
	return id, nil
}

// Run submits a sync task and runs it in the caller's goroutine once it is
// the subject's oldest due task and the subject's lease is free. It runs no
// other task: those due before it are left to the queue's workers, on this
// instance or another, so its Expires bounds its whole wait. A queue no
// instance has workers for runs a sync task only once nothing is due ahead
// of it.
//
// It returns once the task has an outcome: its result, the handler's error,
// or ErrExpired. A commit that fails is retried, holding the lease, until it
// succeeds or the task's Expires passes, so ErrExpired means nothing was
// written past the task's last checkpoint, if it took one. When s.Expires
// is nil it defaults to ctx's deadline, if ctx has one.
//
// If ctx ends first, Run returns ctx's error and the task stays submitted,
// for a worker to run later unless its Expires passes first. A lease take in
// flight when ctx ends runs on for up to the lease TTL first, so that a
// lease it took is handed back rather than left to block the subject until
// it expires; a take not finished by then can still leave one to expire.
// Give a sync task an Expires, or a ctx with a deadline, whenever a caller
// that has given up must not see the task take effect later.
func (r *Runner) Run(ctx context.Context, s Spec) ([]byte, error) {
	_, res, err := r.RunTask(ctx, s)
	return res, err
}

// RunTask is Run that also returns the task's ID, known once the task is
// submitted and returned whatever its outcome, for a caller that must act on
// the task it ran: one that expedites what the task's handler spawned before
// it failed, say.
func (r *Runner) RunTask(ctx context.Context, s Spec) (TaskID, []byte, error) {
	ctx, leave, err := r.enterInline(ctx)
	if err != nil {
		return TaskID{}, nil, err
	}
	defer leave()
	if s.Expires == nil {
		if d, ok := ctx.Deadline(); ok {
			s.Expires = &d
		}
	}
	q, err := r.checkSync(s)
	if err != nil {
		return TaskID{}, nil, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return TaskID{}, nil, err
	}
	// From before the task's row exists until the call has let go of the
	// subject: a poll passes over the subject for the whole of that.
	r.engage(q, s.Subject)
	defer r.disengage(q, s.Subject)
	var seq int64
	var created time.Time
	// The row says its caller is waiting, so workers leave it to the caller
	// until the claim lapses.
	r.mu.Lock()
	r.waiting[id] = q
	r.mu.Unlock()
	if err := r.db.QueryRow(ctx, `INSERT INTO `+q.tasks+` (id, subject, action, expires, args, sync, node, waiting_until)
		VALUES ($1, $2, $3, $4, $5, true, $6, now() + $7 * interval '1 millisecond') RETURNING seq, created`,
		id, s.Subject, s.Action, s.Expires, s.Args, s.Node, r.opts.LeaseTTL.Milliseconds()).Scan(&seq, &created); err != nil {
		r.stopWaiting(q, id)
		return id, nil, fmt.Errorf("submit %s.%s: %w", s.Queue, s.Action, err)
	}
	age := treeAge{created, id}
	key := subjectKey{q.name, s.Subject}
	turn := r.joinLine(key, seq)
	defer r.leaveLine(key, turn)
	// Deferred after leaveLine so it runs first: the caller woken next must
	// not find this task still claimed by a caller that has gone. A task
	// with an outcome has no claim left to clear, so that costs nothing.
	finished := false
	defer func() {
		if finished {
			r.forgetWaiting(id)
		} else {
			r.stopWaiting(q, id)
		}
	}()

	wait := newBackoff(r.opts.PollInterval)
	start := time.Now()
	for {
		if !r.frontOfLine(key, turn) {
			// An older Run in this process goes first, and this task cannot
			// start before it: wait for the turn without taking the lease. Each
			// wait reads the task's outcome first, which finds a cancel here or
			// on another instance. A task placed on this node is read less
			// often: its turn and its end both wake the caller.
			w := r.awaitTurn(ctx, q, id, turn, r.checkInterval(r.placedHere(s.Node)), s.Expires, TaskID{})
			if w.done {
				finished = w.finished
				return id, w.res, w.err
			}
			if w.woken {
				wait = newBackoff(r.opts.PollInterval)
			}
			continue
		}
		// pause is how long to wait before looking at the subject again,
		// when something other than the backoff sets it, and behind is the
		// task due ahead of this one that the wait also ends with.
		var pause time.Duration
		var behind TaskID
		h, task, stop, err := r.takeTurn(ctx, q, s.Subject, age, seq, id)
		if err != nil {
			return id, nil, err
		}
		if h != nil && ctx.Err() != nil {
			// The take landed after the caller gave up: hand the lease back
			// rather than start the task for no one.
			h.turn = turn
			r.endHold(ctx, h, nil)
			return id, nil, ctx.Err()
		}
		if h != nil || stop != nil {
			d := drained{stop: stop}
			if h != nil {
				h.turn = turn
				r.metrics.observeLeaseWait(ctx, q, start)
				if task != nil {
					d = r.runClaimed(ctx, q, h, *task, seq)
				} else {
					// The statement's view was older than the lease: claim
					// under it from what is there now.
					d = r.drainSync(ctx, q, h, seq, id)
				}
				r.endHold(ctx, h, d.stop)
				start = time.Now()
			}
			if d.ran {
				finished = true
				return id, d.res, d.err
			}
			var die *dieError
			var yield *yieldError
			var ahead *aheadError
			switch {
			case d.stop == nil, errors.Is(d.stop, errLeaseLost), errors.Is(d.stop, errNotPending):
				// Another holder ran the task first or took over the lease,
				// or the drain stopped short of it at DrainLimit.
			case errors.As(d.stop, &die):
				r.awaitFree(ctx, die.key, r.opts.PollInterval)
			case errors.As(d.stop, &yield):
				// An older sync task's caller is waiting for the lease.
				if err := r.waitTask(ctx, yield.id, key, r.opts.PollInterval); err != nil {
					return id, nil, err
				}
			case errors.As(d.stop, &ahead):
				// A task due ahead is a worker's to run: wake them, and wait
				// for this task's turn below. A worker here wakes this
				// caller when it releases the subject, and a cancel here of
				// the task ahead ends the wait too, so the caller looks
				// again on its own only once a poll interval, for a task
				// that another instance runs or cancels.
				r.pokeQueue(q)
				pause, behind = r.opts.PollInterval, ahead.id
			case ctx.Err() != nil:
				return id, nil, ctx.Err()
			default:
				return id, nil, d.stop
			}
		}
		if pause == 0 {
			pause = wait.next()
		}
		if w := r.awaitTurn(ctx, q, id, turn, pause, s.Expires, behind); w.done {
			finished = w.finished
			return id, w.res, w.err
		}
	}
}

// runClaimed runs a Run caller's task, claimed as its lease was taken. A
// commit that keeps failing is tried again as drainSync does, still holding
// the lease.
func (r *Runner) runClaimed(ctx context.Context, q *queue, h *hold, t Task, upTo int64) drained {
	res, terr, stop := r.runRoot(ctx, h, []Task{t})
	if errors.Is(stop, errNotCommitted) {
		return r.drainSync(ctx, q, h, upTo, t.ID)
	}
	if stop != nil {
		return drained{stop: stop}
	}
	return drained{ran: true, res: res, err: terr}
}

// drainSync is drain for a sync caller: when a commit keeps failing, it keeps
// the lease and tries again after a backoff, so the caller gets an outcome
// instead of a task left to be resumed. It stops trying when ctx ends; the
// task's Expires ends it with ErrExpired.
func (r *Runner) drainSync(ctx context.Context, q *queue, h *hold, upTo int64, target TaskID) drained {
	wait := newBackoff(r.opts.PollInterval)
	for {
		d := r.drain(ctx, q, h, upTo, target)
		if !errors.Is(d.stop, errNotCommitted) {
			return d
		}
		t := time.NewTimer(wait.next())
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return drained{stop: errNotCommitted}
		}
	}
}

// Wait waits for a task to finish and returns its result. A failed task
// returns a *HandlerError, as does one since resubmitted under a new ID; an
// expired one returns ErrExpired and a cancelled one ErrCancelled. A task
// dropped by a replacement, or deleted past its queue's retention, is not
// found.
func (r *Runner) Wait(ctx context.Context, queueName string, id TaskID) ([]byte, error) {
	q, ok := r.byName[queueName]
	if !ok {
		return nil, fmt.Errorf("task runner: unknown queue %q", queueName)
	}
	c, err := r.waitFor(ctx, q, id)
	if err != nil {
		return nil, err
	}
	return c.Result, c.Err
}

// Completion is how one task ended, as [Runner.WaitAll] reports it.
type Completion struct {
	// Result is the task's result, when it succeeded.
	Result []byte
	// Err is nil for a task that succeeded, and otherwise what [Runner.Wait]
	// returns for it: a *HandlerError for one that failed, ErrExpired,
	// ErrCancelled, or ErrNotFound.
	Err error
}

// WaitAll waits for every one of the tasks to finish and returns how each
// ended, by ID. A task that failed, expired or was cancelled has finished: it
// is reported in its Completion and does not fail the wait. The error WaitAll
// returns is the wait's own, for a ctx that ended or a read that failed, and
// comes with no completions.
//
// It is for a caller that needs the results of several tasks, and for one
// that must only wait until they are all done, which ignores them.
//
// A task dropped by a replacement is reported as ErrNotFound, as Wait reports
// it: a replacement takes the pending task's row under a new ID, so the wait
// cannot follow it. A caller that waits as a barrier must not take a
// replaceable task's ErrNotFound for the work having been done.
func (r *Runner) WaitAll(ctx context.Context, queueName string, ids ...TaskID) (map[TaskID]Completion, error) {
	q, ok := r.byName[queueName]
	if !ok {
		return nil, fmt.Errorf("task runner: unknown queue %q", queueName)
	}
	// Every round reads all the tasks still pending in one statement, so one
	// that ends while another is slow is recorded within a poll of ending,
	// long before its queue's retention could delete its row.
	out := make(map[TaskID]Completion, len(ids))
	remaining := ids
	wait := newBackoff(r.opts.PollInterval)
	for {
		// Registered before the read, so a task that ends after it still
		// wakes the wait.
		woken := r.addWaiters(remaining)
		ended, pending, local, err := r.readAll(ctx, q, remaining)
		if err == nil {
			maps.Copy(out, ended)
			if len(pending) == 0 {
				r.removeWaiters(remaining, woken)
				return out, nil
			}
			// The local interval relies on the wakes. A round with too many
			// tasks to listen to has none, and hears of each end only by
			// reading, so it keeps the poll interval whatever its tasks.
			wait.max = r.checkInterval(local && woken != nil)
			err = awaitAny(ctx, woken, wait.next())
		}
		r.removeWaiters(remaining, woken)
		if err != nil {
			return nil, err
		}
		remaining = pending
	}
}

// maxWakeChannels is the most tasks a WaitAll round listens to for an early
// wake. With more pending than this it only polls.
const maxWakeChannels = 1024

// addWaiters registers a waiter on each task, or on none when there are more
// than a round listens to.
func (r *Runner) addWaiters(ids []TaskID) []chan struct{} {
	if len(ids) > maxWakeChannels {
		return nil
	}
	chans := make([]chan struct{}, len(ids))
	for i, id := range ids {
		chans[i] = r.addWaiter(id)
	}
	return chans
}

// removeWaiters removes what addWaiters registered for ids.
func (r *Runner) removeWaiters(ids []TaskID, chans []chan struct{}) {
	for i, ch := range chans {
		r.removeWaiter(ids[i], ch)
	}
}

// awaitAny returns when one of the channels is closed or d has passed, with
// nil, or when ctx ends, with its error.
func awaitAny(ctx context.Context, chans []chan struct{}, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	cases := make([]reflect.SelectCase, 0, len(chans)+2)
	cases = append(cases,
		reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())},
		reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(t.C)})
	for _, ch := range chans {
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ch)})
	}
	if chosen, _, _ := reflect.Select(cases); chosen == 0 {
		return ctx.Err()
	}
	return nil
}

// readAll reads the tasks' states in one statement. It returns how each one
// that has ended did, a task with no row among them as not found, the IDs
// still pending in the order given, and whether every one of those is placed
// on this runner's node. An ID given twice is read once.
func (r *Runner) readAll(ctx context.Context, q *queue, ids []TaskID) (_ map[TaskID]Completion, _ []TaskID, local bool, _ error) {
	ended := make(map[TaskID]Completion, len(ids))
	if len(ids) == 0 {
		return ended, nil, false, nil
	}
	rows, err := r.db.Query(ctx, `SELECT id, state, result, error, node FROM `+q.tasks+` WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, nil, false, readError(ctx, q, err)
	}
	defer rows.Close()
	stillPending := map[TaskID]bool{}
	local = true
	for rows.Next() {
		var id TaskID
		var state string
		var res []byte
		var msg, node *string
		if err := rows.Scan(&id, &state, &res, &msg, &node); err != nil {
			return nil, nil, false, readError(ctx, q, err)
		}
		if c, done := completion(q, id, state, res, msg); done {
			ended[id] = c
		} else {
			stillPending[id] = true
			local = local && r.placedHere(node)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, readError(ctx, q, err)
	}
	var pending []TaskID
	for _, id := range ids {
		switch _, done := ended[id]; {
		case done:
		case stillPending[id]:
			pending = append(pending, id)
			delete(stillPending, id)
		default:
			ended[id] = Completion{Err: ErrNotFound}
		}
	}
	return ended, pending, local, nil
}

// readError is the error of a read of q's tasks that failed: the ctx's own
// when that is what ended it.
func readError(ctx context.Context, q *queue, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("read tasks of %s: %w", q.name, err)
}

// waitFor waits for one task to finish. Its error is the wait's own, never
// the task's.
func (r *Runner) waitFor(ctx context.Context, q *queue, id TaskID) (Completion, error) {
	wait := newBackoff(r.opts.PollInterval)
	for {
		ch := r.addWaiter(id)
		o, done, local, err := r.read(ctx, q, id)
		if err != nil || done {
			r.removeWaiter(id, ch)
			return o, err
		}
		wait.max = r.checkInterval(local)
		t := time.NewTimer(wait.next())
		select {
		case <-ch:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			r.removeWaiter(id, ch)
			return Completion{}, ctx.Err()
		}
		t.Stop()
		r.removeWaiter(id, ch)
	}
}

// outcome reads a task's state. done is false while it is pending. A read
// that failed is reported as the task's error with done true, for a caller
// that gives up on the task either way.
func (r *Runner) outcome(ctx context.Context, q *queue, id TaskID) (res []byte, err error, done bool) {
	o, done, _, rerr := r.read(ctx, q, id)
	if rerr != nil {
		return nil, rerr, true
	}
	return o.Result, o.Err, done
}

// read reads a task's state. done is false while it is pending, and local
// then says whether the task is placed on this runner's node. err is the
// read's own failure, the ctx's error when that is what ended it; how the task
// ended is in the Completion.
func (r *Runner) read(ctx context.Context, q *queue, id TaskID) (o Completion, done, local bool, err error) {
	var state string
	var res []byte
	var msg, node *string
	qerr := r.db.QueryRow(ctx, `SELECT state, result, error, node FROM `+q.tasks+` WHERE id = $1`, id).Scan(&state, &res, &msg, &node)
	switch {
	case errors.Is(qerr, pgx.ErrNoRows):
		return Completion{Err: ErrNotFound}, true, false, nil
	case qerr != nil:
		if ctx.Err() != nil {
			return Completion{}, false, false, ctx.Err()
		}
		return Completion{}, false, false, fmt.Errorf("read task %s/%s: %w", q.name, id, qerr)
	}
	o, done = completion(q, id, state, res, msg)
	return o, done, !done && r.placedHere(node), nil
}

// completion turns a task's row into how it ended. done is false while it is
// pending.
func completion(q *queue, id TaskID, state string, res []byte, msg *string) (c Completion, done bool) {
	switch state {
	case "succeeded":
		return Completion{Result: res}, true
	case "failed", "resubmitted":
		m := ""
		if msg != nil {
			m = *msg
		}
		return Completion{Err: &HandlerError{Queue: q.name, Task: id, Message: m}}, true
	case "expired":
		return Completion{Err: ErrExpired}, true
	case "cancelled":
		return Completion{Err: ErrCancelled}, true
	}
	return Completion{}, false
}

func (r *Runner) addWaiter(id TaskID) chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch := make(chan struct{})
	if r.waiters[id] == nil {
		r.waiters[id] = map[chan struct{}]struct{}{}
	}
	r.waiters[id][ch] = struct{}{}
	return ch
}

func (r *Runner) removeWaiter(id TaskID, ch chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if set := r.waiters[id]; set != nil {
		delete(set, ch)
		if len(set) == 0 {
			delete(r.waiters, id)
		}
	}
}

// finished wakes this process's waiters on the given tasks.
func (r *Runner) finished(ids ...TaskID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		for ch := range r.waiters[id] {
			close(ch)
		}
		delete(r.waiters, id)
	}
}

// forgetWaiting stops the renewer keeping the task's claim live, for a
// caller that has stopped waiting.
func (r *Runner) forgetWaiting(id TaskID) {
	r.mu.Lock()
	delete(r.waiting, id)
	r.mu.Unlock()
}

// stopWaiting ends a Run caller's claim on its task, so that if the task is
// still pending, workers may take it at once.
func (r *Runner) stopWaiting(q *queue, id TaskID) {
	r.forgetWaiting(id)
	r.mu.Lock()
	ctx := context.WithoutCancel(r.ctx)
	r.mu.Unlock()
	if _, err := r.db.Exec(ctx, `UPDATE `+q.tasks+` SET waiting_until = NULL
		WHERE id = $1 AND state = 'pending'`, id); err != nil {
		r.log.Warn("clear a sync task's waiting caller; it lapses on its own", zapQueue(q.name), zapErr(err))
	}
}

// waitTask waits until the task finishes in this process, the subject's lease
// is released in this process, d passes, or ctx ends.
func (r *Runner) waitTask(ctx context.Context, id TaskID, key subjectKey, d time.Duration) error {
	ch := r.addWaiter(id)
	defer r.removeWaiter(id, ch)
	free, unsubscribe := r.subscribeFree(key)
	defer unsubscribe()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
	case <-free:
	case <-t.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// want notes that a task was just submitted on subject, if this process is
// busy with it: a worker has it, a Run call is in progress on it, or a tree
// holds it for a sync child. The poll the submit asks for passes over such a
// subject, and nothing else would look at the task before the next
// PollInterval, so whoever is busy with the subject polls once more when it
// lets go (settle). A subject another process holds is not noted: its task
// waits for the timer.
func (r *Runner) want(q *queue, subject string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if q.inflight[subject] || r.engaged[subjectKey{q.name, subject}] > 0 {
		q.wanted[subject] = true
	}
}

// engage counts one more Run call or tree busy with subject, until disengage.
func (r *Runner) engage(q *queue, subject string) {
	r.mu.Lock()
	r.engaged[subjectKey{q.name, subject}]++
	r.mu.Unlock()
}

// disengage ends an engage, and polls if that leaves a wanted subject free.
func (r *Runner) disengage(q *queue, subject string) {
	key := subjectKey{q.name, subject}
	r.mu.Lock()
	if r.engaged[key]--; r.engaged[key] <= 0 {
		delete(r.engaged, key)
	}
	poll := r.settleLocked(q, subject)
	r.mu.Unlock()
	if poll {
		r.pokeQueue(q)
	}
}

// settleLocked reports whether subject is wanted and this process is no
// longer busy with it, and forgets that it was wanted. The caller polls.
// Runner.mu is held.
func (r *Runner) settleLocked(q *queue, subject string) bool {
	if !q.wanted[subject] || q.inflight[subject] || r.engaged[subjectKey{q.name, subject}] > 0 {
		return false
	}
	delete(q.wanted, subject)
	return true
}

func (r *Runner) pokeQueue(q *queue) {
	select {
	case q.poke <- struct{}{}:
	default:
	}
}

// backoff yields waits that double from a few milliseconds up to max, which
// a waiter may change between waits.
type backoff struct{ cur, max time.Duration }

func newBackoff(max time.Duration) *backoff {
	return &backoff{cur: 5 * time.Millisecond, max: max}
}

func (b *backoff) next() time.Duration {
	d := min(b.cur, b.max)
	b.cur = min(2*d, b.max)
	return d
}
