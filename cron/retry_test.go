package cron

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestBatchRetryOutcomes(t *testing.T) {
	var ok, failed, recorded, actions atomic.Int32
	failure := errors.New("failed")
	err := RunRetryTasks(context.Background(), 0, RetryTaskParam{
		Workers:  2,
		GetDatas: func() []any { return []any{"skip", "ok", "error", "panic"} },
		BeforeAction: func(item any) error {
			if item == "skip" {
				return failure
			}
			return nil
		},
		DoAction: func(ctx context.Context, attempt int, item any) error {
			actions.Add(1)
			if attempt != 1 {
				t.Errorf("attempt %d", attempt)
			}
			switch item {
			case "panic":
				panic("broken")
			case "error":
				return failure
			}
			return nil
		},
		AfterActionSuccess: func(any) error { ok.Add(1); return nil },
		AfterActionFail:    func(any) error { failed.Add(1); return nil },
		RecordFailByPanic: func(item any, msg string) {
			if item == "panic" && msg == "broken" {
				recorded.Add(1)
			}
		},
	})
	if !errors.Is(err, failure) || ok.Load() != 1 || failed.Load() != 2 || recorded.Load() != 1 || actions.Load() != 3 {
		t.Fatalf("err=%v success=%d failure=%d panic=%d actions=%d", err, ok.Load(), failed.Load(), recorded.Load(), actions.Load())
	}
}

func TestBatchRetryAndCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var attempts int
	p := RetryTaskParam{
		GetDatas: func() []any { return []any{1} },
		DoAction: func(ctx context.Context, attempt int, item any) error {
			attempts++
			if attempt == 1 {
				return errors.New("retry")
			}
			return nil
		},
	}
	if err := RunRetryTasks(ctx, 3*time.Second, p); err != nil || attempts != 2 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
	p.DoAction = func(context.Context, int, any) error { cancel(); return errors.New("stop") }
	if err := RunRetryTasks(ctx, time.Minute, p); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}
