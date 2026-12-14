package cron

import (
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/robfig/cron/v3"
)

// Scheduler 维护一组任务和它们的运行状态。注册及选定任务在启动前完成。
type Scheduler struct {
	mu      sync.Mutex
	opts    Options
	tasks   map[string]*CronTask
	only    string
	running *schedulerRun
}

type schedulerRun struct {
	clock   *cron.Cron
	stop    chan struct{}
	workers sync.WaitGroup
	once    sync.Once
}

// NewScheduler 创建独立调度器，不启动后台协程。
func NewScheduler(opts Options) *Scheduler {
	return &Scheduler{opts: opts, tasks: make(map[string]*CronTask)}
}

// CronTask 是已注册的任务及其调度配置。
type CronTask struct {
	scheduler *Scheduler
	name      string
	task      TaskInterface
	spec      string
	pipe      PipeInterface
}

// OnlyRun 指定下次启动只运行此任务，多次调用以最后一次为准。
func (t *CronTask) OnlyRun() {
	s := t.scheduler
	s.mu.Lock()
	defer s.mu.Unlock()
	s.only = t.name
}

// RegisterTask 注册秒级任务，同名注册替换下次启动使用的定义。
func (s *Scheduler) RegisterTask(task TaskInterface, spec string) *CronTask {
	return s.register(task, nil, spec)
}

// RegisterFunc 注册默认启用事务的函数式任务。
func (s *Scheduler) RegisterFunc(name, spec string, fn func() error) *CronTask {
	return s.RegisterTask(&funcTask{Task: NewTask(name), fn: fn}, spec)
}

// RegisterPipeTask 注册管道任务，消费者随调度器一起启动和停止。
func (s *Scheduler) RegisterPipeTask(task PipeInterface, spec string) *CronTask {
	return s.register(task, task, spec)
}

func (s *Scheduler) register(task TaskInterface, pipe PipeInterface, spec string) *CronTask {
	name := task.GetName()
	t := &CronTask{scheduler: s, name: name, task: task, pipe: pipe, spec: strings.TrimSpace(spec)}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks[name] = t
	return t
}

// Start 校验全部选中任务后统一启动。运行期间重复调用不会重复调度。
func (s *Scheduler) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running != nil {
		return nil
	}
	opts := s.opts
	var wrappers []cron.JobWrapper
	if opts.SkipIfStillRunning {
		wrappers = append(wrappers, cron.SkipIfStillRunning(cron.DefaultLogger))
	}
	r := &schedulerRun{
		clock: cron.New(cron.WithSeconds(), cron.WithChain(wrappers...)),
		stop:  make(chan struct{}),
	}
	var consumers []func()
	for name, t := range s.tasks {
		if s.only != "" && s.only != name {
			continue
		}
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("cron: empty task name")
		}
		if (strings.HasPrefix(t.spec, "TZ=") || strings.HasPrefix(t.spec, "CRON_TZ=")) && !strings.Contains(t.spec, " ") {
			return fmt.Errorf("cron: %s: missing schedule after timezone", name)
		}
		_, err := r.clock.AddFunc(t.spec, func() { opts.execute(t.task, false, t.task.Run) })
		if err != nil {
			return fmt.Errorf("cron: %s: %w", name, err)
		}
		if t.pipe != nil {
			consumer, count, err := opts.consumer(t.pipe, r.stop)
			if err != nil {
				return fmt.Errorf("cron: %s: %w", name, err)
			}
			for i := 0; i < count; i++ {
				consumers = append(consumers, consumer)
			}
		}
	}
	s.running = r
	r.workers.Add(len(consumers))
	for _, consume := range consumers {
		go func() {
			defer r.workers.Done()
			consume()
		}()
	}
	r.clock.Start()
	log.Printf("[cron] started %d tasks", len(r.clock.Entries()))
	return nil
}

// Stop 停止触发，等待在途任务结束及管道排空。应由任务外的协程调用。
func (s *Scheduler) Stop() {
	s.mu.Lock()
	r := s.running
	s.mu.Unlock()
	if r == nil {
		return
	}
	r.once.Do(func() {
		<-r.clock.Stop().Done()
		close(r.stop)
		r.workers.Wait()
		s.mu.Lock()
		s.running = nil
		s.mu.Unlock()
	})
}

var defaultScheduler = NewScheduler(Options{})

// SetCronTaskCallback 设置默认调度器下次启动使用的上下文和成功回调。
func SetCronTaskCallback(before CronTaskContextCallback, finish CronTaskFinishCallback) {
	s := defaultScheduler
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.ContextCallback, s.opts.FinishCallback = before, finish
}

// RegisterTask 向默认调度器注册秒级定时任务。
func RegisterTask(task TaskInterface, spec string) *CronTask {
	return defaultScheduler.RegisterTask(task, spec)
}

// RegisterFunc 向默认调度器注册函数式定时任务。
func RegisterFunc(name string, spec string, fn func() error) *CronTask {
	return defaultScheduler.RegisterFunc(name, spec, fn)
}

// RegisterPipeTask 向默认调度器注册管道任务。
func RegisterPipeTask(task PipeInterface, spec string) *CronTask {
	return defaultScheduler.RegisterPipeTask(task, spec)
}

// StartCronTasks 启动默认调度器，启动失败时记录错误。
func StartCronTasks() {
	if err := defaultScheduler.Start(); err != nil {
		log.Printf("[cron] start failed: %v", err)
	}
}

// StopCronTasks 停止默认调度器并等待在途任务与管道消费者退出。
func StopCronTasks() { defaultScheduler.Stop() }
