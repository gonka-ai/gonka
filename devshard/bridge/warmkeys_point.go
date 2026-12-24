package bridge

import "context"

type warmKeyPoint struct {
	entry   WarmKeyEntry
	through int64
}

type warmKeyPointFetcher interface {
	FetchWarmKeyEntryWithHeight(context.Context, string, uint64) (WarmKeyEntry, bool, int64, error)
}

func (entry WarmKeyEntry) atHeight(height int64) (WarmKeyEntry, bool) {
	if entry.GrantedAtHeight > height {
		return WarmKeyEntry{}, false
	}
	if entry.RevokedAtHeight > height {
		entry.RevokedAtHeight, entry.End = 0, ""
	}
	return entry, true
}

func (entry WarmKeyEntry) matchesGrant(granter string, id uint64) bool {
	return entry.Granter == granter && entry.ID == id && entry.Grantee != "" && entry.GrantedAtHeight > 0 &&
		((entry.RevokedAtHeight == 0 && entry.End == "") || entry.RevokedAtHeight >= entry.GrantedAtHeight)
}

// WarmKeyEntryAtHeight checks one grant without building the participant's historical log.
func (c *WarmKeyLogCopy) WarmKeyEntryAtHeight(granter string, id uint64, height int64) (WarmKeyEntry, bool, error) {
	if c == nil || granter == "" || id == 0 || height <= 0 {
		return WarmKeyEntry{}, false, ErrWarmKeyViewBehind
	}
	c.mu.Lock()
	generation := c.resetGen
	entry, found, covered := c.readPointLocked(granter, id, height)
	c.mu.Unlock()
	if covered {
		return entry, found, nil
	}
	if source, ok := c.fetch.(warmKeyPointFetcher); ok {
		ctx, cancel := context.WithTimeout(context.Background(), warmKeyFetchTimeout)
		defer cancel()
		row, exists, through, err := source.FetchWarmKeyEntryWithHeight(ctx, granter, id)
		if err != nil {
			return WarmKeyEntry{}, false, err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.resetGen != generation || through < height {
			return WarmKeyEntry{}, false, ErrWarmKeyViewBehind
		}
		if !exists {
			return WarmKeyEntry{}, false, nil
		}
		if !row.matchesGrant(granter, id) || row.GrantedAtHeight > through || row.RevokedAtHeight > through {
			return WarmKeyEntry{}, false, ErrWarmKeyViewBehind
		}
		g := c.granters[granter]
		if g == nil {
			g = &granterLog{entries: make(map[uint64]WarmKeyEntry)}
			c.granters[granter] = g
		}
		if g.points == nil {
			g.points = make(map[uint64]warmKeyPoint)
		}
		if through >= g.points[id].through {
			g.points[id] = warmKeyPoint{entry: row, through: through}
		}
		entry, found = row.atHeight(height)
		return entry, found, nil
	}
	if _, ok := c.fetch.(WarmKeyHeightFetcher); !ok {
		return WarmKeyEntry{}, false, ErrWarmKeyViewBehind
	}
	if err := c.load(granter, false); err != nil {
		return WarmKeyEntry{}, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, found, covered = c.readPointLocked(granter, id, height)
	if !covered {
		return WarmKeyEntry{}, false, ErrWarmKeyViewBehind
	}
	return entry, found, nil
}

func (c *WarmKeyLogCopy) readPointLocked(granter string, id uint64, height int64) (WarmKeyEntry, bool, bool) {
	g := c.granters[granter]
	if g == nil {
		return WarmKeyEntry{}, false, false
	}
	var entry WarmKeyEntry
	var through int64
	var found bool
	if c.coverageLocked(g, height) {
		entry, found = g.confirmed[id]
		through = g.coveredHeight
	} else if point, ok := g.points[id]; ok && (point.entry.Ended() || c.feed.covers(point.through, height)) {
		entry, found, through = point.entry, true, point.through
		if entry.Ended() {
			through = height
		}
	} else {
		return WarmKeyEntry{}, false, false
	}
	for through < height {
		through++
		for _, change := range c.feed.changes[through] {
			if change.Granter == granter && change.ID == id {
				entry = mergeWarmKeyChange(entry, change)
				found = true
			}
		}
	}
	if !found {
		return WarmKeyEntry{}, false, true
	}
	if !entry.matchesGrant(granter, id) {
		return WarmKeyEntry{}, false, false
	}
	entry, found = entry.atHeight(height)
	return entry, found, true
}
