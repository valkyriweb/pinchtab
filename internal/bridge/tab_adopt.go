package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/pinchtab/pinchtab/internal/ids"
)

// tabAdoptTimeout bounds attaching to a tab that Chrome already has open. A tab
// whose renderer does not answer never completes the attach, and tab listing
// waits on it. A variable so tests can shorten it.
var tabAdoptTimeout = 10 * time.Second

func (tm *TabManager) browserGuardsActive() bool {
	if tm == nil {
		return false
	}
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.guardActive
}

func (tm *TabManager) tabBlockPatterns() []string {
	if tm == nil || tm.config == nil {
		return nil
	}
	var blockPatterns []string
	if tm.config.BlockAds {
		blockPatterns = CombineBlockPatterns(blockPatterns, AdBlockPatterns)
	}
	if tm.config.BlockMedia {
		blockPatterns = CombineBlockPatterns(blockPatterns, MediaBlockPatterns)
	} else if tm.config.BlockImages {
		blockPatterns = CombineBlockPatterns(blockPatterns, ImageBlockPatterns)
	}
	return blockPatterns
}

func (tm *TabManager) setupManagedTarget(ctx context.Context, tabID, rawCDPID string) (bool, error) {
	if tm.onTabSetup != nil {
		var err error
		if chromedp.FromContext(ctx) == nil {
			// Preserve the direct-executor seam used by focused unit tests.
			err = tm.onTabSetup(ctx, tabID)
		} else {
			err = chromedp.Run(ctx, chromedp.ActionFunc(func(execCtx context.Context) error {
				return tm.onTabSetup(execCtx, tabID)
			}))
		}
		if err != nil {
			return false, err
		}
	}
	if blockPatterns := tm.tabBlockPatterns(); len(blockPatterns) > 0 {
		if err := SetResourceBlocking(ctx, blockPatterns); err != nil {
			slog.Warn("resource blocking setup failed", "tabId", tabID, "err", err)
		}
	}
	if tm.netMonitor != nil {
		if err := tm.netMonitor.StartCapture(ctx, tabID); err != nil {
			slog.Warn("eager network capture failed", "tab", tabID, "err", err)
		}
	}
	if tm.dialogMgr != nil {
		autoAccept := tm.config != nil && tm.config.DialogAutoAccept
		ListenDialogEvents(ctx, tabID, tm.dialogMgr, autoAccept)
		if err := EnableDialogEvents(ctx); err != nil {
			slog.Warn("enable dialog events failed", "tabId", tabID, "err", err)
		}
	}
	consoleEnabled := tm.shouldEagerlyCaptureConsole()
	if consoleEnabled {
		tm.setupConsoleCapture(ctx, rawCDPID)
	}
	return consoleEnabled, nil
}

func (tm *TabManager) enforceAdoptTabLimit() error {
	if tm == nil || tm.config == nil || tm.config.MaxTabs <= 0 {
		return nil
	}
	tm.mu.RLock()
	managedCount := len(tm.tabs)
	tm.mu.RUnlock()
	if managedCount < tm.config.MaxTabs {
		return nil
	}
	switch tm.config.TabEvictionPolicy {
	case "close_oldest":
		if err := tm.closeOldestTab(); err != nil {
			return fmt.Errorf("eviction failed: %w", err)
		}
	case "reject":
		return &TabLimitError{Current: managedCount, Max: tm.config.MaxTabs}
	default:
		if err := tm.closeLRUTab(); err != nil {
			return fmt.Errorf("eviction failed: %w", err)
		}
	}
	return nil
}

// releaseUnresponsiveTarget lets go of a tab that did not finish attaching,
// without closing it. Cancelling a chromedp tab context closes the tab, and this
// one may belong to the user or be waiting on a dialog.
func (tm *TabManager) releaseUnresponsiveTarget(ctx context.Context, cancel context.CancelFunc) {
	c := chromedp.FromContext(ctx)
	if c == nil || c.Target == nil {
		cancel()
		return
	}
	sessionID := c.Target.SessionID
	c.Target = nil
	cancel()

	execCtx, err := browserExecutorContext(tm.browserCtx)
	if err != nil {
		return
	}
	detachCtx, detachCancel := context.WithTimeout(execCtx, time.Second)
	defer detachCancel()
	if err := target.DetachFromTarget().WithSessionID(sessionID).Do(detachCtx); err != nil {
		slog.Debug("detach unresponsive tab failed", "err", err)
	}
}

func (tm *TabManager) adoptExistingTarget(targetID target.ID, enforceLimit bool) (string, error) {
	if tm == nil {
		return "", fmt.Errorf("tab manager not initialized")
	}
	if tm.browserCtx == nil {
		return "", fmt.Errorf("no browser context available")
	}
	rawCDPID := string(targetID)
	if rawCDPID == "" {
		return "", fmt.Errorf("target id required")
	}
	if tm.idMgr == nil {
		tm.idMgr = ids.NewManager()
	}
	tabID := tm.idMgr.TabIDFromCDPTarget(rawCDPID)

	tm.mu.RLock()
	entry, tracked := tm.tabs[tabID]
	tm.mu.RUnlock()
	if tracked {
		if entry == nil || entry.Ctx == nil {
			return "", fmt.Errorf("tab %s has no active context", tabID)
		}
		tm.mu.Lock()
		tm.accessed[tabID] = true
		if entry != nil {
			entry.LastUsed = time.Now()
		}
		tm.mu.Unlock()
		return tabID, nil
	}

	if enforceLimit {
		if err := tm.enforceAdoptTabLimit(); err != nil {
			return "", err
		}
	}

	ctx, cancel := chromedp.NewContext(tm.browserCtx, chromedp.WithTargetID(targetID))
	// chromedp runs the tab's event loop on the context of the first call, so a
	// deadline there would later end a healthy tab. The timer cancels only while
	// the attach is still running.
	attachCtx, cancelAttach := context.WithCancel(ctx)
	limit := tabAdoptTimeout
	timer := time.AfterFunc(limit, cancelAttach)
	consoleEnabled, err := tm.setupManagedTarget(attachCtx, tabID, rawCDPID)
	if !timer.Stop() {
		tm.releaseUnresponsiveTarget(ctx, cancel)
		return "", fmt.Errorf("attach tab %s: the tab did not respond within %s", tabID, limit)
	}
	if err != nil {
		cancel()
		return "", fmt.Errorf("setup tab %s: %w", tabID, err)
	}
	now := time.Now()

	tm.mu.Lock()
	tm.tabs[tabID] = &TabEntry{
		Ctx:                   ctx,
		Cancel:                cancel,
		CDPID:                 rawCDPID,
		CreatedAt:             now,
		LastUsed:              now,
		ConsoleCaptureEnabled: consoleEnabled,
	}
	tm.accessed[tabID] = true
	if _, hasValid := tm.tabs[tm.currentTab]; !hasValid {
		tm.currentTab = tabID
	}
	tm.mu.Unlock()

	tm.startTabPolicyWatcher(tabID, ctx)
	return tabID, nil
}
