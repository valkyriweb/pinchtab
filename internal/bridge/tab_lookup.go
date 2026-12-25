package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/chromedp/cdproto/target"
)

const listTargetsTimeout = 5 * time.Second

func (tm *TabManager) markAccessed(tabID string) {
	tm.mu.Lock()
	tm.accessed[tabID] = true
	if entry, ok := tm.tabs[tabID]; ok {
		entry.LastUsed = time.Now()
	}
	tm.currentTab = tabID
	tm.mu.Unlock()
}

// selectCurrentTrackedTab returns the current tab ID, falling back to the most
// recently used tab if the explicit pointer is stale or unset.
func (tm *TabManager) selectCurrentTrackedTab() string {
	if tm.currentTab != "" {
		if _, ok := tm.tabs[tm.currentTab]; ok {
			return tm.currentTab
		}
	}

	var best string
	var bestTime time.Time
	for id, entry := range tm.tabs {
		if entry.LastUsed.After(bestTime) {
			best = id
			bestTime = entry.LastUsed
		}
	}
	if best == "" {
		for id, entry := range tm.tabs {
			if entry.CreatedAt.After(bestTime) {
				best = id
				bestTime = entry.CreatedAt
			}
		}
	}
	return best
}

// CurrentTabID returns the tracked tab an unnamed request would use, or "" when
// no tab is tracked. It does not contact the browser.
func (tm *TabManager) CurrentTabID() string {
	if tm == nil {
		return ""
	}
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.selectCurrentTrackedTab()
}

// AccessedTabIDs returns the set of tab IDs that were accessed this session.
func (tm *TabManager) AccessedTabIDs() map[string]bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	out := make(map[string]bool, len(tm.accessed))
	for k := range tm.accessed {
		out[k] = true
	}
	return out
}

// TabContext is TabContextWithin for callers without a deadline of their own.
func (tm *TabManager) TabContext(tabID string) (context.Context, string, error) {
	return tm.TabContextWithin(context.Background(), tabID)
}

// TabContextWithin returns the context of a tab, or of the current tab when tabID
// is empty, and starts tracking the tab if needed. ctx limits only the wait; the
// returned context does not depend on it.
func (tm *TabManager) TabContextWithin(ctx context.Context, tabID string) (context.Context, string, error) {
	if tm == nil {
		return nil, "", fmt.Errorf("tab manager not initialized")
	}
	listTargets := func() ([]*target.Info, error) {
		listCtx, cancel := context.WithTimeout(ctx, listTargetsTimeout)
		defer cancel()
		return tm.ListTargetsWithContext(listCtx)
	}
	if tabID == "" {
		tabID = tm.CurrentTabID()
		if tabID == "" {
			targets, err := listTargets()
			if err != nil {
				return nil, "", fmt.Errorf("list targets: %w", err)
			}
			if len(targets) == 0 {
				return nil, "", fmt.Errorf("no tabs open")
			}
			rawID := string(targets[0].TargetID)
			tabID = tm.idMgr.TabIDFromCDPTarget(rawID)
		}
	}

	tm.mu.RLock()
	entry, ok := tm.tabs[tabID]
	tm.mu.RUnlock()

	if !ok {
		targets, err := listTargets()
		if ctx.Err() != nil {
			return nil, "", fmt.Errorf("tab %s: %w", tabID, ctx.Err())
		}
		if err == nil {
			for _, t := range targets {
				if tm.idMgr.TabIDFromCDPTarget(string(t.TargetID)) != tabID {
					continue
				}
				if _, err := tm.adoptExistingTarget(ctx, t.TargetID, false); err != nil {
					slog.Warn("adopt target failed", "tabId", tabID, "err", err)
					return nil, "", err
				}
				tm.mu.RLock()
				entry = tm.tabs[tabID]
				tm.mu.RUnlock()
				ok = entry != nil
				break
			}
		}
	}

	if !ok {
		return nil, "", fmt.Errorf("tab %s not found", tabID)
	}

	if entry.Ctx == nil {
		return nil, "", fmt.Errorf("tab %s has no active context", tabID)
	}

	tm.markAccessed(tabID)

	return entry.Ctx, tabID, nil
}

// ResolveTabByIndex resolves a 1-based tab index to a tab ID.
func (tm *TabManager) ResolveTabByIndex(index int) (string, string, string, error) {
	targets, err := tm.ListTargets()
	if err != nil {
		return "", "", "", err
	}
	if index < 1 || index > len(targets) {
		return "", "", "", fmt.Errorf("tab index %d out of range (1-%d)", index, len(targets))
	}
	t := targets[index-1]
	tabID := tm.idMgr.TabIDFromCDPTarget(string(t.TargetID))
	return tabID, t.URL, t.Title, nil
}

func (tm *TabManager) ListTargets() ([]*target.Info, error) {
	ctx, cancel := context.WithTimeout(context.Background(), listTargetsTimeout)
	defer cancel()
	return tm.ListTargetsWithContext(ctx)
}

// ListTargetsWithContext is like ListTargets but uses a custom context for timeout control.
func (tm *TabManager) ListTargetsWithContext(ctx context.Context) ([]*target.Info, error) {
	if tm == nil {
		return nil, fmt.Errorf("tab manager not initialized")
	}
	if tm.browserCtx == nil {
		return nil, fmt.Errorf("no browser connection")
	}

	execCtx, err := browserExecutorContext(tm.browserCtx)
	if err != nil {
		return nil, fmt.Errorf("browser executor: %w", err)
	}

	mergedCtx, cancel := context.WithCancel(execCtx)
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()

	asked := time.Now()
	targets, err := target.GetTargets().Do(mergedCtx)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err() // says whether the caller timed out or left
		}
		return nil, fmt.Errorf("get targets: %w", err)
	}
	tm.stopAdoptionsOfClosedTabs(targets, asked)

	pages := make([]*target.Info, 0, len(targets))
	for _, t := range targets {
		if t.Type == TargetTypePage {
			pages = append(pages, t)
		}
	}
	return pages, nil
}
