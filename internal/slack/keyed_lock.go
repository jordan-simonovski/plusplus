package slack

import "sync"

// keyedLock runs one holder per key at a time. handleReaction uses it so two reactions
// from the same person on the same message are handled in turn: the second then sees
// who the first credited instead of racing it.
// ponytail: in memory, so it assumes one replica (like replyCooldown); with more, make
// the reactor's targets a conditional write on the reaction row instead.
type keyedLock struct {
	mu   sync.Mutex
	held map[string]*keyedLockEntry
}

type keyedLockEntry struct {
	mu      sync.Mutex
	holders int // holding or waiting; the entry is dropped when it reaches zero
}

// lock waits for key and returns the function that releases it.
func (k *keyedLock) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.held == nil {
		k.held = map[string]*keyedLockEntry{}
	}
	e := k.held[key]
	if e == nil {
		e = &keyedLockEntry{}
		k.held[key] = e
	}
	e.holders++
	k.mu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		if e.holders--; e.holders == 0 {
			delete(k.held, key)
		}
		k.mu.Unlock()
	}
}
