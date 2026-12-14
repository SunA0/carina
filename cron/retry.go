package cron

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/suna0/carina/backoff"
)

// ErrChannelFull 表示管道已满。
var ErrChannelFull = errors.New("cron: channel is full")

// RetryPolicy 指定首次调用之外的重试次数及等待毫秒数。
type RetryPolicy struct {
	MaxRetries int
	IntervalMs int
}

// DefaultRetryPolicy 默认每秒重试一次，最多重试三次。
var DefaultRetryPolicy = RetryPolicy{MaxRetries: 3, IntervalMs: 1000}

// WithRetry 按固定间隔重试，成功时立即返回。
func WithRetry(policy RetryPolicy, fn func() error) error {
	for i := 0; ; i++ {
		err := fn()
		if err == nil || i >= policy.MaxRetries {
			return err
		}
		time.Sleep(time.Duration(policy.IntervalMs) * time.Millisecond)
	}
}

// RetryTaskParam 定义批量任务的取数、领取、执行和结果回调。
// GetDatas 与 DoAction 必填，其余回调可选。并发回调必须保证线程安全。
type RetryTaskParam struct {
	GetDatas           func() []any
	BeforeAction       func(data any) error
	DoAction           func(ctx context.Context, times int, data any) error
	AfterActionSuccess func(data any) error
	AfterActionFail    func(data any) error
	GetTaskDataId      func(data any) string
	RecordFailByPanic  func(data any, message string)
	Workers            int
}

// RunRetryTasks 有界并行处理本批数据，等待所有回调完成并合并错误。
// maxElapsed 限制每条数据的重试窗口，零值只执行一次。Workers 默认为 1。
func RunRetryTasks(ctx context.Context, maxElapsed time.Duration, p RetryTaskParam) (err error) {
	if p.GetDatas == nil || p.DoAction == nil || p.Workers < 0 || maxElapsed < 0 {
		return fmt.Errorf("cron: invalid retry task parameters")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("cron: fetch retry data panic: %v", v)
		}
	}()
	items := p.GetDatas()
	errs := make([]error, len(items))
	var wg sync.WaitGroup
	workers := min(len(items), max(1, p.Workers))
	jobs := make(chan int)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for index := range jobs {
				if ctx.Err() == nil {
					errs[index] = p.process(ctx, maxElapsed, items[index])
				}
			}
		}()
	}
dispatch:
	for i := range items {
		select {
		case <-ctx.Done():
			break dispatch
		case jobs <- i:
		}
	}
	close(jobs)
	wg.Wait()
	return errors.Join(append(errs, ctx.Err())...)
}

// process 隔离单条数据的异常，结果回调失败时不重复业务动作。
func (p RetryTaskParam) process(ctx context.Context, limit time.Duration, data any) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = errors.Join(err, fmt.Errorf("cron: retry callback panic: %v", v))
		}
	}()
	id := ""
	if p.GetTaskDataId != nil {
		id = p.GetTaskDataId(data)
	}
	if p.BeforeAction != nil {
		if err := p.BeforeAction(data); err != nil {
			return fmt.Errorf("cron: claim %s: %w", id, err)
		}
	}
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("cron: action %s panic: %v", id, v)
			if p.RecordFailByPanic != nil {
				defer p.RecordFailByPanic(data, fmt.Sprint(v))
			}
		}
		if err == nil {
			if p.AfterActionSuccess != nil {
				err = p.AfterActionSuccess(data)
			}
		} else if p.AfterActionFail != nil {
			err = errors.Join(err, p.AfterActionFail(data))
		}
	}()
	b := backoff.NewExponentialBackOff()
	b.Multiplier = 1.8
	b.MaxElapsedTime = limit
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err = p.DoAction(ctx, attempt, data)
		if err == nil {
			return nil
		}
		wait := b.NextBackOff()
		if wait == backoff.Stop || b.GetElapsedTime()+wait > limit {
			return fmt.Errorf("cron: action %s: %w", id, err)
		}
		log.Printf("[cron] %s attempt %d failed: %v, retry in %s", id, attempt, err, wait)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
