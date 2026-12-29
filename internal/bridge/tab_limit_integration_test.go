package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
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

// Callers that open tabs at the same moment all find the same full limit. None of
// them may fail over a tab that another one closed first, and what a burst leaves
// above the limit has to go with the next tab.
func TestTabLimitHoldsWhenTabsOpenAtOnce(t *testing.T) {
	for _, maxTabs := range []int{1, 3} {
		t.Run(fmt.Sprintf("limit %d", maxTabs), func(t *testing.T) {
			ctx := startTabLimitBrowser(t)
			tm := NewTabManager(ctx, &config.RuntimeConfig{MaxTabs: maxTabs, TabEvictionPolicy: "close_lru"}, nil, nil, nil)

			for range 3 {
				var wg sync.WaitGroup
				for range 12 {
					wg.Go(func() {
						if _, _, _, err := tm.CreateTab("about:blank"); err != nil {
							t.Errorf("create tab: %v", err)
						}
					})
				}
				wg.Wait()
			}
			requireTracked(t, tm, createTrackedTab(t, tm))

			tm.mu.RLock()
			defer tm.mu.RUnlock()
			if len(tm.tabs) != maxTabs {
				t.Fatalf("%d tabs are open with a limit of %d", len(tm.tabs), maxTabs)
			}
		})
	}
}

// The last page in Chrome cannot be closed to make room, so the new tab opens
// first and the old one goes with the tab after it.
func TestTabLimitOpensATabNextToTheLastPage(t *testing.T) {
	ctx := startTabLimitBrowser(t)
	tm := NewTabManager(ctx, &config.RuntimeConfig{MaxTabs: 1, TabEvictionPolicy: "close_lru"}, nil, nil, nil)
	last := createTrackedTab(t, tm)

	browser, err := browserExecutorContext(ctx)
	if err != nil {
		t.Fatalf("browser executor: %v", err)
	}
	if err := target.CloseTarget(tm.contextPageID()).Do(browser); err != nil {
		t.Fatalf("close the browser context's own page: %v", err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if pages, err := tm.ListTargets(); err == nil && len(pages) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the browser context's own page did not close")
		}
	}

	requireTracked(t, tm, createTrackedTab(t, tm), last)
	requireTracked(t, tm, createTrackedTab(t, tm))
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	if tm.tabs[last] != nil {
		t.Fatal("the old tab is still open after a second new one")
	}
}

func TestEvictionCandidateFollowsThePolicy(t *testing.T) {
	at := func(second int) time.Time { return time.Unix(int64(second), 0) }
	for policy, want := range map[string]string{"close_oldest": "first", "close_lru": "idle", "": "idle"} {
		tm := NewTabManager(context.Background(), &config.RuntimeConfig{TabEvictionPolicy: policy}, nil, nil, nil)
		tm.tabs = map[string]*TabEntry{
			"first": {CreatedAt: at(1), LastUsed: at(9)},
			"idle":  {CreatedAt: at(2), LastUsed: at(3)},
			"new":   {CreatedAt: at(4)}, // never used, so its age counts
		}
		if got, _ := tm.evictionCandidate(); got != want {
			t.Errorf("policy %q gives up tab %q, want %q", policy, got, want)
		}
	}
}

// While makeRoom waits for Chrome, other callers use tabs again, close some and
// open new ones.
func TestMakeRoomLooksAgainAfterEachEviction(t *testing.T) {
	for name, tc := range map[string]struct {
		meanwhile func(tm *TabManager, tabs []string, evicted int)
		want      []int
	}{
		"a tab is used again": {
			func(tm *TabManager, tabs []string, _ int) { tm.tabs[tabs[1]].LastUsed = time.Now() },
			[]int{0, 2},
		},
		"another tab closes": {
			func(tm *TabManager, tabs []string, _ int) { delete(tm.tabs, tabs[1]) },
			[]int{0},
		},
		"new tabs open": {
			func(tm *TabManager, _ []string, evicted int) {
				if evicted < 9 { // so that the test ends even if makeRoom would not
					tm.tabs[fmt.Sprint("new ", evicted)] = &TabEntry{LastUsed: time.Now()}
				}
			},
			[]int{0, 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			tm := NewTabManager(startTabLimitBrowser(t), &config.RuntimeConfig{MaxTabs: 3}, nil, nil, nil)
			tabs := []string{createTrackedTab(t, tm), createTrackedTab(t, tm), createTrackedTab(t, tm)}
			var evicted, want []string
			tm.AddTabRemovedHook(func(id string) {
				evicted = append(evicted, id)
				tm.mu.Lock()
				defer tm.mu.Unlock()
				tc.meanwhile(tm, tabs, len(evicted))
			})

			tm.config.MaxTabs = 2
			if err := tm.makeRoom(); err != nil {
				t.Fatalf("make room: %v", err)
			}
			for _, i := range tc.want {
				want = append(want, tabs[i])
			}
			if !slices.Equal(evicted, want) {
				t.Fatalf("evicted %q of %q, want %q", evicted, tabs, want)
			}
		})
	}
}

func TestMakeRoomCountsTabsThatAreStillOpening(t *testing.T) {
	for policy, full := range map[string]bool{"reject": true, "close_lru": false, "close_oldest": false} {
		tm := NewTabManager(context.Background(), &config.RuntimeConfig{MaxTabs: 1, TabEvictionPolicy: policy}, nil, nil, nil)
		tm.opening = map[target.ID]struct{}{"opening": {}}
		var limit *TabLimitError
		if err := tm.makeRoom(); errors.As(err, &limit) != full || (err != nil) != full {
			t.Errorf("%s with one tab still opening and a limit of one: %v", policy, err)
		}
	}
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
