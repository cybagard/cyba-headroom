package lease

import (
	"slices"

	"github.com/cybagard/cyba-headroom/internal/protocol"
)

// SetAlive replaces b's process check, for tests.
func SetAlive(b *Book, f func(pid int) bool) { b.alive = f }

// HasVerdict reports whether b keeps a verdict on the resource key.
func HasVerdict(b *Book, key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.verdicts[key] != nil
}

// Bound returns the resource keys the open lease id has bound, sorted.
func Bound(b *Book, id string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var keys []string
	for _, e := range b.open {
		if e.ID == id {
			for k := range e.bound {
				keys = append(keys, k)
			}
		}
	}
	slices.Sort(keys)
	return keys
}

// Bind makes the open lease id bind container too, adopted or not
// (entry.adopted): no call makes a run's do so today.
func Bind(b *Book, id, container string, adopted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, e := range b.open {
		if k := "container:" + container; e.ID == id {
			e.bound[k] = true
			if adopted {
				e.adopted[k] = true
			}
		}
	}
}

// Bindings are the open leases that bind container id, oldest first, each
// marked " (adopted)" if it adopted it (entry.adopted).
func Bindings(b *Book, id string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, e := range b.open {
		if k := "container:" + id; e.bound[k] {
			out = append(out, e.ID+map[bool]string{true: " (adopted)"}[e.adopted[k]])
		}
	}
	return out
}

// Waiting returns b's queue of waiting calls, first come first (#72).
func Waiting(b *Book) []protocol.Waiter { return b.Waiting() }
