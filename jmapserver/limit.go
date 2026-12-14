package jmapserver

import (
	"sync"
)

// concurrencyLimiter limits the number of concurrent operations per account.
type concurrencyLimiter struct {
	max int

	sync.Mutex
	count map[string]int // By account name.
}

func newConcurrencyLimiter(max int) *concurrencyLimiter {
	return &concurrencyLimiter{max: max, count: map[string]int{}}
}

// acquire registers an operation in progress for the account, returning false if
// the limit has been reached. If true is returned, release must be called.
func (l *concurrencyLimiter) acquire(accName string) bool {
	l.Lock()
	defer l.Unlock()
	if l.count[accName] >= l.max {
		return false
	}
	l.count[accName]++
	return true
}

func (l *concurrencyLimiter) release(accName string) {
	l.Lock()
	defer l.Unlock()
	l.count[accName]--
	if l.count[accName] <= 0 {
		delete(l.count, accName)
	}
}
