package incr

import (
	"testing"
	"time"
)

func TestCommitTimeoutScalesWithRecordCount(t *testing.T) {
	if got := commitTimeout(0); got != commitBaseTimeout {
		t.Fatalf("空版本超时 = %v，期望 %v", got, commitBaseTimeout)
	}
	if got, want := commitTimeout(1000), commitBaseTimeout+1000*commitPerRecordTimeout; got != want {
		t.Fatalf("1000 条记录超时 = %v，期望 %v", got, want)
	}
	if commitTimeout(190000) <= 10*time.Second {
		t.Fatal("大版本提交超时不应仍停留在 10s 量级")
	}
}

func TestCleanupBudgetScalesAndCaps(t *testing.T) {
	if got := cleanupBudget(0); got != cleanupBaseTimeout {
		t.Fatalf("空清理预算 = %v，期望 %v", got, cleanupBaseTimeout)
	}
	if got, want := cleanupBudget(100), cleanupBaseTimeout+100*cleanupPerVolumeTimeout; got != want {
		t.Fatalf("100 个卷预算 = %v，期望 %v", got, want)
	}
	if got := cleanupBudget(1_000_000); got != cleanupMaxTimeout {
		t.Fatalf("超大清理预算 = %v，期望上限 %v", got, cleanupMaxTimeout)
	}
}
