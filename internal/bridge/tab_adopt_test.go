package bridge

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/pinchtab/pinchtab/internal/config"
	"github.com/pinchtab/pinchtab/internal/stealth"
)

// tabAnswerLimit is what a caller may wait for one tab: the two seconds a tab
// gets to answer, plus slack for a busy machine.
const tabAnswerLimit = 4 * time.Second

func noTabSetup(context.Context, string) error { return nil }

// An adopted tab was open before PinchTab touched it and may belong to a person,
// so a failure to set it up must let go of it and leave it open.
func TestFailedSetupLeavesTabOpen(t *testing.T) {
	setupFailed := errors.New("setup failed")
	for name, tc := range map[string]struct {
		setup  TabSetupFunc
		refuse string
	}{
		"setup returns an error": {setup: func(context.Context, string) error { return setupFailed }},
		"attach is refused":      {setup: noTabSetup, refuse: "Runtime.evaluate"},
	} {
		t.Run(name, func(t *testing.T) {
			browser := newFakeBrowser(t, "open-tab")
			browser.refuse("open-tab", tc.refuse)
			tm := NewTabManager(browser.ctx, nil, nil, nil, tc.setup)

			if _, err := tabContextWithin(t, tm, "open-tab", tabAnswerLimit); err == nil {
				t.Fatal("TabContext returned a tab whose setup failed")
			}
			if n := browser.count("Target.closeTarget", "open-tab"); n != 0 {
				t.Errorf("the open tab was closed after its setup failed")
			}
			if n := browser.count("Target.detachFromTarget", "open-tab"); n != 1 {
				t.Errorf("detach commands = %d, want 1", n)
			}
			if n := len(tm.tabs); n != 0 {
				t.Errorf("tracked tabs = %d, want 0", n)
			}
		})
	}
}

func TestStuckTabDoesNotBlockHealthyTab(t *testing.T) {
	browser := newFakeBrowser(t, "stuck", "healthy")
	browser.silence("stuck", "*")
	tm := NewTabManager(browser.ctx, nil, nil, nil, noTabSetup)

	if _, err := tabContextWithin(t, tm, "", tabAnswerLimit); err == nil {
		t.Fatal("TabContext returned a tab that never answered")
	}
	if targets, err := tm.ListTargets(); err != nil || len(targets) != 2 {
		t.Fatalf("ListTargets = %d tabs, err %v; want 2 tabs", len(targets), err)
	}
	if _, err := tabContextWithin(t, tm, "healthy", time.Second); err != nil {
		t.Fatalf("healthy tab next to a stuck one: %v", err)
	}
}

func TestThreeStuckTabsStayWithinTheRequestLimit(t *testing.T) {
	stuck := []string{"stuck-1", "stuck-2", "stuck-3"}
	browser := newFakeBrowser(t, stuck...)
	tm := NewTabManager(browser.ctx, nil, nil, nil, noTabSetup)

	started := time.Now()
	for _, tabID := range stuck {
		browser.silence(tabID, "*")
		if _, err := tabContextWithin(t, tm, tabID, tabAnswerLimit); err == nil {
			t.Fatalf("TabContext(%q) returned a tab that never answered", tabID)
		}
	}
	for _, tabID := range stuck {
		if _, err := tabContextWithin(t, tm, tabID, time.Second); err == nil {
			t.Fatalf("second TabContext(%q) returned a tab that never answered", tabID)
		}
	}
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Fatalf("three stuck tabs took %s, want under 30s", elapsed)
	}
}

// Over-limit cleanup closes tabs PinchTab does not track. A stuck tab is not
// tracked either, but its state is unknown, so it has to be spared.
func TestOverLimitCleanupSparesStuckTab(t *testing.T) {
	browser := newFakeBrowser(t, "stray", "stuck")
	browser.silence("stuck", "*")
	tm := NewTabManager(browser.ctx, &config.RuntimeConfig{MaxTabs: 2}, nil, nil, noTabSetup)

	go func() { _, _, _ = tm.TabContext("stuck") }()
	waitUntil(t, "the stuck tab is being attached", func() bool {
		return browser.count("Target.attachToTarget", "stuck") == 1
	})
	if _, _, _, err := tm.CreateTab(""); err != nil {
		t.Fatalf("CreateTab: %v", err)
	}
	if browser.count("Target.closeTarget", "stuck") != 0 {
		t.Error("cleanup closed the stuck tab")
	}
	if browser.count("Target.closeTarget", "stray") != 1 {
		t.Error("cleanup did not close the other untracked tab")
	}
}

