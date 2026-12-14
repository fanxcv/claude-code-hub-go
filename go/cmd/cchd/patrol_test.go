package main

import (
	"testing"
	"time"
)

// TestLiveLeaseRenewEvery 钉住续租节奏的钳位：阈值/6，下限 10 秒、上限 5 分钟。
func TestLiveLeaseRenewEvery(t *testing.T) {
	for _, testCase := range []struct {
		threshold time.Duration
		want      time.Duration
	}{
		{30 * time.Minute, 5 * time.Minute},
		{time.Hour, 5 * time.Minute},
		{time.Minute, 10 * time.Second},
		{0, 10 * time.Second},
	} {
		if got := liveLeaseRenewEvery(testCase.threshold); got != testCase.want {
			t.Errorf("阈值 %s 的续租节奏应为 %s，实际 %s", testCase.threshold, testCase.want, got)
		}
	}
}
