package bridge

import "context"

type warmKeyPoint struct {
	entry   WarmKeyEntry
	through int64 // authoritative RPC height, independent of feed compaction
}

// Fold only changes for known IDs. The other points advance implicitly,
// so evicting an empty block never needs to scan the entire point cache.
func (feed *warmKeyFeed) pointThrough(p warmKeyPoint) int64 {
	if feed.foldedFrom != 0 && p.through >= feed.foldedFrom-1 {
		return max(p.through, feed.first-1)
	}
	return p.through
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
		// An RPC error can lose its response header. Only a query at a
		// known height can distinguish an absent grant from a lagging node.
		if exists || through != 0 {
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
			c.storePointLocked(row, through)
			entry, found = row.atHeight(height)
			return entry, found, nil
		}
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
	if c.resetGen != generation || !covered {
		return WarmKeyEntry{}, false, ErrWarmKeyViewBehind
	}
	return entry, found, nil
}

func (c *WarmKeyLogCopy) storePointLocked(row WarmKeyEntry, through int64) {
	g := c.granters[row.Granter]
	if g == nil {
		g = &granterLog{entries: make(map[uint64]WarmKeyEntry)}
		c.granters[row.Granter] = g
	}
	if through < g.repairHeight || (g.complete && through <= g.confirmedHeight) || through < g.points[row.ID].through {
		return
	}
	// A missing grant may be one half of a replacement. A previous point
	// read for another ID can therefore have missed its revocation too.
	if gap := c.missingChangeLocked(g, row); gap > g.repairHeight {
		// Keep older RPC responses out, but retry a batch only if the
		// suspected gap invalidates a baseline or a cached point.
		invalidated := g.complete
		g.complete = false
		g.repairHeight = gap
		for id, p := range g.points {
			if !p.entry.Ended() && p.through < gap {
				delete(g.points, id)
				invalidated = true
			}
		}
		if invalidated {
			g.revision++
		}
	}
	g.apply(row)
	// A late query cannot benefit from changes already folded before it arrived.
	if !row.Ended() && through < c.feed.first-1 {
		return
	}
	if g.points == nil {
		g.points = make(map[uint64]warmKeyPoint)
	}
	g.points[row.ID] = warmKeyPoint{entry: row, through: through}
}

func (c *WarmKeyLogCopy) missingChangeLocked(g *granterLog, row WarmKeyEntry) int64 {
	for _, h := range [...]int64{row.RevokedAtHeight, row.GrantedAtHeight} {
		if h <= g.repairHeight || (g.complete && h <= g.confirmedHeight) {
			continue
		}
		seen := func(e WarmKeyEntry) bool {
			if h == row.RevokedAtHeight {
				return e.RevokedAtHeight == h
			}
			return e.GrantedAtHeight == h
		}
		if g.complete && h <= g.coveredHeight {
			if !seen(g.confirmed[row.ID]) {
				return h
			}
			continue
		}
		// Once the journal has folded a block, only a grant in the full
		// baseline above can prove the event was present. A newly discovered
		// grant may still invalidate older points advanced by that block.
		beforeStream := h < c.feed.first && (c.feed.foldedFrom == 0 || h < c.feed.foldedFrom)
		if beforeStream || h > c.feed.last || (!c.coverageLocked(g, h) && len(g.points) == 0) {
			continue
		}
		found := false
		for _, change := range c.feed.changes[h] {
			if change.Granter == row.Granter && change.ID == row.ID && seen(change) {
				found = true
				break
			}
		}
		if !found {
			return h
		}
	}
	return 0
}

func (c *WarmKeyLogCopy) readPointLocked(granter string, id uint64, height int64) (WarmKeyEntry, bool, bool) {
	g := c.granters[granter]
	if g == nil {
		return WarmKeyEntry{}, false, false
	}
	var entry WarmKeyEntry
	var through int64
	var found bool
	// A full load discards the points it supersedes. A remaining point
	// can be newer than a full query which completed after it.
	if point, ok := g.points[id]; ok && (point.entry.Ended() || c.feed.covers(c.feed.pointThrough(point), height)) {
		entry, found, through = point.entry, true, c.feed.pointThrough(point)
		if entry.Ended() {
			through = height
		}
	} else if c.coverageLocked(g, height) {
		entry, found = g.confirmed[id]
		through = g.coveredHeight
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
		// A closed feed block can still be missing a grant event.
		return WarmKeyEntry{}, false, height <= g.confirmedHeight
	}
	if !entry.matchesGrant(granter, id) {
		return WarmKeyEntry{}, false, false
	}
	entry, found = entry.atHeight(height)
	return entry, found, true
}
