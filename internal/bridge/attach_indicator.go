package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/cdproto/page"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

const attachIndicatorCleanupTimeout = 500 * time.Millisecond

type attachIndicatorState struct {
	ctx      context.Context
	scriptID page.ScriptIdentifier // empty until the install has finished
}

func attachIndicatorScript(port string) (string, error) {
	value, err := strconv.Atoi(strings.TrimSpace(port))
	if err != nil || value < 1 || value > 65535 {
		return "", fmt.Errorf("invalid bridge port %q", port)
	}
	portLiteral := strconv.Itoa(value)
	return fmt.Sprintf(`(() => {
  const key = "__pinchtabAttachIndicators";
  const port = %s;
  const prefixPattern = /^\[PinchTab :\d+(?:,:\d+)*\]\s*/;
  let state = globalThis[key];
  if (!state || !(state.ports instanceof Set)) {
    state = {ports: new Set(), observer: null, start: null, disposed: false};
    globalThis[key] = state;
  }
  state.disposed = false;
  state.ports.add(port);
  const apply = () => {
    const clean = document.title.replace(prefixPattern, "");
    const ports = Array.from(state.ports).sort((a, b) => a - b);
    const prefix = ports.length ? "[PinchTab " + ports.map(p => ":" + p).join(",") + "] " : "";
    if (document.title !== prefix + clean) document.title = prefix + clean;
  };
  if (!state.observer) state.observer = new MutationObserver(apply);
  if (!state.start) state.start = () => {
    if (state.disposed || !state.ports.size) return;
    apply();
    if (document.head) state.observer.observe(document.head, {subtree:true, childList:true, characterData:true});
  };
  if (document.head) state.start(); else document.addEventListener("DOMContentLoaded", state.start, {once:true});
})()`, portLiteral), nil
}

func clearAttachIndicatorScript(port string) (string, error) {
	value, err := strconv.Atoi(strings.TrimSpace(port))
	if err != nil || value < 1 || value > 65535 {
		return "", fmt.Errorf("invalid bridge port %q", port)
	}
	portLiteral := strconv.Itoa(value)
	return fmt.Sprintf(`(() => {
  const key = "__pinchtabAttachIndicators";
  const port = %s;
  const prefixPattern = /^\[PinchTab :\d+(?:,:\d+)*\]\s*/;
  const state = globalThis[key];
  if (!state || !(state.ports instanceof Set)) {
    document.title = document.title.replace(prefixPattern, "");
    return;
  }
  state.ports.delete(port);
  const clean = document.title.replace(prefixPattern, "");
  const ports = Array.from(state.ports).sort((a, b) => a - b);
  if (!ports.length) {
    state.disposed = true;
    if (state.observer) state.observer.disconnect();
    if (state.start) document.removeEventListener("DOMContentLoaded", state.start);
    delete globalThis[key];
    document.title = clean;
    return;
  }
  document.title = "[PinchTab " + ports.map(p => ":" + p).join(",") + "] " + clean;
})()`, portLiteral), nil
}

func (b *Bridge) installAttachIndicator(ctx context.Context, tabID string) error {
	if b == nil || b.Config == nil {
		return fmt.Errorf("bridge configuration is required")
	}
	script, err := attachIndicatorScript(b.Config.Port)
	if err != nil {
		return err
	}

	// Reserve the tab and release the lock before the browser calls: a stuck tab
	// must not hold up the others.
	state := &attachIndicatorState{ctx: ctx}
	b.attachIndicatorMu.Lock()
	if existing := b.attachIndicators[tabID]; existing != nil && existing.ctx.Err() == nil {
		b.attachIndicatorMu.Unlock()
		return nil
	}
	if b.attachIndicators == nil {
		b.attachIndicators = make(map[string]*attachIndicatorState)
	}
	b.attachIndicators[tabID] = state
	b.attachIndicatorMu.Unlock()

	var scriptID page.ScriptIdentifier
	err = chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		var err error
		if scriptID, err = page.AddScriptToEvaluateOnNewDocument(script).Do(ctx); err != nil {
			return err
		}
		_, exception, err := cdpruntime.Evaluate(script).Do(ctx)
		if err == nil && exception != nil {
			return exception
		}
		return err
	}))

	b.attachIndicatorMu.Lock()
	reserved := b.attachIndicators[tabID] == state
	if reserved && err == nil {
		state.scriptID = scriptID
		b.attachIndicatorMu.Unlock()
		return nil
	}
	if reserved {
		delete(b.attachIndicators, tabID)
	}
	b.attachIndicatorMu.Unlock()

	// The install failed, or clearAttachIndicators ran in the meantime.
	if scriptID != "" {
		b.removeAttachIndicator(ctx, scriptID)
	}
	if err != nil {
		return fmt.Errorf("install attach indicator: %w", err)
	}
	return nil
}

func (b *Bridge) clearAttachIndicators() {
	if b == nil || b.Config == nil {
		return
	}
	b.attachIndicatorMu.Lock()
	states := b.attachIndicators
	b.attachIndicators = nil
	b.attachIndicatorMu.Unlock()
	for _, state := range states {
		// Without a script ID the install is still running and undoes itself.
		if state.scriptID != "" {
			b.removeAttachIndicator(state.ctx, state.scriptID)
		}
	}
}

func (b *Bridge) removeAttachIndicator(tabCtx context.Context, scriptID page.ScriptIdentifier) {
	cleanupScript, err := clearAttachIndicatorScript(b.Config.Port)
	if err != nil || tabCtx.Err() != nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(tabCtx, attachIndicatorCleanupTimeout)
	defer cancel()
	if err := chromedp.Run(cleanupCtx, chromedp.ActionFunc(func(ctx context.Context) error {
		removeErr := page.RemoveScriptToEvaluateOnNewDocument(scriptID).Do(ctx)
		_, _, evalErr := cdpruntime.Evaluate(cleanupScript).Do(ctx)
		if evalErr != nil {
			return evalErr
		}
		return removeErr
	})); err != nil {
		slog.Warn("attach indicator cleanup failed", "err", err)
	}
}
