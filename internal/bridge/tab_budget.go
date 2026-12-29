package bridge

import (
	"context"
	"log/slog"
	"time"

	cdp "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

// trackedCDPIDs are the pages a reap has to leave alone: the tabs callers hold,
// the ones still opening, and the browser context's own page.
func (tm *TabManager) trackedCDPIDs() map[string]bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	out := make(map[string]bool, len(tm.tabs))
	for _, entry := range tm.tabs {
		if entry != nil && entry.CDPID != "" {
			out[entry.CDPID] = true
		}
	}
	for id := range tm.opening {
		out[string(id)] = true
	}
	if own := tm.contextPageID(); own != "" {
		out[string(own)] = true
	}
	return out
}

// contextPageID is the page the browser context is attached to, the blank tab
// Chrome starts with. Cookie, cache and crash handling run through it.
func (tm *TabManager) contextPageID() target.ID {
	if tm.browserCtx == nil {
		return ""
	}
	c := chromedp.FromContext(tm.browserCtx)
	if c == nil || c.Target == nil {
		return ""
	}
	return c.Target.TargetID
}

// openTarget asks Chrome for a page and keeps a concurrent reap off it until
// doneOpening.
func (tm *TabManager) openTarget(ctx context.Context, params *target.CreateTargetParams) (id target.ID, err error) {
	tm.mu.Lock()
	tm.requested++
	tm.mu.Unlock()

	defer func() {
		tm.mu.Lock()
		defer tm.mu.Unlock()
		tm.requested--
		if id == "" {
			return
		}
		if tm.opening == nil {
			tm.opening = make(map[target.ID]struct{})
		}
		tm.opening[id] = struct{}{}
	}()
	return params.Do(ctx)
}

func (tm *TabManager) doneOpening(id target.ID) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	delete(tm.opening, id)
}

func selectOrphanTargets(tracked map[string]bool, pages []*target.Info, limit int) []target.ID {
	orphans := make([]target.ID, 0)
	for i := len(pages) - 1; i >= 0; i-- {
		t := pages[i]
		if t == nil || t.Type != TargetTypePage {
			continue
		}
		if tracked[string(t.TargetID)] {
			continue
		}
		orphans = append(orphans, t.TargetID)
		if limit > 0 && len(orphans) >= limit {
			break
		}
	}
	return orphans
}

func (tm *TabManager) closeTarget(id target.ID) bool {
	closeCtx, cancel := context.WithTimeout(tm.browserCtx, 5*time.Second)
	defer cancel()
	c := chromedp.FromContext(closeCtx)
	if c == nil || c.Browser == nil {
		return false
	}
	if err := target.CloseTarget(id).Do(cdp.WithExecutor(closeCtx, c.Browser)); err != nil {
		slog.Debug("tab budget: orphan close failed", "targetId", id, "err", err)
		return false
	}
	return true
}

// reapOrphanTargets closes untracked page targets, oldest first, until one more
// tab fits under the cap. Orphans pile up whenever the bridge restarts, a tab
// context dies or Chromium restores a session: that is how a `maxTabs: 8`
// instance once held 158 live page targets.
func (tm *TabManager) reapOrphanTargets() {
	pages, err := tm.ListTargets()
	if err != nil {
		slog.Warn("tab budget: cannot list chrome targets", "err", err)
		return
	}
	tm.mu.RLock()
	requested := tm.requested
	tm.mu.RUnlock()
	if requested > 0 {
		// One of these pages may be a tab whose id createTab does not know yet.
		// Strays can wait for the next tab.
		return
	}
	own := tm.contextPageID()
	excess := 1 - tm.config.MaxTabs
	for _, page := range pages {
		if page.TargetID != own {
			excess++
		}
	}
	if excess <= 0 {
		return
	}
	closed := 0
	for _, id := range selectOrphanTargets(tm.trackedCDPIDs(), pages, excess) {
		if tm.closeTarget(id) {
			closed++
		}
	}
	if closed > 0 {
		slog.Info("tab budget: closed untracked chrome targets", "count", closed, "maxTabs", tm.config.MaxTabs)
	}
}

func (tm *TabManager) reconcileTabBudget() {
	if tm == nil || tm.config == nil || tm.config.MaxTabs <= 0 || tm.browserCtx == nil {
		return
	}

	pages, err := tm.ListTargets()
	if err != nil {
		slog.Debug("tab budget: launch reconcile skipped", "err", err)
		return
	}
	if len(pages) <= tm.config.MaxTabs {
		return
	}

	orphans := selectOrphanTargets(tm.trackedCDPIDs(), pages, len(pages)-tm.config.MaxTabs)
	closed := 0
	for _, id := range orphans {
		if !tm.closeTarget(id) {
			continue
		}
		closed++
	}
	if closed == 0 {
		return
	}

	deadline := time.Now().Add(5 * time.Second)
	live := len(pages)
	for {
		remaining, err := tm.ListTargets()
		if err != nil {
			break
		}
		live = len(remaining)
		if live <= tm.config.MaxTabs || time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	slog.Info("tab budget: reaped untracked targets on browser launch",
		"closed", closed, "live", live, "maxTabs", tm.config.MaxTabs)
}
