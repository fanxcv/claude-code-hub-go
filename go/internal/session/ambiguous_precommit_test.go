package session

import (
	"testing"
	"time"
)

func TestSessionCooldownTTLSeparatesAmbiguousErrors(t *testing.T) {
	if got := sessionCooldownTTLFor(AmbiguousPrecommitCooldownMarker); got != 2*time.Second {
		t.Fatalf("歧义错误冷却 = %v，期望 2 秒", got)
	}
	for _, marker := range []string{"42", UpstreamStreamCutCooldownMarker} {
		if got := sessionCooldownTTLFor(marker); got != 60*time.Second {
			t.Fatalf("既有冷却 %q = %v，期望保留 60 秒", marker, got)
		}
	}
}
