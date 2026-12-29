package bridge

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/pinchtab/pinchtab/internal/config"
	"github.com/pinchtab/pinchtab/internal/testbrowser"
)

func startTabLimitBrowser(t *testing.T) context.Context {
	t.Helper()
	chromePath := testbrowser.Path(t)
	profile := testbrowser.ProfileDir(t)
	alloc, cancelAlloc := chromedp.NewExecAllocator(context.Background(), append(
		chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromePath),
		chromedp.UserDataDir(profile),
		chromedp.Flag("headless", true),
		chromedp.Flag("no-sandbox", true),
	)...)
	ctx, cancel := chromedp.NewContext(alloc)
	ctx, cancelTimeout := context.WithTimeout(ctx, 60*time.Second)
	t.Cleanup(func() {
		cancelTimeout()
		cancel()
		cancelAlloc()
		_ = os.RemoveAll(profile)
	})
	if err := chromedp.Run(ctx, chromedp.Navigate("about:blank")); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	return ctx
}

func createTrackedTab(t *testing.T, tm *TabManager) string {
	t.Helper()
	id, _, _, err := tm.CreateTab("about:blank")
	if err != nil {
		t.Fatalf("create tab: %v", err)
	}
	return id
}

func requireTracked(t *testing.T, tm *TabManager, ids ...string) {
	t.Helper()
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	for _, id := range ids {
		if tm.tabs[id] == nil {
			t.Fatalf("tab %s was closed although the limit had room for it; tracked: %d", id, len(tm.tabs))
		}
	}
}

// Reaching the limit costs callers their oldest tabs, never the tab the browser
// context is attached to. Cookie and cache commands run through that tab, and at
// a low limit it is what keeps a window open for the next one.
func TestTabLimitSparesTheBrowserContextsOwnTab(t *testing.T) {
	for _, maxTabs := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("maxTabs=%d", maxTabs), func(t *testing.T) {
			ctx := startTabLimitBrowser(t)
			tm := NewTabManager(ctx, &config.RuntimeConfig{MaxTabs: maxTabs, TabEvictionPolicy: "close_lru"}, nil, nil, nil)

			var opened []string
			for range maxTabs + 3 {
				opened = append(opened, createTrackedTab(t, tm))
				requireTracked(t, tm, opened[max(0, len(opened)-maxTabs):]...)
			}

			clearCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := chromedp.Run(clearCtx, network.ClearBrowserCookies()); err != nil {
				t.Fatalf("clear cookies through the browser context: %v", err)
			}
		})
	}
}

// Chrome answers a close before the target is gone, so counting again right after
// a reap still sees it. That must not cost a caller a tab as well.
func TestTabLimitReapsOrphansBeforeTrackedTabs(t *testing.T) {
	ctx := startTabLimitBrowser(t)
	const maxTabs = 3
	tm := NewTabManager(ctx, &config.RuntimeConfig{MaxTabs: maxTabs, TabEvictionPolicy: "close_lru"}, nil, nil, nil)
	first := createTrackedTab(t, tm)

	exec, err := browserExecutorContext(ctx)
	if err != nil {
		t.Fatalf("browser executor: %v", err)
	}
	for i := range maxTabs + 2 {
		if _, err := target.CreateTarget("about:blank").Do(exec); err != nil {
			t.Fatalf("create untracked target %d: %v", i, err)
		}
	}

	second := createTrackedTab(t, tm)
	requireTracked(t, tm, first, second)

	deadline := time.Now().Add(5 * time.Second)
	for {
		pages, err := tm.ListTargets()
		if err != nil {
			t.Fatalf("list pages: %v", err)
		}
		// The browser context's own tab comes on top of the limit.
		if len(pages) <= maxTabs+1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d pages are still open with a limit of %d", len(pages), maxTabs)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// A page that is still loading is not tracked yet, but a caller waits for it.
func TestTabLimitSparesTabsThatAreStillOpening(t *testing.T) {
	requested := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			requested <- struct{}{}
			<-release
		}
		_, _ = fmt.Fprint(w, "<!doctype html><title>loaded</title>")
	}))
	t.Cleanup(server.Close)
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)

	ctx := startTabLimitBrowser(t)
	tm := NewTabManager(ctx, &config.RuntimeConfig{MaxTabs: 2, TabEvictionPolicy: "close_lru"}, nil, nil, nil)
	createTrackedTab(t, tm)

	type opened struct {
		id  string
		err error
	}
	slow := make(chan opened, 1)
	go func() {
		id, _, _, err := tm.CreateTab(server.URL + "/slow")
		slow <- opened{id, err}
	}()
	select {
	case <-requested:
	case <-time.After(10 * time.Second):
		t.Fatal("the slow page was never requested")
	}

	createTrackedTab(t, tm)
	releaseOnce()
	got := <-slow
	if got.err != nil {
		t.Fatalf("opening a second tab closed one that was still loading: %v", got.err)
	}
	requireTracked(t, tm, got.id)
}

// reapOnAnswer runs a reap after Chrome made the page and before its id is back.
type reapOnAnswer struct {
	cdp.Executor
	reap func()
}

func (e reapOnAnswer) Execute(ctx context.Context, method string, params, res any) error {
	err := e.Executor.Execute(ctx, method, params, res)
	e.reap()
	return err
}

func TestTabLimitSparesAPageBeforeItsIdIsKnown(t *testing.T) {
	ctx := startTabLimitBrowser(t)
	tm := NewTabManager(ctx, &config.RuntimeConfig{MaxTabs: 1, TabEvictionPolicy: "close_lru"}, nil, nil, nil)

	exec := reapOnAnswer{chromedp.FromContext(ctx).Browser, tm.reapOrphanTargets}
	id, err := tm.openTarget(cdp.WithExecutor(ctx, exec), target.CreateTarget("about:blank"))
	if err != nil {
		t.Fatalf("open page: %v", err)
	}

	// The next request finds the page gone if the reap took it.
	browser, err := browserExecutorContext(ctx)
	if err != nil {
		t.Fatalf("browser executor: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := target.GetTargetInfo().WithTargetID(id).Do(browser); err != nil {
		t.Fatalf("a page was closed while it was being opened: %v", err)
	}

	tm.doneOpening(id)
	tm.reapOrphanTargets()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := target.GetTargetInfo().WithTargetID(id).Do(browser); err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("an abandoned page stayed open")
		}
		time.Sleep(25 * time.Millisecond)
	}
}
