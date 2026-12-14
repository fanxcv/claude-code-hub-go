package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/jobs"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
)

// 后台任务收尾受退出总截止约束：卡住的任务必须在截止时返回错误，而不是静默放行。
func TestJobsRuntimeStopHonorsDeadline(t *testing.T) {
	scheduler := jobs.NewScheduler(jobs.SchedulerOptions{Stagger: time.Nanosecond})
	started := make(chan struct{})
	release := make(chan struct{})
	if err := scheduler.Register(jobs.Task{
		Name: "stuck",
		Run: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			<-release
			return ctx.Err()
		},
	}); err != nil {
		t.Fatalf("登记失败: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	wait := &sync.WaitGroup{}
	scheduler.Start(runCtx, wait)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("任务未启动")
	}

	runtime := &jobsRuntime{scheduler: scheduler, cancel: cancel, wait: wait, logger: logx.New(nil)}
	deadline, cancelDeadline := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancelDeadline()
	startedAt := time.Now()
	err := runtime.Stop(deadline)
	elapsed := time.Since(startedAt)
	close(release)
	wait.Wait()

	if err == nil {
		t.Fatal("任务未在截止内退出时必须报错")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应保留总截止的结论, 收到 %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("后台任务收尾越过截止：耗时 %v", elapsed)
	}
}

// ops 运行时同理：Redis 关闭与任务等待都不能越过总截止。
func TestOpsRuntimeStopHonorsDeadline(t *testing.T) {
	release := make(chan struct{})
	wait := &sync.WaitGroup{}
	wait.Add(1)
	go func() {
		defer wait.Done()
		<-release
	}()
	runtime := &opsRuntime{
		cancel: func() {},
		wait:   wait,
		logger: logx.New(nil),
	}

	deadline, cancelDeadline := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancelDeadline()
	startedAt := time.Now()
	err := runtime.Stop(deadline)
	elapsed := time.Since(startedAt)
	close(release)
	wait.Wait()

	if err == nil {
		t.Fatal("ops 任务未在截止内退出时必须报错")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应保留总截止的结论, 收到 %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("ops 收尾越过截止：耗时 %v", elapsed)
	}
}
