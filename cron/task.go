package cron

import (
	"fmt"
	"math"
)

// PipeInterface 管道任务接口
type PipeInterface interface {
	TaskInterface
	AddData(data interface{}) error
	GetData() interface{}
	GetCap() int
	GetConsumerCount() int
	RunConsumer(data interface{}, taskCtx *TaskContext)
	EnableParallel() bool
}

// Pipe 管道任务基类，实现生产者/消费者模式。
// 内嵌此结构体实现 PipeInterface。
type Pipe struct {
	Task
	ch    chan interface{}
	chCap int
}

// NewPipe 创建管道，chCap 为 channel 容量
func NewPipe(chCap int) Pipe {
	return Pipe{
		ch:    make(chan interface{}, chCap),
		chCap: chCap,
	}
}

// GetData 从管道取数据（阻塞）
func (p *Pipe) GetData() interface{} {
	return <-p.ch
}

// AddData 向管道添加数据（非阻塞，满时返回错误）
func (p *Pipe) AddData(data interface{}) error {
	select {
	case p.ch <- data:
		return nil
	default:
		return ErrChannelFull
	}
}

// GetCap 返回管道容量
func (p *Pipe) GetCap() int {
	return p.chCap
}

// GetConsumerCount 消费者数量，默认为容量的十分之一
func (p *Pipe) GetConsumerCount() int {
	return int(math.Ceil(float64(p.GetCap()) / 10))
}

// EnableParallel 是否并行消费，默认 true
func (p *Pipe) EnableParallel() bool {
	return true
}

// Data 返回只读通道，供调度器在等待数据时同时监听停止信号。
func (p *Pipe) Data() <-chan any { return p.ch }

func (opts Options) consumer(pipe PipeInterface, stop <-chan struct{}) (func(), int, error) {
	// 保留 PipeInterface 兼容性。单独阻塞在 GetData 上无法在停机时唤醒。
	source, ok := pipe.(interface{ Data() <-chan any })
	if !ok {
		return nil, 0, fmt.Errorf("embed cron.Pipe or implement Data() <-chan any")
	}
	ch := source.Data()
	count := 1
	if pipe.EnableParallel() {
		count = pipe.GetConsumerCount()
	}
	if ch == nil || count <= 0 {
		return nil, 0, fmt.Errorf("missing pipe channel or invalid consumer count %d", count)
	}
	consume := func(data any) {
		if data != nil {
			opts.execute(pipe, true, func(tc *TaskContext) error {
				pipe.RunConsumer(data, tc)
				return nil
			})
		}
	}
	return func() {
		for {
			select {
			case data, ok := <-ch:
				if !ok {
					return
				}
				consume(data)
			case <-stop:
				// 生产者均已退出，只排空队列，不关闭业务持有的通道，以便下次启动。
				for {
					select {
					case data, ok := <-ch:
						if !ok {
							return
						}
						consume(data)
					default:
						return
					}
				}
			}
		}
	}, count, nil
}