// A failed attach says nothing about who the tab belongs to, so cleanup has to
// spare it until it attaches or goes away.
func TestOverLimitCleanupSparesTabThatFailedToAttach(t *testing.T) {
	browser := newFakeBrowser(t, "stray", "failed")
	browser.refuse("failed", "Runtime.evaluate")
	tm := NewTabManager(browser.ctx, &config.RuntimeConfig{MaxTabs: 2}, nil, nil, noTabSetup)

	if _, err := tabContextWithin(t, tm, "failed", tabAnswerLimit); err == nil {
		t.Fatal("TabContext returned a tab that refused the attach")
	}
	if _, _, _, err := tm.CreateTab(""); err != nil {
		t.Fatalf("CreateTab: %v", err)
	}
	if browser.count("Target.closeTarget", "failed") != 0 {
		t.Error("cleanup closed the tab that failed to attach")
	}
	if browser.count("Target.closeTarget", "stray") != 1 {
		t.Error("cleanup did not close the other untracked tab")
	}
}

func TestFailedAttachIsForgotten(t *testing.T) {
	for name, resolve := range map[string]func(*testing.T, *fakeBrowser, *TabManager){
		"when the tab attaches": func(t *testing.T, browser *fakeBrowser, tm *TabManager) {
			browser.refuse("failed", "")
			if _, err := tabContextWithin(t, tm, "failed", tabAnswerLimit); err != nil {
				t.Fatalf("TabContext after the tab recovered: %v", err)
			}
		},
		"when the tab goes away": func(t *testing.T, browser *fakeBrowser, tm *TabManager) {
			browser.remove("failed")
			if _, err := tm.ListTargets(); err != nil {
				t.Fatalf("ListTargets: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			browser := newFakeBrowser(t, "failed", "other")
			browser.refuse("failed", "Runtime.evaluate")
			tm := NewTabManager(browser.ctx, nil, nil, nil, noTabSetup)
			remembered := func() int {
				tm.mu.RLock()
				defer tm.mu.RUnlock()
				return len(tm.adoptions)
			}

			if _, err := tabContextWithin(t, tm, "failed", tabAnswerLimit); err == nil {
				t.Fatal("TabContext returned a tab that refused the attach")
			}
			if n := remembered(); n != 1 {
				t.Fatalf("remembered attempts after the failure = %d, want 1", n)
			}
			resolve(t, browser, tm)
			if n := remembered(); n != 0 {
				t.Errorf("remembered attempts = %d, want 0", n)
			}
		})
	}
}

// newAttachedTabManager wires a TabManager the way a bridge does for a browser it
// did not launch. The URL is never dialled.
func newAttachedTabManager(browser *fakeBrowser, maxTabs int, policy string) *TabManager {
	return New(context.Background(), browser.ctx, &config.RuntimeConfig{
		Port:              "9876",
		RemoteCDPURL:      "ws://127.0.0.1:1/devtools/browser/test",
		MaxTabs:           maxTabs,
		TabEvictionPolicy: policy,
	}).TabManager
}

func TestAttachedBrowserKeepsTabsPinchTabDidNotCreate(t *testing.T) {
	for _, policy := range []string{"close_lru", "close_oldest", "reject"} {
		t.Run(policy, func(t *testing.T) {
			browser := newFakeBrowser(t, "untracked", "adopted-1", "adopted-2")
			tm := newAttachedTabManager(browser, 2, policy)
			for _, tabID := range []string{"adopted-1", "adopted-2"} {
				if _, err := tabContextWithin(t, tm, tabID, tabAnswerLimit); err != nil {
					t.Fatalf("adopt %s: %v", tabID, err)
				}
			}

			_, _, _, err := tm.CreateTab("")
			var limitErr *TabLimitError
			if !errors.As(err, &limitErr) {
				t.Errorf("CreateTab error = %v, want TabLimitError", err)
			}
			for _, tabID := range []string{"untracked", "adopted-1", "adopted-2"} {
				if n := browser.count("Target.closeTarget", tabID); n != 0 {
					t.Errorf("%s was closed", tabID)
				}
			}
		})
	}
}

func TestAttachedBrowserEvictsATabPinchTabCreated(t *testing.T) {
	for _, policy := range []string{"close_lru", "close_oldest"} {
		t.Run(policy, func(t *testing.T) {
			browser := newFakeBrowser(t, "adopted")
			tm := newAttachedTabManager(browser, 2, policy)
			if _, err := tabContextWithin(t, tm, "adopted", tabAnswerLimit); err != nil {
				t.Fatalf("adopt: %v", err)
			}
			created, _, _, err := tm.CreateTab("")
			if err != nil {
				t.Fatalf("first CreateTab: %v", err)
			}

			if _, _, _, err := tm.CreateTab(""); err != nil {
				t.Fatalf("second CreateTab: %v", err)
			}
			if n := browser.count("Target.closeTarget", "adopted"); n != 0 {
				t.Error("the older adopted tab was evicted")
			}
			if n := browser.count("Target.closeTarget", created); n == 0 {
				t.Error("the tab PinchTab created was not evicted")
			}
		})
	}
}

// Tabs left over from an earlier run would otherwise pile up without limit.
func TestLaunchedBrowserStillClosesLeftoverTabs(t *testing.T) {
	browser := newFakeBrowser(t, "newest", "old-1", "old-2", "old-3")
	tm := NewTabManager(browser.ctx, &config.RuntimeConfig{MaxTabs: 2}, nil, nil, noTabSetup)

	if _, _, _, err := tm.CreateTab(""); err != nil {
		t.Fatalf("CreateTab: %v", err)
	}
	for tabID, want := range map[string]int{"newest": 0, "old-1": 1, "old-2": 1, "old-3": 1} {
		if n := browser.count("Target.closeTarget", tabID); n != want {
			t.Errorf("close commands for %s = %d, want %d", tabID, n, want)
		}
	}
}

// attachToStuckTabs leaves one attach running on "silent" and one failed on
// "failed".
func attachToStuckTabs(t *testing.T, browser *fakeBrowser, tm *TabManager) {
	t.Helper()
	browser.silence("silent", "*")
	browser.refuse("failed", "Runtime.evaluate")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, _, err := tm.TabContextWithin(ctx, "silent"); !errors.Is(err, ErrTabNotResponding) {
		t.Fatalf("err = %v, want ErrTabNotResponding", err)
	}
	if _, err := tabContextWithin(t, tm, "failed", tabAnswerLimit); err == nil {
		t.Fatal("TabContext returned a tab that refused the attach")
	}
}

func TestCapFullOfStuckTabs(t *testing.T) {
	for _, policy := range []string{"close_lru", "close_oldest", "reject"} {
		t.Run(policy, func(t *testing.T) {
			browser := newFakeBrowser(t, "silent", "failed")
			tm := NewTabManager(browser.ctx, &config.RuntimeConfig{MaxTabs: 2, TabEvictionPolicy: policy}, nil, nil, noTabSetup)
			attachToStuckTabs(t, browser, tm)

			started := time.Now()
			_, _, _, err := tm.CreateTab("")
			var limitErr *TabLimitError
			if !errors.As(err, &limitErr) {
				t.Fatalf("CreateTab error = %v, want TabLimitError", err)
			}
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Errorf("CreateTab took %s to report the limit", elapsed)
			}
			for _, tabID := range []string{"silent", "failed"} {
				if !strings.Contains(err.Error(), tabID) {
					t.Errorf("error %q does not name %s", err, tabID)
				}
				if n := browser.count("Target.closeTarget", tabID); n != 0 {
					t.Errorf("CreateTab closed %s", tabID)
				}
			}

			for _, tabID := range []string{"silent", "failed"} {
				if err := tm.CloseTab(tabID); err != nil {
					t.Fatalf("CloseTab(%q): %v", tabID, err)
				}
				if n := browser.count("Target.closeTarget", tabID); n != 1 {
					t.Errorf("close commands for %s = %d, want 1", tabID, n)
				}
				if _, _, _, err := tm.CreateTab(""); err != nil {
					t.Fatalf("CreateTab after closing %s: %v", tabID, err)
				}
			}
		})
	}
}

