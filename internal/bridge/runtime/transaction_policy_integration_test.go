//go:build integration

package runtime

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/pinchtab/pinchtab/internal/config"
)

// Run manually with an unpacked-extension-capable Chrome for Testing or Chromium:
//
//	PINCHTAB_TEST_TRANSACTION_POLICY_CHROME=/path/to/chrome \
//	  go test -tags=integration ./internal/bridge/runtime -run TestTransactionPolicyDNRIntegration -count=1
//
// This is environment-gated and is not asserted to run in CI. The fixture uses
// server-side counters only; a blocked request has no JavaScript "attempt" flag
// that could turn a browser failure into a passing policy proof.
//
// A deny is exact for its first maxAlternatedCharsPerRule characters and a
// wildcard after that, so a forbidden path here must differ from every allowed
// one within those characters.
func TestTransactionPolicyDNRIntegration(t *testing.T) {
	binary := os.Getenv("PINCHTAB_TEST_TRANSACTION_POLICY_CHROME")
	if binary == "" {
		t.Skip("set PINCHTAB_TEST_TRANSACTION_POLICY_CHROME to a Chrome for Testing or Chromium binary")
	}
	var mu sync.Mutex
	counts := map[string]int{}
	count := func(path string) int { mu.Lock(); defer mu.Unlock(); return counts[path] }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/worker.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write([]byte(`fetch('/worker-forbidden',{method:'POST'}).catch(()=>{}).then(()=>fetch('/worker-ran'));`))
		case "/shared-worker.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write([]byte(`fetch('/no-shared-worker',{method:'POST'}).catch(()=>{}).then(()=>fetch('/shared-worker-ran'));`))
		case "/service-worker.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write([]byte(`self.addEventListener('install', e => e.waitUntil(fetch('/no-service-worker',{method:'POST'}).catch(()=>{}).then(()=>fetch('/service-worker-ran'))));`))
		case "/redirect":
			http.Redirect(w, r, "/redirect-forbidden", http.StatusTemporaryRedirect)
		case "/ws-allowed":
			// A real 101 response makes the counter evidence an actual WebSocket
			// handshake rather than merely a JavaScript construction attempt.
			h, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijacking unavailable", http.StatusInternalServerError)
				return
			}
			conn, rw, err := h.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
			_ = rw.Flush()
		default:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<!doctype html><iframe name=normal hidden></iframe>
