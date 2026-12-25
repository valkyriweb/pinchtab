package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// startAdoptTestBrowser serves enough CDP to adopt "open-tab". With stalled set,
// that tab accepts the attach but answers nothing afterwards, like a renderer
// that is stuck. Commands sent for the tab are reported on the returned channel.
func startAdoptTestBrowser(t *testing.T, stalled bool) (context.Context, <-chan string) {
	t.Helper()
	commands := make(chan string, 256)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		for {
			payload, op, err := wsutil.ReadClientData(conn)
			if err != nil {
				return
			}
			if op != ws.OpText {
				continue
			}
			var command struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
				Params struct {
					TargetID  string `json:"targetId"`
					SessionID string `json:"sessionId"`
				} `json:"params"`
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(payload, &command) != nil {
				return
			}
			if command.Params.TargetID == "open-tab" || command.Params.SessionID == "session-open-tab" {
				commands <- command.Method
			}
			if stalled && command.SessionID == "session-open-tab" {
				continue
			}

			result := `{}`
			switch command.Method {
			case "Target.getTargets":
				result = `{"targetInfos":[{"targetId":"open-tab","type":"page","title":"","url":"about:blank","attached":false,"canAccessOpener":false}]}`
			case "Target.attachToTarget":
				result = fmt.Sprintf(`{"sessionId":%q}`, "session-"+command.Params.TargetID)
			case "Target.closeTarget":
				result = `{"success":true}`
			case "Runtime.evaluate":
				result = `{"result":{"type":"object","className":"Window"}}`
			case "Page.getFrameTree":
				result = `{"frameTree":{"frame":{"id":"frame","url":"about:blank"}}}`
			case "DOM.getDocument":
				result = `{"root":{"nodeId":1,"backendNodeId":1,"nodeType":9,"nodeName":"#document","localName":"","nodeValue":""}}`
			}
			response := fmt.Sprintf(`{"id":%d,"result":%s`, command.ID, result)
			if command.SessionID != "" {
				response += fmt.Sprintf(`,"sessionId":%q`, command.SessionID)
			}
			if wsutil.WriteServerMessage(conn, ws.OpText, []byte(response+`}`)) != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/devtools/browser/test"
	allocCtx, allocCancel := chromedp.NewRemoteAllocator(context.Background(), wsURL, chromedp.NoModifyURL)
	t.Cleanup(allocCancel)
	browserCtx, browserCancel := chromedp.NewContext(allocCtx, chromedp.WithTargetID(target.ID("root-tab")))
	t.Cleanup(browserCancel)
	if err := chromedp.Run(browserCtx); err != nil {
		t.Fatalf("initialize browser context: %v", err)
	}
	return browserCtx, commands
}

func shortenTabAdoptTimeout(t *testing.T, limit time.Duration) {
	t.Helper()
	previous := tabAdoptTimeout
	tabAdoptTimeout = limit
	t.Cleanup(func() { tabAdoptTimeout = previous })
}

// GET /tabs resolves the current tab, which adopts the first open tab when none
// is tracked. In production one tab that never answered held every such request
// open for more than a day.
func TestTabContextReturnsWhenOpenTabNeverAnswers(t *testing.T) {
	shortenTabAdoptTimeout(t, 200*time.Millisecond)
	browserCtx, commands := startAdoptTestBrowser(t, true)
	tm := NewTabManager(browserCtx, nil, nil, nil, nil)
	tm.onTabSetup = func(ctx context.Context, _ string) error { return nil }

	done := make(chan error, 1)
	go func() {
		_, _, err := tm.TabContext("")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("TabContext returned a tab that never answered")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TabContext is still waiting for a tab that never answers")
	}

	if tracked := len(tm.trackedCDPIDs()); tracked != 0 {
		t.Fatalf("tracked tabs = %d, want 0", tracked)
	}
	targets, err := tm.ListTargets()
	if err != nil || len(targets) != 1 {
		t.Fatalf("ListTargets after the timeout = %d tabs, err %v; want 1 tab", len(targets), err)
	}

	// The tab may belong to the user, or be waiting on a dialog, so it is let go
	// without being closed.
	detached := false
	for len(commands) > 0 {
		switch <-commands {
		case "Target.closeTarget":
			t.Fatal("the unresponsive tab was closed")
		case "Target.detachFromTarget":
			detached = true
		}
	}
	if !detached {
		t.Fatal("the unresponsive tab is still attached")
	}
}

// chromedp ties a tab's event loop to the context of its first call, so a limit
// placed on that call must not end a tab that attached in time.
func TestAdoptedTabStillWorksAfterTheAdoptLimit(t *testing.T) {
	const limit = 500 * time.Millisecond
	shortenTabAdoptTimeout(t, limit)
	browserCtx, _ := startAdoptTestBrowser(t, false)
	tm := NewTabManager(browserCtx, nil, nil, nil, nil)
	tm.onTabSetup = func(ctx context.Context, _ string) error { return nil }

	tabCtx, _, err := tm.TabContext("")
	if err != nil {
		t.Fatalf("TabContext: %v", err)
	}
	time.Sleep(2 * limit)

	callCtx, cancel := context.WithTimeout(tabCtx, 2*time.Second)
	defer cancel()
	if err := chromedp.Run(callCtx, chromedp.ActionFunc(func(ctx context.Context) error {
		_, _, evalErr := cdpruntime.Evaluate("self").Do(ctx)
		return evalErr
	})); err != nil {
		t.Fatalf("adopted tab stopped working after the limit: %v", err)
	}
}
