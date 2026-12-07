package consoleapp

import (
	"testing"
	"time"
)

func TestLoginThrottleAcrossSourcesAndExpiry(t *testing.T) {
	var limiter loginThrottle
	now := time.Now()
	for i := 0; i < 8; i++ {
		if !limiter.allow("192.0.2.1:1000", "alice", now) {
			t.Fatal("valid attempt was refused early")
		}
	}
	if limiter.allow("192.0.2.2:1000", "alice", now) {
		t.Fatal("switching sources reset the account limit")
	}
	if !limiter.allow("192.0.2.2:1000", "bob", now) ||
		!limiter.allow("192.0.2.2:1000", "alice", now.Add(loginWindow)) {
		t.Fatal("account limit affected another account or did not expire")
	}
}
