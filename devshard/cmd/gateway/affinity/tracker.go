package affinity

import (
	"container/list"
	"sync"
	"time"
)

const shareFloor = 8

type Limits struct {
	TTL             time.Duration
	MaxEntries      int
	MaxPinAge       time.Duration
	ShareCap        int
	MinCachedTokens uint64
}

type Weights func() map[string]int

type entry struct {
	keys         []Key
	participant  string
	session      string
	pinnedAt     time.Time
	recordedAt   time.Time
	promptTokens uint64
	capped       bool
}

// See README.md.
type Tracker struct {
	limits  func() Limits
	weights Weights
	now     func() time.Time

	mu      sync.Mutex
	entries map[Key]*list.Element
	order   *list.List
	held    map[string]int
	pinned  int
}

func NewTracker(limits func() Limits, weights Weights, now func() time.Time) *Tracker {
	return &Tracker{limits: limits, weights: weights, now: now, entries: map[Key]*list.Element{}, order: list.New(), held: map[string]int{}}
}

func (t *Tracker) Lookup(key Key, promptTokens uint64) (string, Status) {
	t.mu.Lock()
	defer t.mu.Unlock()
	element, known := t.entries[key]
	if !known {
		return NoParticipant, StatusNew
	}
	found := element.Value.(*entry)
	bounds := t.limits()
	now := t.now()
	switch {
	case found.expired(now, bounds):
		t.remove(element)
		return NoParticipant, StatusExpired
	case found.capped:
		t.remove(element)
		return NoParticipant, StatusShareCapped
	case now.Sub(found.pinnedAt) > bounds.MaxPinAge:
		t.remove(element)
		return NoParticipant, StatusPinAged
	case min(found.promptTokens, promptTokens) < bounds.MinCachedTokens:
		return NoParticipant, StatusBelowMinCached
	}
	return found.participant, StatusHit
}

func (t *Tracker) Session(key Key) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	element, known := t.entries[key]
	if !known || element.Value.(*entry).expired(t.now(), t.limits()) {
		return NoSession
	}
	return element.Value.(*entry).session
}

func (t *Tracker) Record(key Key, participant, session string, promptTokens uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	bounds := t.limits()
	fresh := entry{keys: []Key{key}, participant: participant, session: session, pinnedAt: now, recordedAt: now, promptTokens: promptTokens}
	element := t.entries[key]
	if element == nil {
		t.pin(nil, fresh, bounds)
	} else if found := element.Value.(*entry); found.participant == participant && now.Sub(found.pinnedAt) <= bounds.MaxPinAge {
		found.recordedAt = now
		if session != NoSession {
			found.session = session
		}
		if !found.holdsLongerPrefix(promptTokens, bounds) {
			found.promptTokens = promptTokens
		}
		t.order.MoveToFront(element)
	} else if !found.outweighs(participant, promptTokens, now, bounds) {
		t.pin(element, fresh, bounds)
	}
	t.shed(now, bounds)
}

func (t *Tracker) Alias(key, alias Key) {
	t.mu.Lock()
	defer t.mu.Unlock()
	element, known := t.entries[key]
	if !known {
		return
	}
	if previous, taken := t.entries[alias]; taken {
		if previous == element {
			return
		}
		t.remove(previous)
	}
	found := element.Value.(*entry)
	found.keys = append(found.keys, alias)
	t.entries[alias] = element
	t.shed(t.now(), t.limits())
}

func (t *Tracker) shed(now time.Time, bounds Limits) {
	for oldest := t.order.Back(); oldest != nil; oldest = t.order.Back() {
		overBound := len(t.entries) > bounds.MaxEntries && t.order.Len() > 1
		if !overBound && now.Sub(oldest.Value.(*entry).recordedAt) <= bounds.TTL {
			return
		}
		t.remove(oldest)
	}
}

func (e *entry) expired(now time.Time, bounds Limits) bool {
	return now.Sub(e.recordedAt) > bounds.TTL
}

func (e *entry) outweighs(participant string, promptTokens uint64, now time.Time, bounds Limits) bool {
	return !e.capped && e.participant != participant && e.holdsLongerPrefix(promptTokens, bounds) &&
		now.Sub(e.recordedAt) <= bounds.TTL && now.Sub(e.pinnedAt) <= bounds.MaxPinAge
}

func (e *entry) holdsLongerPrefix(promptTokens uint64, bounds Limits) bool {
	return bounds.MinCachedTokens > 0 && e.promptTokens >= bounds.MinCachedTokens && e.promptTokens > promptTokens
}

func (t *Tracker) pin(previous *list.Element, fresh entry, bounds Limits) {
	if previous != nil {
		replaced := previous.Value.(*entry)
		fresh.keys = replaced.keys
		if fresh.session == NoSession {
			fresh.session = replaced.session
		}
		t.remove(previous)
	}
	fresh.capped = t.pastShare(fresh.participant, bounds.ShareCap)
	if !fresh.capped {
		t.held[fresh.participant]++
		t.pinned++
	}
	element := t.order.PushFront(&fresh)
	for _, key := range fresh.keys {
		t.entries[key] = element
	}
}

func (t *Tracker) pastShare(participant string, sharePercent int) bool {
	if t.weights == nil || t.held[participant]+1 <= shareFloor {
		return false
	}
	slots := t.weights()
	total := 0
	for _, count := range slots {
		total += count
	}
	if total == 0 {
		return false
	}
	return (t.held[participant]+1)*total*100 > sharePercent*(t.pinned+1)*slots[participant]
}

func (t *Tracker) remove(element *list.Element) {
	removed := element.Value.(*entry)
	for _, key := range removed.keys {
		delete(t.entries, key)
	}
	t.order.Remove(element)
	if removed.capped {
		return
	}
	t.pinned--
	if t.held[removed.participant]--; t.held[removed.participant] == 0 {
		delete(t.held, removed.participant)
	}
}

func (t *Tracker) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}
