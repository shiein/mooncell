package consoleapp

import (
	"net"
	"strings"
	"sync"
	"time"
)

const loginWindow = time.Minute

type loginBucket struct {
	attempts int
	expires  time.Time
}

type loginThrottle struct {
	mu        sync.Mutex
	buckets   map[string]loginBucket
	nextSweep time.Time
}

func (l *loginThrottle) allow(remote, username string, now time.Time) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ipKey, accountKey := "ip:"+host, loginAccountKey(username)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string]loginBucket)
	}
	if !now.Before(l.nextSweep) {
		for key, entry := range l.buckets {
			if !now.Before(entry.expires) {
				delete(l.buckets, key)
			}
		}
		l.nextSweep = now.Add(loginWindow)
	}
	ip, account := l.bucket(ipKey, now), l.bucket(accountKey, now)
	if ip.attempts >= 120 || account.attempts >= 8 {
		return false
	}
	if len(l.buckets) >= 8192 && (ip.attempts == 0 || account.attempts == 0) {
		return false
	}
	ip.attempts++
	account.attempts++
	l.buckets[ipKey], l.buckets[accountKey] = ip, account
	return true
}

func (l *loginThrottle) bucket(key string, now time.Time) loginBucket {
	entry := l.buckets[key]
	if !now.Before(entry.expires) {
		entry = loginBucket{expires: now.Add(loginWindow)}
	}
	return entry
}

func (l *loginThrottle) clearAccount(username string) {
	l.mu.Lock()
	delete(l.buckets, loginAccountKey(username))
	l.mu.Unlock()
}

func loginAccountKey(username string) string { return "user:" + strings.ToLower(username) }