func TestStuckTabsAtTheCapCostNoHealthyTab(t *testing.T) {
	browser := newFakeBrowser(t, "healthy", "silent", "failed")
	tm := NewTabManager(browser.ctx, &config.RuntimeConfig{MaxTabs: 2}, nil, nil, noTabSetup)
	if _, err := tabContextWithin(t, tm, "healthy", tabAnswerLimit); err != nil {
		t.Fatalf("adopt healthy: %v", err)
	}
	attachToStuckTabs(t, browser, tm)

	_, _, _, err := tm.CreateTab("")
	var limitErr *TabLimitError
	if !errors.As(err, &limitErr) {
		t.Errorf("CreateTab error = %v, want TabLimitError", err)
	}
	if n := browser.count("Target.closeTarget", "healthy"); n != 0 {
		t.Error("CreateTab closed the healthy tab")
	}
}

func TestConcurrentCallersShareOneAdoption(t *testing.T) {
	browser := newFakeBrowser(t, "open-tab")
	tm := NewTabManager(browser.ctx, nil, nil, nil, func(context.Context, string) error {
		time.Sleep(100 * time.Millisecond)
		return nil
	})

	var callers sync.WaitGroup
	contexts := make([]context.Context, 5)
	for i := range contexts {
		callers.Go(func() {
			ctx, _, err := tm.TabContext("open-tab")
			if err != nil {
				t.Errorf("TabContext: %v", err)
			}
			contexts[i] = ctx
		})
	}
	callers.Wait()

	if n := browser.count("Target.attachToTarget", "open-tab"); n != 1 {
		t.Errorf("attach commands = %d, want 1", n)
	}
	for _, ctx := range contexts[1:] {
		if ctx != contexts[0] {
			t.Error("callers were given different sessions for one tab")
		}
	}
}

