package inbox

import "sync"

// renderCacheKey uniquely identifies a cached right-pane preview render pass.
type renderCacheKey struct {
	issueNum     int
	inspectorTab int
	paneW        int
	paneH        int
	dataRev      int
	liveTail     bool
}

// renderCacheEntry holds wrapped visual lines and layout metadata produced by
// one previewContent + wrapCells pass.
type renderCacheEntry struct {
	titleLines []string
	bodyVisual []string
	overflows  bool
	maxOffset  int
	more       bool
}

// renderCacheStats exposes hit/miss/build counts for tests and diagnostics.
type renderCacheStats struct {
	hits              int
	misses            int
	previewBuildCount int
	wrapCallCount     int
}

// renderCache memoizes expensive previewContent + wrapCells computation across
// repeated calls inside a single View() frame and across unchanged frames.
// It is stored as a pointer on Model so value-receiver View() can reuse entries
// safely, protected by a mutex for concurrent -race safety.
type renderCache struct {
	mu       sync.Mutex
	hasEntry bool
	key      renderCacheKey
	entry    renderCacheEntry
	counters renderCacheStats
}

func newRenderCache() *renderCache {
	return &renderCache{}
}

func (c *renderCache) lookup(k renderCacheKey) (renderCacheEntry, bool) {
	if c == nil {
		return renderCacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasEntry && c.key == k {
		c.counters.hits++
		return c.entry, true
	}
	c.counters.misses++
	return renderCacheEntry{}, false
}

func (c *renderCache) store(k renderCacheKey, e renderCacheEntry, wrapCalls int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hasEntry = true
	c.key = k
	c.entry = e
	c.counters.previewBuildCount++
	c.counters.wrapCallCount += wrapCalls
}

func (c *renderCache) stats() renderCacheStats {
	if c == nil {
		return renderCacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counters
}

func (c *renderCache) resetStats() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counters = renderCacheStats{}
}

func (m *Model) bumpDataRev() {
	m.dataRev++
}

func (m Model) isLiveTailActive() bool {
	row, ok := m.current()
	if !ok || row.Item == nil {
		return false
	}
	isLiveLog := m.inspectorTab == inspectorTabLog && (m.detailAgentLog != "" || row.Item.LogPath != "" || row.Item.Kind == KindRunning)
	return isLiveLog && m.logFollow && m.previewOffset == 0 && m.detailAgentLog != ""
}

func (m Model) previewCacheEntry(w, h int, liveTail bool) renderCacheEntry {
	if w <= 0 || h <= 0 || m.detail.Number == 0 {
		return renderCacheEntry{}
	}
	row, ok := m.current()
	if !ok || row.Item == nil {
		return renderCacheEntry{}
	}
	key := renderCacheKey{
		issueNum:     m.detail.Number,
		inspectorTab: m.inspectorTab,
		paneW:        w,
		paneH:        h,
		dataRev:      m.dataRev,
		liveTail:     liveTail,
	}
	if entry, hit := m.renderCache.lookup(key); hit {
		return entry
	}
	entry, wrapCalls := m.buildPreviewCacheEntry(row.Item, w, h, liveTail)
	m.renderCache.store(key, entry, wrapCalls)
	return entry
}

func (m Model) buildPreviewCacheEntry(it *Item, w, h int, liveTail bool) (renderCacheEntry, int) {
	wrapW := min(w, maxReadableBodyW)
	if wrapW <= 0 {
		return renderCacheEntry{}, 0
	}
	wrapCalls := 0
	titleLines := wrapCells(Sanitize(m.detail.Title), wrapW)
	wrapCalls++
	maxTitleH := max(1, h/2)
	if len(titleLines) > maxTitleH {
		titleLines = titleLines[:maxTitleH]
	}
	bodyH := h - len(titleLines)
	if bodyH <= 0 {
		return renderCacheEntry{
			titleLines: titleLines,
			overflows:  true,
		}, wrapCalls
	}

	var allVisual []string
	var overflows bool
	var more bool
	if liveTail {
		allVisual, overflows = m.liveLogWrappedBody(it, wrapW, bodyH)
		wrapCalls += len(allVisual)
	} else {
		var content []string
		content, more = m.previewContent(maxPreviewLogicalLines)
		for _, l := range content {
			allVisual = append(allVisual, wrapCells(Sanitize(l), wrapW)...)
			wrapCalls++
		}
		overflows = more || len(allVisual) > bodyH
	}

	maxOffset := 0
	if bodyH > 1 && len(allVisual) > bodyH {
		visBudget := max(1, bodyH-1)
		maxOffset = max(0, len(allVisual)-visBudget)
	}

	return renderCacheEntry{
		titleLines: titleLines,
		bodyVisual: allVisual,
		overflows:  overflows,
		maxOffset:  maxOffset,
		more:       more,
	}, wrapCalls
}
