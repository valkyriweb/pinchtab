package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/pinchtab/pinchtab/internal/ids"
)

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

// tabAdoptWait is how long a caller waits for an untracked tab to be attached and
// set up. The attempt itself has no time limit.
var tabAdoptWait = 2 * time.Second

// tabAdoption is one attempt to attach to an open tab that is not tracked yet.
// It stays in TabManager.adoptions until the tab is tracked or gone, also after it
// has failed, so an entry marks a tab that over-limit cleanup must not close.
type tabAdoption struct {
	cdpID   string
	started time.Time
	stop    context.CancelFunc // ends the attempt and leaves the tab open
	done    chan struct{}
	err     error // set before done is closed
}

func (a *tabAdoption) ended() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

// wait returns the outcome of the attempt, or ErrTabNotResponding once the tab
// has used up tabAdoptWait or ctx has ended.
func (a *tabAdoption) wait(ctx context.Context) error {
	ctx, cancel := context.WithDeadline(ctx, a.started.Add(tabAdoptWait))
	defer cancel()
	select {
	case <-a.done:
	case <-ctx.Done():
		select {
		case <-a.done:
		default:
			return ErrTabNotResponding
		}
	}
	return a.err
}

// adoptExistingTarget starts tracking an open tab and returns its tab ID. Callers
// for the same tab share one attempt. A tab that answers after its callers have
// given up becomes tracked without a second attach.
func (tm *TabManager) adoptExistingTarget(ctx context.Context, targetID target.ID, enforceLimit bool) (string, error) {
	if tm == nil {
		return "", fmt.Errorf("tab manager not initialized")
	}
	if tm.browserCtx == nil {
		return "", fmt.Errorf("no browser context available")
	}
	if targetID == "" {
		return "", fmt.Errorf("target id required")
	}
	if tm.idMgr == nil {
		tm.idMgr = ids.NewManager()
	}
	tabID := tm.idMgr.TabIDFromCDPTarget(string(targetID))

	adoption, err := tm.joinOrStartAdoption(tabID, targetID, enforceLimit)
	if err != nil {
		return "", err
	}
	if adoption != nil {
		if err := adoption.wait(ctx); err != nil {
			return "", fmt.Errorf("adopt tab %s: %w", tabID, err)
		}
	}
	return tabID, nil
}

// joinOrStartAdoption returns the attempt to wait for, or nil if the tab is
// already tracked.
func (tm *TabManager) joinOrStartAdoption(tabID string, targetID target.ID, enforceLimit bool) (*tabAdoption, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	if entry, tracked := tm.tabs[tabID]; tracked {
		if entry == nil || entry.Ctx == nil {
			return nil, fmt.Errorf("tab %s has no active context", tabID)
		}
		tm.accessed[tabID] = true
		entry.LastUsed = time.Now()
		return nil, nil
	}
	if last := tm.adoptions[tabID]; last != nil && !last.ended() {
		return last, nil
	}
	if enforceLimit && tm.config != nil && tm.config.MaxTabs > 0 &&
		tm.config.TabEvictionPolicy == "reject" && len(tm.tabs) >= tm.config.MaxTabs {
		return nil, &TabLimitError{Current: len(tm.tabs), Max: tm.config.MaxTabs}
	}
	if _, err := browserExecutorContext(tm.browserCtx); err != nil {
		return nil, err
	}

	// chromedp closes a tab when its context ends, so this context must not end
	// with browserCtx until the attempt is over. runCtx ends the attempt alone.
	tabCtx, closeTab := chromedp.NewContext(context.WithoutCancel(tm.browserCtx), chromedp.WithTargetID(targetID))
	runCtx, stop := context.WithCancel(tabCtx)
	adoption := &tabAdoption{cdpID: string(targetID), started: time.Now(), stop: stop, done: make(chan struct{})}
	if tm.adoptions == nil {
		tm.adoptions = make(map[string]*tabAdoption)
	}
	tm.adoptions[tabID] = adoption
	go func() {
		adoption.err = tm.runAdoption(adoption, tabID, tabCtx, runCtx, closeTab)
		close(adoption.done)
		if adoption.err == nil && enforceLimit {
			tm.evictAfterAdoption()
		}
	}()
	return adoption, nil
}

