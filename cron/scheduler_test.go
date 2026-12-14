package cron

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/suna0/carina/db"
	"gorm.io/gorm"
)

type testDialector struct{ gorm.Dialector }
type testPool struct{ gorm.ConnPool }
type txKey struct{}
type testTx struct {
	gorm.ConnPool
	beginErr, commitErr error
	commits, rollbacks  int
}

func (testDialector) Initialize(g *gorm.DB) error {
	g.ConnPool = testPool{}
	return nil
}

func (testPool) BeginTx(ctx context.Context, _ *sql.TxOptions) (gorm.ConnPool, error) {
	tx := ctx.Value(txKey{}).(*testTx)
	return tx, tx.beginErr
}

func (tx *testTx) Commit() error   { tx.commits++; return tx.commitErr }
func (tx *testTx) Rollback() error { tx.rollbacks++; return nil }

func TestTaskTransactions(t *testing.T) {
	if err := db.Init(testDialector{}, nil); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("failed")
	for _, test := range []struct {
		name                                             string
		begin, run, commit                               error
		panics                                           bool
		wantRuns, wantCommits, wantRollbacks, wantFinish int
	}{
		{"success", nil, nil, nil, false, 1, 1, 0, 1},
		{"begin", failed, nil, nil, false, 0, 0, 0, 0},
		{"error", nil, failed, nil, false, 1, 0, 1, 0},
		{"panic", nil, nil, nil, true, 1, 0, 1, 0},
		{"commit", nil, nil, failed, false, 1, 1, 0, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx := &testTx{beginErr: test.begin, commitErr: test.commit}
			var runs, finishes int
			opts := Options{
				ContextCallback: func(ctx context.Context) context.Context {
					return context.WithValue(ctx, txKey{}, tx)
				},
				FinishCallback: func(ctx context.Context) {
					if db.TxFromContext(ctx) != nil || ctx.Value(txKey{}) != tx || tx.commits != 1 {
						t.Error("invalid post-commit context or order")
					}
					finishes++
				},
			}
			task := NewTask("write")
			err := opts.execute(&task, false, func(tc *TaskContext) error {
				runs++
				if tc.DB() != db.TxFromContext(tc.Context()) || tc.DB().Statement.ConnPool != tx || TaskName(tc.Context()) != "write" {
					t.Error("lost transaction or task identity")
				}
				if test.panics {
					panic("failed")
				}
				return test.run
			})
			if (err == nil) != (test.wantFinish == 1) || runs != test.wantRuns || tx.commits != test.wantCommits || tx.rollbacks != test.wantRollbacks || finishes != test.wantFinish {
				t.Fatalf("err=%v runs=%d commits=%d rollbacks=%d finish=%d", err, runs, tx.commits, tx.rollbacks, finishes)
			}
		})
	}
}

type testPipe struct {
	Pipe
	parallel bool
	consume  func(any, *TaskContext)
}

func (p *testPipe) IsEnableTx() bool                      { return false }
func (p *testPipe) EnableParallel() bool                  { return p.parallel }
func (p *testPipe) RunConsumer(data any, tc *TaskContext) { p.consume(data, tc) }
func (p *testPipe) Run(*TaskContext) error                { return p.AddData(42) }

func newTestPipe(name string) *testPipe {
	p := &testPipe{Pipe: NewPipe(20)}
	p.Task = NewTask(name)
	return p
}

func TestSchedulerLifecycle(t *testing.T) {
	s := NewScheduler(Options{SkipIfStillRunning: true})
	invalid := newTestPipe("invalid")
	s.RegisterPipeTask(invalid, "bad spec")
	if err := s.Start(); err == nil {
		t.Fatal("accepted bad spec")
	}
	p := newTestPipe("tick")
	received := make(chan int, 4)
	p.consume = func(item any, tc *TaskContext) {
		if TaskName(tc.Context()) != "tick" {
			t.Error("wrong task name")
		}
		received <- item.(int)
	}
	s.RegisterPipeTask(p, "* * * * * *").OnlyRun()
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	first := s.running
	if err := s.Start(); err != nil || first != s.running || len(first.clock.Entries()) != 1 {
		t.Fatalf("duplicate start: %v", err)
	}
	select {
	case got := <-received:
		if got != 42 {
			t.Fatalf("got %d", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no scheduled item")
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); s.Stop() }()
	}
	wg.Wait()
	if s.running != nil {
		t.Fatal("scheduler still running")
	}
	if err := s.Start(); err != nil || s.running == first {
		t.Fatalf("restart: %v", err)
	}
}

func TestPipeDrainAndRecovery(t *testing.T) {
	var calls, finishes atomic.Int32
	s := NewScheduler(Options{
		ContextCallback: func(ctx context.Context) context.Context {
			return context.WithValue(ctx, txKey{}, calls.Add(1))
		},
		FinishCallback: func(ctx context.Context) { finishes.Add(1) },
	})
	p := newTestPipe("serial")
	var got []int
	p.consume = func(item any, tc *TaskContext) {
		v := item.(int)
		if tc.Context().Value(txKey{}) != int32(v+1) {
			t.Error("shared or out-of-order context")
		}
		if v == 0 {
			panic("single item failed")
		}
		got = append(got, v)
	}
	s.RegisterPipeTask(p, "0 0 0 1 1 *")
	for i := 0; i < p.GetCap(); i++ {
		if err := p.AddData(i); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.AddData(-1); !errors.Is(err, ErrChannelFull) {
		t.Fatalf("full: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("consumed before start")
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	if len(got) != 19 || finishes.Load() != 19 || got[0] != 1 || got[18] != 19 {
		t.Fatalf("drained %v, finish=%d", got, finishes.Load())
	}
}

func TestParallelConsumers(t *testing.T) {
	s := NewScheduler(Options{})
	p := newTestPipe("parallel")
	p.parallel = true
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	p.consume = func(any, *TaskContext) { started <- struct{}{}; <-release }
	s.RegisterPipeTask(p, "0 0 0 1 1 *")
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	defer close(release)
	for i := 0; i < 2; i++ {
		if err := p.AddData(i); err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("consumer did not run concurrently")
		}
	}
}

type blockingTask struct {
	Task
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (*blockingTask) IsEnableTx() bool { return false }
func (task *blockingTask) Run(*TaskContext) error {
	if task.calls.Add(1) == 1 {
		close(task.started)
		<-task.release
	}
	return nil
}

func TestSkipOverlappingRun(t *testing.T) {
	s := NewScheduler(Options{SkipIfStillRunning: true})
	task := &blockingTask{Task: NewTask("slow"), started: make(chan struct{}), release: make(chan struct{})}
	s.RegisterTask(task, "0 0 0 1 1 *")
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	job := s.running.clock.Entries()[0].WrappedJob
	done := make(chan struct{})
	go func() { defer close(done); job.Run() }()
	<-task.started
	job.Run()
	close(task.release)
	<-done
	if got := task.calls.Load(); got != 1 {
		t.Fatalf("overlapping calls=%d", got)
	}
	job.Run()
	if got := task.calls.Load(); got != 2 {
		t.Fatalf("next call skipped, calls=%d", got)
	}
}
