package util

import (
	"errors"
	"testing"
	"time"
)

func TestFormatElapsed(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{0, "0.00s"},
		{1500 * time.Millisecond, "1.50s"},
		{59*time.Second + 999*time.Millisecond, "60.00s"},
		{time.Minute, "1.00m"},
		{90 * time.Second, "1.50m"},
		{time.Hour, "1.00h"},
		{90 * time.Minute, "1.50h"},
	}
	for _, tt := range tests {
		if got := FormatElapsed(tt.d); got != tt.want {
			t.Errorf("FormatElapsed(%v) = %q，期望 %q", tt.d, got, tt.want)
		}
	}
}

func TestMarkInternal(t *testing.T) {
	if MarkInternal(nil) != nil {
		t.Fatal("MarkInternal(nil) 应返回 nil")
	}
	original := errors.New("boom")
	marked := MarkInternal(original)
	if marked.Error() != "boom" {
		t.Fatalf("标记后错误文案应保持不变，got %q", marked.Error())
	}
	if !IsInternal(marked) {
		t.Fatal("标记后的错误应被 IsInternal 识别")
	}
	if IsInternal(original) {
		t.Fatal("未标记的错误不应被 IsInternal 识别")
	}
	if twice := MarkInternal(marked); twice != marked {
		t.Fatal("重复标记应保持幂等")
	}
}
