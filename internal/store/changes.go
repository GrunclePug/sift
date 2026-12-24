package store

import "sync"

// changeFeed tells subscribers that items may have changed.
type changeFeed struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

// Subscribe returns a channel that receives after items were added, edited or
// removed, and a function that ends the subscription. Changes nobody has
// received yet arrive as one, so a subscriber rereads what it needs.
func (s *Store) Subscribe() (changes <-chan struct{}, unsubscribe func()) {
	ch := make(chan struct{}, 1)
	s.changes.mu.Lock()
	defer s.changes.mu.Unlock()
	if s.changes.subs == nil {
		s.changes.subs = make(map[chan struct{}]struct{})
	}
	s.changes.subs[ch] = struct{}{}
	return ch, func() {
		s.changes.mu.Lock()
		defer s.changes.mu.Unlock()
		delete(s.changes.subs, ch)
	}
}

// itemsChanged wakes every subscriber. Methods that write items defer it, so
// it also runs after a write that failed or changed nothing.
func (s *Store) itemsChanged() {
	s.changes.mu.Lock()
	defer s.changes.mu.Unlock()
	for ch := range s.changes.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Wake has every subscriber read the items again, for a change to how they are
// shown that the store does not know about.
func (s *Store) Wake() { s.itemsChanged() }