func (tm *TabManager) runAdoption(adoption *tabAdoption, tabID string, tabCtx, runCtx context.Context, closeTab context.CancelFunc) error {
	unlink := context.AfterFunc(tm.browserCtx, adoption.stop)
	// The first Run attaches, and its context also carries the tab's event loop.
	err := chromedp.Run(runCtx)
	consoleEnabled := false
	if err == nil {
		consoleEnabled, err = tm.setupManagedTarget(runCtx, tabID, adoption.cdpID)
	}
	if err == nil {
		err = runCtx.Err() // most setup steps only log their errors
	}
	unlink()

	// letGo detaches from the tab. Without a target ID chromedp skips the close.
	letGo := func() {
		if c := chromedp.FromContext(tabCtx); c.Target != nil {
			c.Target.TargetID = ""
		}
		closeTab()
	}
	if err != nil {
		letGo()
	}

	tm.mu.Lock()
	if err != nil {
		if tm.browserCtx.Err() != nil {
			delete(tm.adoptions, tabID) // ended by the shutdown, not by the tab
		}
		tm.mu.Unlock()
		return err
	}
	delete(tm.adoptions, tabID)
	if _, tracked := tm.tabs[tabID]; tracked {
		tm.mu.Unlock()
		letGo()
		return nil
	}
	unlink = context.AfterFunc(tm.browserCtx, closeTab)
	now := time.Now()
	tm.tabs[tabID] = &TabEntry{
		Ctx:                   tabCtx,
		Cancel:                func() { unlink(); closeTab() },
		CDPID:                 adoption.cdpID,
		CreatedAt:             now,
		LastUsed:              now,
		ConsoleCaptureEnabled: consoleEnabled,
	}
	tm.accessed[tabID] = true
	if _, hasValid := tm.tabs[tm.currentTab]; !hasValid {
		tm.currentTab = tabID
	}
	tm.mu.Unlock()

	tm.startTabPolicyWatcher(tabID, tabCtx)
	return nil
}

// evictAfterAdoption closes one tab if the adopted one went over the tab limit.
// It runs once the adopted tab has answered, so a stuck tab evicts nothing.
func (tm *TabManager) evictAfterAdoption() {
	if tm.config == nil || tm.config.MaxTabs <= 0 {
		return
	}
	tm.mu.RLock()
	managedCount := len(tm.tabs)
	tm.mu.RUnlock()
	if managedCount <= tm.config.MaxTabs {
		return
	}
	var err error
	switch tm.config.TabEvictionPolicy {
	case "reject":
	case "close_oldest":
		err = tm.closeOldestTab()
	default:
		err = tm.closeLRUTab()
	}
	if err != nil {
		slog.Warn("eviction after adopting a tab failed", "err", err)
	}
}

// stuckTabIDs returns the open tabs that over-limit cleanup skips because their
// attach failed or is still running.
func (tm *TabManager) stuckTabIDs() []string {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	var stuck []string
	for tabID := range tm.adoptions {
		if tm.tabs[tabID] == nil {
			stuck = append(stuck, tabID)
		}
	}
	slices.Sort(stuck)
	return stuck
}

// dropAdoptionsOfClosedTabs ends and forgets attempts whose tab was missing from
// a target list requested at asked. Nothing else ends an attempt on a stuck tab.
func (tm *TabManager) dropAdoptionsOfClosedTabs(open []*target.Info, asked time.Time) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	for tabID, adoption := range tm.adoptions {
		isOpen := slices.ContainsFunc(open, func(t *target.Info) bool {
			return string(t.TargetID) == adoption.cdpID
		})
		if !isOpen && adoption.started.Before(asked) {
			adoption.stop()
			delete(tm.adoptions, tabID)
		}
	}
}