func TestRetriesOnStuckTabLeakNothing(t *testing.T) {
	browser := newFakeBrowser(t, "stuck", "healthy")
	browser.silence("stuck", "*")
	tm := NewTabManager(browser.ctx, nil, nil, nil, noTabSetup)
	before := runtime.NumGoroutine()

	if _, err := tabContextWithin(t, tm, "stuck", tabAnswerLimit); err == nil {
		t.Fatal("TabContext returned a tab that never answered")
	}
	afterFirst := runtime.NumGoroutine()
	for range 9 {
		if _, err := tabContextWithin(t, tm, "stuck", time.Second); err == nil {
			t.Fatal("TabContext returned a tab that never answered")
		}
	}
	waitUntil(t, "nine retries cost no more goroutines than one attempt", func() bool {
		return runtime.NumGoroutine() <= afterFirst
	})
	if n := browser.count("Target.attachToTarget", "stuck"); n != 1 {
		t.Errorf("attach commands after ten attempts = %d, want 1", n)
	}

	// Once the tab is gone, the next listing ends the attempt that waits for it.
	browser.remove("stuck")
	if _, err := tm.ListTargets(); err != nil {
		t.Fatalf("ListTargets: %v", err)
	}
	waitUntil(t, "the attempt for the closed tab has ended", func() bool {
		return browser.count("Target.detachFromTarget", "stuck") == 1 && runtime.NumGoroutine() <= before
	})
	if n := browser.count("Target.closeTarget", "stuck"); n != 0 {
		t.Errorf("close commands = %d, want 0", n)
	}
}

func TestRetriesAfterFailedSetupLeakNothing(t *testing.T) {
	browser := newFakeBrowser(t, "open-tab")
	tm := NewTabManager(browser.ctx, nil, nil, nil, func(context.Context, string) error {
		return errors.New("setup failed")
	})
	before := runtime.NumGoroutine()

	for range 10 {
		if _, err := tabContextWithin(t, tm, "open-tab", tabAnswerLimit); err == nil {
			t.Fatal("TabContext returned a tab whose setup failed")
		}
	}
	if n := browser.count("Target.detachFromTarget", "open-tab"); n != 10 {
		t.Errorf("detach commands after ten attempts = %d, want 10", n)
	}
	if n := browser.count("Target.closeTarget", "open-tab"); n != 0 {
		t.Errorf("close commands = %d, want 0", n)
	}
	waitUntil(t, "the failed attempts have left no goroutines", func() bool {
		return runtime.NumGoroutine() <= before
	})
}

// finishPopup runs the end of a click in "opener" that opened "popup".
func finishPopup(tm *TabManager) map[string]any {
	slot := tm.markPendingClick("opener")
	tm.claimPendingPopup("opener", "popup")
	session := &autoSwitchSession{tm: tm, openerCDP: "opener", slot: slot}
	return session.finish(context.Background(), nil)
}

func TestPopupAdoptionAtTheTabLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		policy       string
		refuse       string
		switchedTo   any
		openerClosed int
		popupClosed  int
	}{
		"a popup that answers evicts the least recently used tab": {switchedTo: "popup", openerClosed: 1},
		"a popup that fails evicts nothing and stays open":        {refuse: "Runtime.evaluate"},
		"a popup over a hard limit is closed":                     {policy: "reject", popupClosed: 1},
	} {
		t.Run(name, func(t *testing.T) {
			browser := newFakeBrowser(t, "popup", "opener")
			browser.refuse("popup", tc.refuse)
			tm := NewTabManager(browser.ctx, &config.RuntimeConfig{MaxTabs: 1, TabEvictionPolicy: tc.policy}, nil, nil, noTabSetup)
			if _, err := tabContextWithin(t, tm, "opener", tabAnswerLimit); err != nil {
				t.Fatalf("adopt opener: %v", err)
			}

			if got := finishPopup(tm)["switchedToTab"]; got != tc.switchedTo {
				t.Errorf("switchedToTab = %v, want %v", got, tc.switchedTo)
			}
			if tc.openerClosed > 0 {
				waitUntil(t, "the opener is evicted", func() bool {
					return browser.count("Target.closeTarget", "opener") > 0 && len(tm.trackedCDPIDs()) == 1
				})
			} else if browser.count("Target.closeTarget", "opener") != 0 {
				t.Error("a healthy tab was evicted")
			}
			if n := browser.count("Target.closeTarget", "popup"); n != tc.popupClosed {
				t.Errorf("popup close commands = %d, want %d", n, tc.popupClosed)
			}
		})
	}
}

