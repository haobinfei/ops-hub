package exec

// 日志落盘：写本地缓冲，定期整段上传。
//
// 为什么不是「每行写一次对象存储」：一次 plan 几千行，逐行上传等于给对象存储
// 打请求风暴，而这些请求一条都不值得。整段覆盖上传（3 秒一次）的代价是
// 极端情况下丢最后 3 秒的日志 —— 可以接受。
//
// 为什么不是「跑完再上传」：apply 跑到一半卡住时，人最需要看的正是已经输出的那部分。

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/haobinfei/ops-hub/internal/iac/artifact"
)

type logSink struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	store artifact.Store
	key   string
	onPut func(size int)
}

func newLogSink(store artifact.Store, key string) *logSink {
	return &logSink{store: store, key: key}
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// 单次 run 的日志上限 8MB：超过之后只保留最后一段，避免一个死循环把桶写爆。
	if l.buf.Len() > 8<<20 {
		b := l.buf.Bytes()
		trimmed := b[len(b)-(4<<20):]
		l.buf.Reset()
		l.buf.WriteString("…（日志超过 8MB，已截断前段）\n")
		l.buf.Write(trimmed)
	}
	return l.buf.Write(p)
}

// snapshot 复制一份当前内容，避免上传时阻塞正在写日志的进程。
func (l *logSink) snapshot() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]byte, l.buf.Len())
	copy(out, l.buf.Bytes())
	return out
}

func (l *logSink) flush(ctx context.Context) error {
	b := l.snapshot()
	if len(b) == 0 {
		return nil
	}
	if err := l.store.Put(ctx, l.key, bytes.NewReader(b), int64(len(b)), "text/plain; charset=utf-8"); err != nil {
		return err
	}
	if l.onPut != nil {
		l.onPut(len(b))
	}
	return nil
}

// runTicker 在后台定期 flush，返回停止函数。停止时会做最后一次上传。
func (l *logSink) runTicker(ctx context.Context, every time.Duration) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-t.C:
				fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_ = l.flush(fctx)
				cancel()
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		// 最后一次用独立 ctx：父 ctx 可能已经因为超时被取消，
		// 而"最后几行日志"恰恰是最需要留下的。
		fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = l.flush(fctx)
	}
}
