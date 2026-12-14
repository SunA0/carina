// Package cron 提供秒级调度、事务任务和管道消费。
package cron

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"time"

	"github.com/suna0/carina/db"
	"github.com/suna0/carina/tracing"
	"gorm.io/gorm"
)

// TaskInterface 是定时任务的执行契约。
type TaskInterface interface {
	Run(ctx *TaskContext) error
	GetName() string
	IsEnableTx() bool
}

// Task 是默认启用事务的定时任务基类。
type Task struct {
	name string
}

// NewTask 创建任务基类。
func NewTask(name string) Task { return Task{name: name} }

// Run 由具体任务覆盖。
func (t *Task) Run(ctx *TaskContext) error { return fmt.Errorf("cron: Run not implemented") }

// GetName 返回注册名称。
func (t *Task) GetName() string { return t.name }

// IsEnableTx 决定是否为本次执行开启独立事务。
func (t *Task) IsEnableTx() bool { return true }

// TaskContext 保存单次执行的上下文。
type TaskContext struct {
	Ctx context.Context
	db  *gorm.DB
}

// DB 优先返回任务事务，无事务时按需获取数据库句柄。
func (tc *TaskContext) DB() *gorm.DB {
	if tc.db != nil {
		return tc.db
	}
	return db.GetDBWithContext(tc.Ctx)
}

// Context 返回传给业务层的上下文。
func (tc *TaskContext) Context() context.Context { return tc.Ctx }

// GetCtx 兼容旧任务读取业务上下文的方式。
func (tc *TaskContext) GetCtx() context.Context { return tc.Context() }

type taskNameKey struct{}

// TaskName 返回上下文中的任务名称，非任务上下文返回空字符串。
func TaskName(ctx context.Context) string {
	name, _ := ctx.Value(taskNameKey{}).(string)
	return name
}

// CronTaskContextCallback 为每次执行构造业务上下文。
type CronTaskContextCallback func(context.Context) context.Context

// CronTaskFinishCallback 在执行成功且事务已提交后调用。
type CronTaskFinishCallback func(context.Context)

// Options 配置调度器，零值允许同一任务并发执行。
type Options struct {
	ContextCallback    CronTaskContextCallback
	FinishCallback     CronTaskFinishCallback
	SkipIfStillRunning bool
}

// execute 将恢复边界放在事务外，确保回滚先于异常日志，完成回调不持有已结束的事务。
func (opts Options) execute(task TaskInterface, consume bool, fn func(*TaskContext) error) (err error) {
	start := time.Now()
	operation := "task"
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("cron: %s panic: %v\n%s", operation, p, debug.Stack())
		}
		if err != nil {
			log.Printf("[cron] %s failed after %v: %v", operation, time.Since(start), err)
		} else {
			log.Printf("[cron] %s done, cost %v", operation, time.Since(start))
		}
	}()

	name := task.GetName()
	operation = name
	if consume {
		operation += ".consume"
	}
	ctx := context.WithValue(context.Background(), taskNameKey{}, name)
	ctx, span := tracing.StartSpan(ctx, "cron."+operation)
	defer span.End()
	if opts.ContextCallback != nil {
		ctx = opts.ContextCallback(ctx)
		if ctx == nil {
			return fmt.Errorf("cron: %s context callback returned nil", name)
		}
	}
	// 管道消费者与生产者并发执行，消费者自行决定单条数据的事务边界。
	if !consume && task.IsEnableTx() {
		err = db.WithTransaction(ctx, func(tx *gorm.DB) error {
			return fn(&TaskContext{Ctx: db.ContextWithTx(ctx, tx), db: tx})
		})
	} else {
		err = fn(&TaskContext{Ctx: ctx})
	}
	if err == nil && opts.FinishCallback != nil {
		opts.FinishCallback(ctx)
	}
	return err
}

type funcTask struct {
	Task
	fn func() error
}

func (t *funcTask) Run(ctx *TaskContext) error {
	if t.fn == nil {
		return nil
	}
	return t.fn()
}