<form action=/form-forbidden method=POST target=normal><input name=x value=1></form>
<form action=/popup-initial-forbidden method=POST target=policyPopup><input name=x value=1></form>
<script>
fetch('/page-forbidden',{method:'POST'}).catch(()=>{}).then(()=>fetch('/page-ran'));
document.forms[0].submit(); fetch('/form-ran'); document.forms[1].submit();
new Worker('/worker.js'); new SharedWorker('/shared-worker.js'); navigator.serviceWorker && navigator.serviceWorker.register('/service-worker.js');
fetch('/redirect',{method:'POST'}).catch(()=>{});
new WebSocket(location.origin.replace(/^http/,'ws')+'/ws-forbidden'); new WebSocket(location.origin.replace(/^http/,'ws')+'/ws-allowed');
fetch('/cart/add',{method:'POST'}); fetch('/cart/update',{method:'POST'}); fetch('/cart/remove',{method:'POST'});
fetch('/checkout',{method:'POST'}); fetch('/chec%6bout',{method:'POST'});
const trailing = location.origin.replace('//127.0.0.1:', '//127.0.0.1.:'); fetch(trailing+'/trailing-read'); fetch(trailing+'/no-trailing',{method:'POST'});
fetch('/?wc-ajax=add_to_cart',{method:'POST'}); fetch('/?wc-ajax=add_to_cart&action=checkout',{method:'POST'});
fetch('/?action=checkout'); fetch('/?%61ction=checkout'); fetch('/?action=%63heckout'); fetch('/?action=cart');
fetch('/read'); fetch('/read',{method:'HEAD'});
</script>`))
		}
	}))
	defer server.Close()
	cfg := &config.RuntimeConfig{StateDir: t.TempDir(), ProfileDir: t.TempDir(), BrowserBinary: binary, Headless: true, TransactionPolicy: config.TransactionPolicyConfig{Enabled: true, Hosts: []string{"127.0.0.1"}, DenyRules: []config.TransactionPolicyRule{{Method: "*", PathPrefix: "/page-forbidden"}, {Method: "*", PathPrefix: "/form-forbidden"}, {Method: "*", PathPrefix: "/popup-initial-forbidden"}, {Method: "*", PathPrefix: "/worker-forbidden"}, {Method: "*", PathPrefix: "/no-shared-worker"}, {Method: "*", PathPrefix: "/no-service-worker"}, {Method: "*", PathPrefix: "/redirect-forbidden"}, {Method: "*", PathPrefix: "/ws-forbidden"}, {Method: "*", PathPrefix: "/checkout"}, {Method: "*", PathPrefix: "/no-trailing"}, {Method: "*", PathPrefix: "/", QueryParam: "action", QueryValue: "checkout"}}, AllowRules: []config.TransactionPolicyRule{{Method: "POST", PathPrefix: "/cart"}, {Method: "POST", PathPrefix: "/redirect"}, {Method: "*", PathPrefix: "/ws-allowed"}, {Method: "POST", PathPrefix: "/checkout"}, {Method: "POST", PathPrefix: "/", QueryParam: "wc-ajax", QueryValue: "add_to_cart"}}}}
	launch, err := PrepareTransactionPolicyExtension(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, allocCancel, browserCtx, browserCancel, _, err := InitBrowser(launch, nil, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	defer allocCancel()
	defer browserCancel()
	if err := chromedp.Run(browserCtx, chromedp.Navigate(server.URL)); err != nil {
		t.Fatal(err)
	}
	need := []string{"/", "/trailing-read", "/cart/add", "/cart/update", "/cart/remove", "/redirect", "/worker.js", "/worker-ran", "/shared-worker.js", "/shared-worker-ran", "/service-worker.js", "/service-worker-ran", "/page-ran", "/form-ran", "/ws-allowed"}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		ready := true
		for _, path := range need {
			if count(path) == 0 {
				ready = false
				break
			}
		}
		if ready && count("/") >= 3 && count("/read") >= 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, path := range []string{"/page-forbidden", "/form-forbidden", "/popup-initial-forbidden", "/worker-forbidden", "/no-shared-worker", "/no-service-worker", "/redirect-forbidden", "/ws-forbidden", "/checkout", "/no-trailing"} {
		if got := count(path); got != 0 {
			t.Errorf("forbidden request %s reached fixture %d times", path, got)
		}
	}
	for _, path := range need {
		if got := count(path); got == 0 {
			t.Errorf("allowed request %s did not reach fixture", path)
		}
	}
	if got := count("/"); got != 3 {
		t.Errorf("query deny bypass/broadening or missing exact query allow: root count = %d", got)
	}
	if got := count("/read"); got < 2 {
		t.Errorf("allowed GET/HEAD reads did not reach fixture twice: %d", got)
	}
	if t.Failed() {
		mu.Lock()
		snapshot := fmt.Sprint(counts)
		mu.Unlock()
		t.Logf("fixture counters: %s", snapshot)
	}
}

// TestTransactionPolicyCoversPageNavigationIntegration drives the requests a
// page makes for its own document: address, link and form. Chrome filters those
// only when a rule names main_frame, so requests from scripts and frames say
// nothing about them. A blocked case must fail with Chrome's own
// ERR_BLOCKED_BY_CLIENT and leave the fixture untouched.
func TestTransactionPolicyCoversPageNavigationIntegration(t *testing.T) {
	binary := os.Getenv("PINCHTAB_TEST_TRANSACTION_POLICY_CHROME")
	if binary == "" {
		t.Skip("set PINCHTAB_TEST_TRANSACTION_POLICY_CHROME to a Chrome for Testing or Chromium binary")
	}
	var mu sync.Mutex
	counts := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.Method+" "+r.URL.RequestURI()]++
		mu.Unlock()
		if r.URL.Path == "/login/forward" {
			http.Redirect(w, r, "/orders/place", http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<!doctype html><title>fixture</title>"))
	}))
	defer server.Close()
	cfg := &config.RuntimeConfig{StateDir: t.TempDir(), ProfileDir: t.TempDir(), BrowserBinary: binary, Headless: true, TransactionPolicy: config.TransactionPolicyConfig{
		Enabled: true,
		Hosts:   []string{"127.0.0.1"},
		DenyRules: []config.TransactionPolicyRule{
			{Method: "*", PathPrefix: "/", PathSegment: "checkout"},
			{Method: "*", PathPrefix: "/", QueryParam: "action", QueryValue: "checkout"},
		},
		AllowRules: []config.TransactionPolicyRule{
			{Method: "POST", PathPrefix: "/login"},
			{Method: "POST", PathPrefix: "/", QueryParam: "controller", QueryValue: "authentication"},
		},
	}}
	launch, err := PrepareTransactionPolicyExtension(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, allocCancel, browserCtx, browserCancel, _, err := InitBrowser(launch, nil, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	defer allocCancel()
	defer browserCancel()

	address := func(path string) string { return fmt.Sprintf("location.href = %q", path) }
	link := func(path string) string {
		return fmt.Sprintf("(() => { const a = document.createElement('a'); a.href = %q; document.body.append(a); a.click(); })()", path)
	}
	form := func(path string) string {
		return fmt.Sprintf("(() => { const f = document.createElement('form'); f.method = 'POST'; f.action = %q; document.body.append(f); f.submit(); })()", path)
	}
	for _, tc := range []struct {
		name, script, request string
		blocked               bool
	}{
		{"address of a read page", address("/catalogue"), "GET /catalogue", false},
		{"link to a read page", link("/orders/history"), "GET /orders/history", false},
		{"form to an allowed login", form("/login"), "POST /login", false},
		{"form to an allowed query", form("/?controller=authentication"), "POST /?controller=authentication", false},
		{"address of a denied page", address("/checkout"), "GET /checkout", true},
		{"link to a denied page", link("/shop/checkout"), "GET /shop/checkout", true},
		{"address with an encoded capital", address("/%43heckout"), "GET /%43heckout", true},
		{"address with a denied query", address("/?action=checkout"), "GET /?action=checkout", true},
		{"form to a denied path", form("/checkout"), "POST /checkout", true},
		{"form to an unlisted path", form("/orders"), "POST /orders", true},
		{"form that adds to an allowed query", form("/?controller=authentication&action=pay"), "POST /?controller=authentication&action=pay", true},
		{"form to another page with an allowed query", form("/orders?controller=authentication"), "POST /orders?controller=authentication", true},
		{"redirect from an allowed form", form("/login/forward"), "POST /orders/place", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(browserCtx, 20*time.Second)
			defer cancel()
			if err := chromedp.Run(ctx, chromedp.Navigate(server.URL+"/start")); err != nil {
				t.Fatal(err)
			}
			_, err := chromedp.RunResponse(ctx, chromedp.Evaluate(tc.script, nil))
			mu.Lock()
			reached := counts[tc.request]
			mu.Unlock()
			if tc.blocked {
				if err == nil || !strings.Contains(err.Error(), "ERR_BLOCKED_BY_CLIENT") {
					t.Errorf("browser did not block %s: %v", tc.request, err)
				}
				if reached != 0 {
					t.Errorf("%s reached the fixture %d times", tc.request, reached)
				}
				return
			}
			if err != nil || reached != 1 {
				t.Errorf("%s reached the fixture %d times, err=%v", tc.request, reached, err)
			}
		})
	}
}

// TestTransactionPolicyLaunchRefusesInactiveRulesIntegration starts the browser
// with rules it reads differently from what the policy means. Chrome itself
// starts without a word in each case, so only the activation probe can object.
func TestTransactionPolicyLaunchRefusesInactiveRulesIntegration(t *testing.T) {
	binary := os.Getenv("PINCHTAB_TEST_TRANSACTION_POLICY_CHROME")
	if binary == "" {
		t.Skip("set PINCHTAB_TEST_TRANSACTION_POLICY_CHROME to a Chrome for Testing or Chromium binary")
	}
	full := transactionPolicyResourceTypes
	defer func() { transactionPolicyResourceTypes = full }()
	for _, tc := range []struct {
		name, uncovered string
		types           []string
	}{
		{"one type missing", "uncovered=[main_frame]", slices.DeleteFunc(slices.Clone(full), func(name string) bool { return name == "main_frame" })},
		{"a type Chrome does not know", "main_frame", append(slices.Clone(full), "made_up_type")},
		{"no type list", "main_frame", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transactionPolicyResourceTypes = tc.types
			cfg := &config.RuntimeConfig{StateDir: t.TempDir(), ProfileDir: t.TempDir(), BrowserBinary: binary, Headless: true, TransactionPolicy: testTransactionPolicy()}
			launch, err := PrepareTransactionPolicyExtension(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, allocCancel, _, browserCancel, _, err := InitBrowser(launch, nil, Hooks{})
			if err == nil {
				browserCancel()
				allocCancel()
				t.Fatal("browser started with rules that do not act")
			}
			if !strings.Contains(err.Error(), "does not act on every request type") || !strings.Contains(err.Error(), tc.uncovered) {
				t.Errorf("unexpected refusal: %v", err)
			}
		})
	}
}
