package app

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestListenAddress(t *testing.T) {
	tests := []struct {
		name     string
		override string
		settings map[string]string
		want     string
		wantErr  bool
	}{
		{
			name:     "命令行覆盖优先",
			override: "0.0.0.0:9000",
			settings: map[string]string{"web.host": "127.0.0.1", "web.port": "8765"},
			want:     "0.0.0.0:9000",
		},
		{
			name:     "使用设置",
			settings: map[string]string{"web.host": "192.168.1.2", "web.port": "9001"},
			want:     "192.168.1.2:9001",
		},
		{
			name:     "空设置使用默认值",
			settings: map[string]string{},
			want:     "0.0.0.0:8234",
		},
		{
			name:     "端口非法",
			settings: map[string]string{"web.port": "abc"},
			wantErr:  true,
		},
		{
			name:     "端口越界",
			settings: map[string]string{"web.port": "70000"},
			wantErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := listenAddress(tt.override, tt.settings)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("listenAddress() = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("listenAddress() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("listenAddress() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDisplayAddr(t *testing.T) {
	tests := map[string]string{
		"0.0.0.0:8234": "127.0.0.1:8234",
		":8234":        "127.0.0.1:8234",
		"127.0.0.1:1":  "127.0.0.1:1",
		"[::]:8234":    "[::1]:8234",
	}
	for in, want := range tests {
		if got := displayAddr(in); got != want {
			t.Errorf("displayAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatElapsed(t *testing.T) {
	tests := []struct {
		ms   int64
		want string
	}{
		{1500, "1.5s"},
		{90000, "1.5m"},
		{0, "0.0s"},
	}
	for _, tt := range tests {
		if got := formatElapsed(tt.ms); got != tt.want {
			t.Errorf("formatElapsed(%d) = %q, want %q", tt.ms, got, tt.want)
		}
	}
}

func TestFormatLocalTime(t *testing.T) {
	local := time.Date(2026, 12, 8, 3, 5, 0, 0, time.Local)
	value := local.UTC().Format(time.RFC3339)
	if got, want := formatLocalTime(value), "2026.12.8 3:05"; got != want {
		t.Errorf("formatLocalTime(%q) = %q, want %q", value, got, want)
	}
	if got := formatLocalTime(""); got != "" {
		t.Errorf("formatLocalTime(空) = %q, want 空", got)
	}
	if got, want := formatLocalTime("bad"), "bad"; got != want {
		t.Errorf("formatLocalTime(非法) = %q, want %q", got, want)
	}
}

// ---------- 空闲内存回收 ----------

// swapIdleReclaimForTest 缩短等待并替换回收函数为计数器，测试结束恢复原值。
func swapIdleReclaimForTest(t *testing.T, delay time.Duration) *int32 {
	t.Helper()
	var calls int32
	oldDelay, oldFree := idleReclaimDelay, freeOSMemory
	idleReclaimDelay = delay
	freeOSMemory = func() { atomic.AddInt32(&calls, 1) }
	t.Cleanup(func() {
		idleReclaimDelay = oldDelay
		freeOSMemory = oldFree
	})
	return &calls
}

func waitCalls(t *testing.T, calls *int32, want int32, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for atomic.LoadInt32(calls) < want {
		if time.Now().After(deadline) {
			t.Fatalf("回收调用次数 = %d, 期望 %d", atomic.LoadInt32(calls), want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestIdleMonitorReclaimsOnceWhenIdle(t *testing.T) {
	calls := swapIdleReclaimForTest(t, 5*time.Millisecond)
	var busy int32
	ctx, cancel := context.WithCancel(context.Background())
	mon := startIdleMonitor(ctx, nil, func() bool { return atomic.LoadInt32(&busy) == 1 })
	t.Cleanup(func() {
		cancel()
		mon.Wait()
	})

	mon.Notify()
	waitCalls(t, calls, 1, 2*time.Second)

	// 没有新的结束信号时不做轮询式回收。
	time.Sleep(30 * time.Millisecond)
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("无新通知时不应重复回收，调用次数 = %d", got)
	}
}

func TestIdleMonitorSkipsWhileBusy(t *testing.T) {
	calls := swapIdleReclaimForTest(t, 5*time.Millisecond)
	var busy int32 = 1
	ctx, cancel := context.WithCancel(context.Background())
	mon := startIdleMonitor(ctx, nil, func() bool { return atomic.LoadInt32(&busy) == 1 })
	t.Cleanup(func() {
		cancel()
		mon.Wait()
	})

	mon.Notify()
	time.Sleep(40 * time.Millisecond)
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Fatalf("忙时不应回收，调用次数 = %d", got)
	}

	// 最后一个作业结束：转为空闲并发信号，此时才回收一次。
	atomic.StoreInt32(&busy, 0)
	mon.Notify()
	waitCalls(t, calls, 1, 2*time.Second)
}

func TestIdleMonitorCoalescesBurstSignals(t *testing.T) {
	calls := swapIdleReclaimForTest(t, 20*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	mon := startIdleMonitor(ctx, nil, func() bool { return false })
	t.Cleanup(func() {
		cancel()
		mon.Wait()
	})

	// 一批并发作业连续结束；等待窗口内的信号应被合并为一次回收。
	for i := 0; i < 5; i++ {
		mon.Notify()
	}
	waitCalls(t, calls, 1, 2*time.Second)
	time.Sleep(60 * time.Millisecond)
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("同一批结束事件应只回收一次，调用次数 = %d", got)
	}
}

func TestIdleMonitorStopsOnCancel(t *testing.T) {
	calls := swapIdleReclaimForTest(t, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	mon := startIdleMonitor(ctx, nil, func() bool { return false })

	cancel()
	mon.Wait()
	mon.Notify()
	time.Sleep(20 * time.Millisecond)
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Fatalf("取消后不应再回收，调用次数 = %d", got)
	}
}