func TestCallerStopsWaitingAtItsOwnDeadline(t *testing.T) {
	browser := newFakeBrowser(t, "stuck")
	browser.silence("stuck", "*")
	tm := NewTabManager(browser.ctx, nil, nil, nil, noTabSetup)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, _, err := tm.TabContextWithin(ctx, "stuck")
	if !errors.Is(err, ErrTabNotResponding) {
		t.Fatalf("err = %v, want ErrTabNotResponding", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("a caller with 200ms left waited %s", elapsed)
	}
}

func TestLateAnswerCompletesTheFirstAttach(t *testing.T) {
	browser := newFakeBrowser(t, "slow")
	browser.silence("slow", "*")
	tm := NewTabManager(browser.ctx, nil, nil, nil, noTabSetup)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := tm.TabContextWithin(ctx, "slow"); !errors.Is(err, ErrTabNotResponding) {
		t.Fatalf("err = %v, want ErrTabNotResponding", err)
	}

	browser.wake("slow")
	waitUntil(t, "the tab is tracked", func() bool { return tm.CurrentTabID() == "slow" })
	if _, err := tabContextWithin(t, tm, "slow", time.Second); err != nil {
		t.Fatalf("TabContext after the tab answered: %v", err)
	}
	if n := browser.count("Target.attachToTarget", "slow"); n != 1 {
		t.Errorf("attach commands = %d, want 1", n)
	}
}

// Neither the wait limit nor the end of the first caller's request may end the
// session that later callers use.
func TestAdoptedTabStillWorksAfterTheAdoptLimit(t *testing.T) {
	defer func(wait time.Duration) { tabAdoptWait = wait }(tabAdoptWait)
	tabAdoptWait = 500 * time.Millisecond
	browser := newFakeBrowser(t, "open-tab")
	tm := NewTabManager(browser.ctx, nil, nil, nil, noTabSetup)

	requestCtx, endRequest := context.WithCancel(context.Background())
	tabCtx, _, err := tm.TabContextWithin(requestCtx, "")
	if err != nil {
		t.Fatalf("TabContextWithin: %v", err)
	}
	endRequest()
	time.Sleep(2 * tabAdoptWait)

	callCtx, cancel := context.WithTimeout(tabCtx, 2*time.Second)
	defer cancel()
	if err := chromedp.Run(callCtx, chromedp.Evaluate("self", nil)); err != nil {
		t.Fatalf("adopted tab stopped working after the limit: %v", err)
	}
}

func TestBrowserShutdownEndsAStuckAdoption(t *testing.T) {
	browser := newFakeBrowser(t, "stuck")
	browser.silence("stuck", "*")
	browserCtx, shutDown := context.WithCancel(browser.ctx)
	defer shutDown()
	tm := NewTabManager(browserCtx, nil, nil, nil, noTabSetup)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := tm.TabContextWithin(ctx, "stuck"); !errors.Is(err, ErrTabNotResponding) {
		t.Fatalf("err = %v, want ErrTabNotResponding", err)
	}

	shutDown()
	waitUntil(t, "the attempt has ended", func() bool { return len(tm.trackedCDPIDs()) == 0 })
	if browser.count("Target.detachFromTarget", "stuck") != 1 || browser.count("Target.closeTarget", "stuck") != 0 {
		t.Error("shutdown must detach from the stuck tab and leave it open")
	}
}

// CreateTab can start tracking a tab while an adoption of it is still running.
func TestAdoptionKeepsAnEntryAddedMeanwhile(t *testing.T) {
	browser := newFakeBrowser(t, "open-tab")
	inSetup, finishSetup := make(chan struct{}), make(chan struct{})
	tm := NewTabManager(browser.ctx, nil, nil, nil, func(context.Context, string) error {
		close(inSetup)
		<-finishSetup
		return nil
	})

	adopted := make(chan error, 1)
	go func() {
		_, err := tm.adoptExistingTarget(context.Background(), "open-tab", false)
		adopted <- err
	}()
	<-inSetup
	created := &TabEntry{Ctx: context.Background(), CDPID: "open-tab"}
	tm.mu.Lock()
	tm.tabs["open-tab"] = created
	tm.mu.Unlock()
	close(finishSetup)

	if err := <-adopted; err != nil {
		t.Fatalf("adoptExistingTarget: %v", err)
	}
	if tm.tabs["open-tab"] != created {
		t.Error("the adoption replaced the entry CreateTab had added")
	}
	if browser.count("Target.detachFromTarget", "open-tab") != 1 || browser.count("Target.closeTarget", "open-tab") != 0 {
		t.Error("the spare session must be detached and the tab left open")
	}
}

// In external-attach mode every adoption also marks the page title. One tab that
// hangs in that step must not hold up the same step for the others.
func TestTabStuckInAttachIndicatorDoesNotBlockHealthyTab(t *testing.T) {
	browser := newFakeBrowser(t, "stuck", "healthy")
	browser.silence("stuck", "Page.addScriptToEvaluateOnNewDocument")
	b := New(context.Background(), browser.ctx, &config.RuntimeConfig{Port: "9876"})
	b.stealthLaunchMode = stealth.LaunchModeAttached

	go func() { _, _, _ = b.TabContext("stuck") }()
	waitUntil(t, "the stuck tab hangs in the indicator step", func() bool {
		return browser.count("Page.addScriptToEvaluateOnNewDocument", "stuck") == 1
	})
	if _, err := tabContextWithin(t, b.TabManager, "healthy", time.Second); err != nil {
		t.Fatalf("healthy tab next to one stuck in the indicator step: %v", err)
	}
	if _, err := tabContextWithin(t, b.TabManager, "stuck", tabAnswerLimit); err == nil {
		t.Error("TabContext returned a tab that is stuck in the indicator step")
	}
	if n := browser.count("Target.closeTarget", "stuck"); n != 0 {
		t.Errorf("close commands = %d, want 0", n)
	}
}

// The bridge can clear all indicators while one is still being installed.
func TestClearingIndicatorsUndoesAnInstallInProgress(t *testing.T) {
	browser := newFakeBrowser(t, "slow")
	browser.silence("slow", "Page.addScriptToEvaluateOnNewDocument")
	b := New(context.Background(), browser.ctx, &config.RuntimeConfig{Port: "9876"})
	b.stealthLaunchMode = stealth.LaunchModeAttached

	go func() { _, _, _ = b.TabContext("slow") }()
	waitUntil(t, "the tab hangs in the indicator step", func() bool {
		return browser.count("Page.addScriptToEvaluateOnNewDocument", "slow") == 1
	})
	b.clearAttachIndicators()
	browser.wake("slow")
	waitUntil(t, "the late indicator is removed again", func() bool {
		return browser.count("Page.removeScriptToEvaluateOnNewDocument", "slow") == 1
	})
	if _, err := tabContextWithin(t, b.TabManager, "slow", tabAnswerLimit); err != nil {
		t.Fatalf("TabContext: %v", err)
	}
	if n := len(b.attachIndicators); n != 0 {
		t.Errorf("recorded indicators = %d, want 0", n)
	}
}
