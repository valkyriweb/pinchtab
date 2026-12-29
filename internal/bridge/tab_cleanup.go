package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// makeRoom evicts tabs until one more fits under the limit, or fails if the policy
// is "reject". Callers that arrive together can pick the same tab, and tabs that
// are still opening count but cannot go, so a burst may end above the limit. The
// next call then evicts the surplus as well: one eviction per new tab would never
// bring the number back down.
func (tm *TabManager) makeRoom() error {
	_, count := tm.evictionCandidate()
	// Never more than the surplus found here, or callers that keep filling the
	// room again could hold this one up for good.
	for range count + 1 - tm.config.MaxTabs {
		victim, count := tm.evictionCandidate()
		if count < tm.config.MaxTabs {
			return nil
		}
		if tm.config.TabEvictionPolicy == "reject" {
			return &TabLimitError{Current: count, Max: tm.config.MaxTabs}
		}
		if victim == "" {
			return nil
		}
		slog.Info("evicting tab", "id", victim, "policy", tm.config.TabEvictionPolicy, "count", count, "maxTabs", tm.config.MaxTabs)
		err := tm.CloseTab(victim)
		if errors.Is(err, errLastTab) {
			return nil // it can go once the new tab is open
		}
		// An error for a tab that is gone means another caller closed it first.
		if err != nil && tm.isTracked(victim) {
			return fmt.Errorf("eviction failed: %w", err)
		}
	}
	return nil
}

// evictionCandidate returns the tab the policy gives up first, and how many tabs
// count towards the limit.
func (tm *TabManager) evictionCandidate() (victim string, count int) {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	var oldest time.Time
	for id, entry := range tm.tabs {
		t := entry.LastUsed
		if t.IsZero() || tm.config.TabEvictionPolicy == "close_oldest" {
			t = entry.CreatedAt
		}
		if victim == "" || t.Before(oldest) {
			victim, oldest = id, t
		}
	}
	return victim, len(tm.tabs) + len(tm.opening) + tm.requested
}

func (tm *TabManager) isTracked(tabID string) bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	_, ok := tm.tabs[tabID]
	return ok
}

func (tm *TabManager) CleanStaleTabs(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		targets, err := tm.ListTargets()
		if err != nil {
			continue
		}

		alive := make(map[string]bool, len(targets))
		for _, t := range targets {
			alive[string(t.TargetID)] = true
		}

		type staleTab struct {
			tabID string
			cdpID string
		}
		var staleTabs []staleTab
		tm.mu.RLock()
		for id, entry := range tm.tabs {
			if !alive[id] {
				cdpID := entry.CDPID
				if cdpID == "" {
					cdpID = id
				}
				staleTabs = append(staleTabs, staleTab{tabID: id, cdpID: cdpID})
			}
		}
		tm.mu.RUnlock()

		for _, stale := range staleTabs {
			tm.purgeTrackedTabState(stale.tabID, stale.cdpID)
			slog.Info("cleaned stale tab", "id", stale.tabID)
		}
	}
}

func (tm *TabManager) purgeTrackedTabState(tabID, cdpTargetID string) bool {
	resolvedTabID, resolvedCDPID, cancel, ok := tm.lookupTrackedTabForCleanup(tabID, cdpTargetID)
	if !ok {
		return false
	}
	if cancel != nil {
		cancel()
	}

	tm.mu.Lock()
	if entry, ok := tm.tabs[resolvedTabID]; ok && entry.autoCloseTimer != nil {
		entry.autoCloseTimer.Stop()
		entry.autoCloseTimer = nil
		entry.autoCloseGen++
	}
	delete(tm.tabs, resolvedTabID)
	delete(tm.snapshots, resolvedTabID)
	delete(tm.frameScope, resolvedTabID)
	delete(tm.accessed, resolvedTabID)
	if tm.currentTab == resolvedTabID {
		tm.currentTab = ""
	}
	tm.mu.Unlock()

	if tm.dialogMgr != nil {
		tm.dialogMgr.ClearPending(resolvedTabID)
	}
	if tm.executor != nil {
		tm.executor.RemoveTab(resolvedTabID)
	}
	if tm.logStore != nil {
		tm.logStore.RemoveTab(resolvedCDPID)
	}
	if tm.routeMgr != nil {
		tm.routeMgr.RemoveTab(resolvedTabID)
	}
	// Snapshot under the lock, then invoke unlocked: a hook must be free to call
	// back into the TabManager without deadlocking on tm.mu.
	tm.mu.RLock()
	hooks := tm.onTabRemovedHooks
	tm.mu.RUnlock()
	for _, hook := range hooks {
		hook(resolvedTabID)
	}
	// Notify listeners (e.g. session persistence) that a tab disappeared,
	// regardless of whether the trigger was a deliberate CloseTab, an eviction,
	// the auto-close lifecycle timer, or Chrome reporting the target gone
	// (CleanStaleTabs / user closing the tab in headed Chrome directly).
	if tm.onAfterClose != nil {
		tm.onAfterClose()
	}
	return true
}

func (tm *TabManager) lookupTrackedTabForCleanup(tabID, cdpTargetID string) (string, string, context.CancelFunc, bool) {
	tm.mu.RLock()
	defer tm.mu.RUnlock()

	if tabID != "" {
		if entry, ok := tm.tabs[tabID]; ok {
			resolvedCDPID := cdpTargetID
			if resolvedCDPID == "" {
				resolvedCDPID = entry.CDPID
			}
			if resolvedCDPID == "" {
				resolvedCDPID = tabID
			}
			return tabID, resolvedCDPID, entry.Cancel, true
		}
	}

	if cdpTargetID == "" {
		return "", "", nil, false
	}

	for id, entry := range tm.tabs {
		resolvedCDPID := entry.CDPID
		if resolvedCDPID == "" {
			resolvedCDPID = id
		}
		if id == cdpTargetID || resolvedCDPID == cdpTargetID {
			return id, resolvedCDPID, entry.Cancel, true
		}
	}
	return "", "", nil, false
}

func (tm *TabManager) purgeTrackedTabStateByTargetID(cdpTargetID string) bool {
	return tm.purgeTrackedTabState("", cdpTargetID)
}
