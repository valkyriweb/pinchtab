package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// fakeBrowser answers enough CDP over a websocket to attach to several tabs at
// once, and records every command. Each tab can be told to stay silent or to
// refuse a command, so a stuck tab can sit next to a healthy one.
type fakeBrowser struct {
	ctx context.Context // chromedp context connected to this browser

	mu       sync.Mutex
	conn     net.Conn
	tabs     []string          // open tabs, in the order Chrome lists them
	sessions map[string]string // session ID to tab ID
	silent   map[string]string // tab ID to the command it never answers ("*" for all)
	refused  map[string]string // tab ID to the command it answers with an error
	held     []fakeCommand     // commands a silent tab has not answered
	seen     []fakeCommand
}

type fakeCommand struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params struct {
		TargetID  string `json:"targetId"`
		SessionID string `json:"sessionId"`
	} `json:"params"`
	SessionID string `json:"sessionId"`

	tabID string
}

func newFakeBrowser(t *testing.T, tabIDs ...string) *fakeBrowser {
	t.Helper()
	b := &fakeBrowser{
		tabs:     tabIDs,
		sessions: map[string]string{},
		silent:   map[string]string{},
		refused:  map[string]string{},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		b.mu.Lock()
		b.conn = conn
		b.mu.Unlock()
		for {
			payload, op, err := wsutil.ReadClientData(conn)
			if err != nil {
				return
			}
			var command fakeCommand
			if op != ws.OpText || json.Unmarshal(payload, &command) != nil {
				continue
			}
			b.handle(command)
		}
	}))
	t.Cleanup(server.Close)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/devtools/browser/test"
	allocCtx, allocCancel := chromedp.NewRemoteAllocator(context.Background(), wsURL, chromedp.NoModifyURL)
	t.Cleanup(allocCancel)
	browserCtx, browserCancel := chromedp.NewContext(allocCtx, chromedp.WithTargetID("root-tab"))
	t.Cleanup(browserCancel)
	if err := chromedp.Run(browserCtx); err != nil {
		t.Fatalf("connect to the fake browser: %v", err)
	}
	b.ctx = browserCtx
	return b
}

func (b *fakeBrowser) handle(command fakeCommand) {
	b.mu.Lock()
	defer b.mu.Unlock()

	command.tabID = command.Params.TargetID
	if session := command.SessionID + command.Params.SessionID; session != "" {
		command.tabID = b.sessions[session]
	}
	b.seen = append(b.seen, command)

	if command.SessionID != "" {
		switch command.Method {
		case b.silent[command.tabID]:
			b.held = append(b.held, command)
			return
		case b.refused[command.tabID]:
			b.sendLocked(command, `"error":{"code":-32000,"message":"refused by the test"}`)
			return
		}
		if b.silent[command.tabID] == "*" {
			b.held = append(b.held, command)
			return
		}
	}
	b.answerLocked(command)
}

func (b *fakeBrowser) answerLocked(command fakeCommand) {
	result := `{}`
	switch command.Method {
	case "Target.getTargets":
		infos := make([]string, 0, len(b.tabs))
		for _, id := range b.tabs {
			infos = append(infos, fmt.Sprintf(`{"targetId":%q,"type":"page","title":"","url":"https://example.com/%s","attached":false,"canAccessOpener":false}`, id, id))
		}
		result = `{"targetInfos":[` + strings.Join(infos, ",") + `]}`
	case "Target.attachToTarget":
		session := fmt.Sprintf("session-%d-%s", len(b.sessions), command.tabID)
		b.sessions[session] = command.tabID
		result = fmt.Sprintf(`{"sessionId":%q}`, session)
	case "Target.createTarget":
		id := fmt.Sprintf("created-%d", len(b.seen))
		b.tabs = append([]string{id}, b.tabs...)
		result = fmt.Sprintf(`{"targetId":%q}`, id)
	case "Target.closeTarget":
		b.tabs = slices.DeleteFunc(b.tabs, func(id string) bool { return id == command.tabID })
		result = `{"success":true}`
	case "Runtime.evaluate":
		result = `{"result":{"type":"object","className":"Window"}}`
	case "Page.getFrameTree":
		result = `{"frameTree":{"frame":{"id":"frame","url":"about:blank"}}}`
	case "Page.addScriptToEvaluateOnNewDocument":
		result = `{"identifier":"1"}`
	case "DOM.getDocument":
		result = `{"root":{"nodeId":1,"backendNodeId":1,"nodeType":9,"nodeName":"#document","localName":"","nodeValue":""}}`
	}
	b.sendLocked(command, `"result":`+result)
}

func (b *fakeBrowser) sendLocked(command fakeCommand, body string) {
	reply := fmt.Sprintf(`{"id":%d,%s`, command.ID, body)
	if command.SessionID != "" {
		reply += fmt.Sprintf(`,"sessionId":%q`, command.SessionID)
	}
	_ = wsutil.WriteServerMessage(b.conn, ws.OpText, []byte(reply+"}"))
}

// silence makes a tab accept the attach but never answer method, or any command
// at all when method is "*", like a renderer that is stuck.
func (b *fakeBrowser) silence(tabID, method string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.silent[tabID] = method
}

// wake lets a silent tab answer everything it was asked.
func (b *fakeBrowser) wake(tabID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.silent, tabID)
	held := b.held
	b.held = nil
	for _, command := range held {
		if command.tabID == tabID {
			b.answerLocked(command)
		} else {
			b.held = append(b.held, command)
		}
	}
}

// refuse makes a tab answer method with a protocol error.
func (b *fakeBrowser) refuse(tabID, method string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refused[tabID] = method
}

// remove takes a tab away without PinchTab asking, like a user closing it.
func (b *fakeBrowser) remove(tabID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tabs = slices.DeleteFunc(b.tabs, func(id string) bool { return id == tabID })
}

// count reports how often method was sent for a tab.
func (b *fakeBrowser) count(method, tabID string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, command := range b.seen {
		if command.Method == method && command.tabID == tabID {
			n++
		}
	}
	return n
}

// waitUntil polls for something that finishes in the background.
func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// tabContextWithin fails the test if resolving a tab takes longer than limit.
func tabContextWithin(t *testing.T, tm *TabManager, tabID string, limit time.Duration) (context.Context, error) {
	t.Helper()
	type result struct {
		ctx context.Context
		err error
	}
	done := make(chan result, 1)
	go func() {
		ctx, _, err := tm.TabContext(tabID)
		done <- result{ctx, err}
	}()
	select {
	case got := <-done:
		return got.ctx, got.err
	case <-time.After(limit):
		t.Fatalf("TabContext(%q) did not return within %s", tabID, limit)
		return nil, nil
	}
}
