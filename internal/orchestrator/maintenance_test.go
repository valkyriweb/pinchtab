package orchestrator

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pinchtab/pinchtab/internal/bridge"
	"github.com/pinchtab/pinchtab/internal/handlers"
)

// The maintenance tick is the only thing that bounds the tab→instance cache:
// tabs closed outside the proxy (bridge idle eviction, window.close) are never
// invalidated, so without this the cache only grows.
func TestRunMaintenanceOnceReconcilesTabCache(t *testing.T) {
	o := NewOrchestrator(t.TempDir())

	o.instanceMgr.Locator.Register("tab-gone", "inst-gone")
	if got := o.instanceMgr.Locator.CacheSize(); got != 1 {
		t.Fatalf("cache size = %d, want 1", got)
	}

	o.runMaintenanceOnce(time.Hour, 10000)

	if got := o.instanceMgr.Locator.CacheSize(); got != 0 {
		t.Errorf("cache size after maintenance = %d, want 0 — no instances are running, so nothing should remain cached", got)
	}
}

// Maintenance must stay safe when the instance manager was never wired.
func TestRunMaintenanceOnceWithoutInstanceManager(t *testing.T) {
	o := NewOrchestrator(t.TempDir())
	o.instanceMgr = nil
	o.runMaintenanceOnce(time.Hour, 10000)
}

const maintenanceTestToken = "child-token"

// addLaunchedInstance registers a running instance the way a launch leaves it:
// it has a process and no token of its own.
func addLaunchedInstance(o *Orchestrator, id, url string) {
	inst := &InstanceInternal{
		Instance: bridge.Instance{ID: id, Status: "running", URL: url},
		URL:      url,
		cmd:      &mockCmd{pid: 1, isAlive: true},
	}
	o.instances[id] = inst
	o.syncInstanceToManager(&inst.Instance)
}

func writeOneTab(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"tabs":[{"id":"tab-1","url":"about:blank"}]}`))
}

// The tick only has to bound the cache, and lookups find dropped tabs again, so
// it has no reason to contact an instance of any kind.
func TestRunMaintenanceOnceSendsNoRequestToInstances(t *testing.T) {
	launched := func(t *testing.T, o *Orchestrator, url string) {
		addLaunchedInstance(o, "inst_a", url)
	}
	attachedBridge := func(token string) func(*testing.T, *Orchestrator, string) {
		return func(t *testing.T, o *Orchestrator, url string) {
			t.Helper()
			if _, _, err := o.attachExternalInstance("bridge-a", bridge.Instance{
				Attached:   true,
				AttachType: "bridge",
				URL:        url,
			}, token); err != nil {
				t.Fatalf("attachExternalInstance: %v", err)
			}
		}
	}
	requireAuth := func(w http.ResponseWriter, r *http.Request, _ string) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeOneTab(w)
	}
	redirect := func(w http.ResponseWriter, r *http.Request, elsewhere string) {
		http.Redirect(w, r, elsewhere+"/tabs", http.StatusFound)
	}
	open := func(w http.ResponseWriter, _ *http.Request, _ string) { writeOneTab(w) }

	for _, tc := range []struct {
		name    string
		add     func(t *testing.T, o *Orchestrator, url string)
		respond func(w http.ResponseWriter, r *http.Request, elsewhere string)
	}{
		{name: "launched instance that requires a token", add: launched, respond: requireAuth},
		{name: "launched instance that redirects", add: launched, respond: redirect},
		{name: "attached bridge with its own token", add: attachedBridge("bridge-token"), respond: requireAuth},
		{name: "attached bridge registered without a token", add: attachedBridge(""), respond: requireAuth},
		{name: "attached bridge that needs no token", add: attachedBridge(""), respond: open},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alwaysAlive(t)
			o := NewOrchestrator(t.TempDir())
			o.childAuthToken = maintenanceTestToken

			var elsewhereRequests, instanceRequests atomic.Int32
			elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				elsewhereRequests.Add(1)
				writeOneTab(w)
			}))
			t.Cleanup(elsewhere.Close)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				instanceRequests.Add(1)
				tc.respond(w, r, elsewhere.URL)
			}))
			t.Cleanup(srv.Close)

			tc.add(t, o, srv.URL)
			if got := len(o.instanceMgr.Running()); got != 1 {
				t.Fatalf("running instances = %d, want 1", got)
			}
			o.instanceMgr.Locator.Register("tab-gone", "inst-gone")

			o.runMaintenanceOnce(time.Hour, 10000)

			if got := instanceRequests.Load(); got != 0 {
				t.Errorf("requests to the instance = %d, want 0", got)
			}
			if got := elsewhereRequests.Load(); got != 0 {
				t.Errorf("requests to the redirect target = %d, want 0", got)
			}
			if got := o.instanceMgr.Locator.CacheSize(); got != 0 {
				t.Errorf("cache size after maintenance = %d, want 0", got)
			}
		})
	}
}

// Dropping the cache must not lose a tab: the next lookup finds its owner and
// caches it again.
func TestResolveInstanceForTabAfterMaintenance(t *testing.T) {
	alwaysAlive(t)
	o := NewOrchestrator(t.TempDir())
	o.childAuthToken = maintenanceTestToken

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+maintenanceTestToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeOneTab(w)
	}))
	t.Cleanup(srv.Close)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tabs":[]}`))
	}))
	t.Cleanup(other.Close)

	// Two instances, so the single-running-instance shortcut cannot answer.
	addLaunchedInstance(o, "inst_a", srv.URL)
	addLaunchedInstance(o, "inst_b", other.URL)
	o.instanceMgr.Locator.Register("tab-1", "inst_a")

	o.runMaintenanceOnce(time.Hour, 10000)

	if got := o.instanceMgr.Locator.CacheSize(); got != 0 {
		t.Fatalf("cache size after maintenance = %d, want 0", got)
	}
	inst, err := o.resolveInstanceForTab("tab-1")
	if err != nil {
		t.Fatalf("resolveInstanceForTab: %v", err)
	}
	if inst.ID != "inst_a" {
		t.Errorf("resolved instance = %q, want inst_a", inst.ID)
	}
	if got := o.instanceMgr.Locator.CacheSize(); got != 1 {
		t.Errorf("cache size after lookup = %d, want 1", got)
	}
}

// A tick empties the cache, so the next use of each open tab looks up its owner
// again. Every instance PinchTab starts itself refuses a request without a
// token, so a lookup must not send it one: otherwise each tab in use costs a
// refused request per tick.
func TestTabLookupAfterMaintenanceIsNotRefused(t *testing.T) {
	tabIDs := []string{"tab-1", "tab-2", "tab-3"}

	for _, inst := range []struct {
		name string
		base bridge.Instance
	}{
		{name: "launched instance", base: bridge.Instance{}},
		{name: "child bridge for an attached browser", base: bridge.Instance{Attached: true, AttachType: "cdp-bridge"}},
	} {
		for _, lookup := range []struct {
			name string
			find func(t *testing.T, o *Orchestrator, tabID string)
		}{
			{name: "tab route", find: func(t *testing.T, o *Orchestrator, tabID string) {
				if _, err := o.resolveInstanceForTab(tabID); err != nil {
					t.Fatalf("resolveInstanceForTab(%q): %v", tabID, err)
				}
			}},
			{name: "shorthand route", find: func(t *testing.T, o *Orchestrator, tabID string) {
				w := httptest.NewRecorder()
				o.WrapShorthand(func(http.ResponseWriter, *http.Request) {
					t.Errorf("shorthand request for %q was not routed by its tab", tabID)
				})(w, httptest.NewRequest(http.MethodGet, "/snapshot?tabId="+tabID, nil))
				if w.Code != http.StatusOK {
					t.Fatalf("shorthand request for %q = %d, want 200", tabID, w.Code)
				}
			}},
		} {
			t.Run(inst.name+"/"+lookup.name, func(t *testing.T) {
				alwaysAlive(t)
				o := NewOrchestrator(t.TempDir())
				o.childAuthToken = maintenanceTestToken

				var refused atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") != "Bearer "+maintenanceTestToken {
						refused.Add(1)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					_, _ = w.Write([]byte(`{"tabs":[{"id":"tab-1"},{"id":"tab-2"},{"id":"tab-3"}]}`))
				}))
				t.Cleanup(srv.Close)

				internal := &InstanceInternal{Instance: inst.base, URL: srv.URL, cmd: &mockCmd{pid: 1, isAlive: true}}
				internal.ID, internal.Status, internal.Instance.URL = "inst_a", "running", srv.URL
				o.instances["inst_a"] = internal
				o.syncInstanceToManager(&internal.Instance)

				for window := range 3 {
					o.runMaintenanceOnce(time.Hour, 10000)
					for _, tabID := range tabIDs {
						lookup.find(t, o, tabID)
						lookup.find(t, o, tabID)
					}
					if got := refused.Swap(0); got != 0 {
						t.Errorf("window %d: refused requests = %d, want 0", window, got)
					}
				}
			})
		}
	}
}

// A lookup after a tick still finds an attached bridge's tabs, asking with the
// bridge's own token or none.
func TestTabLookupAfterMaintenanceKeepsAttachedBridgeAuth(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "bridge that needs no token", token: ""},
		{name: "bridge with its own token", token: "bridge-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alwaysAlive(t)
			o := NewOrchestrator(t.TempDir())
			o.childAuthToken = maintenanceTestToken

			var unexpectedAuth atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				if auth != "" && auth != "Bearer "+tc.token ||
					strings.Contains(r.Header.Get("X-Pinchtab-Proxy-Authorization"), maintenanceTestToken) ||
					r.Header.Get(handlers.InternalTokenHeader) != "" {
					unexpectedAuth.Add(1)
				}
				if tc.token != "" && auth == "" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				writeOneTab(w)
			}))
			t.Cleanup(srv.Close)
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"tabs":[]}`))
			}))
			t.Cleanup(other.Close)

			attached, _, err := o.attachExternalInstance("bridge-a", bridge.Instance{
				Attached:   true,
				AttachType: "bridge",
				URL:        srv.URL,
			}, tc.token)
			if err != nil {
				t.Fatalf("attachExternalInstance: %v", err)
			}
			// A second instance, so the single-running-instance shortcut cannot answer.
			addLaunchedInstance(o, "inst_b", other.URL)
			o.instanceMgr.Locator.Register("tab-1", attached.ID)

			o.runMaintenanceOnce(time.Hour, 10000)

			inst, err := o.resolveInstanceForTab("tab-1")
			if err != nil {
				t.Fatalf("resolveInstanceForTab: %v", err)
			}
			if inst.ID != attached.ID {
				t.Errorf("resolved instance = %q, want %q", inst.ID, attached.ID)
			}
			if got := unexpectedAuth.Load(); got != 0 {
				t.Errorf("requests with unexpected auth = %d, want 0", got)
			}
		})
	}
}

// Right after a tick an authorised caller can still act on an open tab, and an
// unknown tab id is answered with a not-found after one question per instance.
func TestTabActionAfterMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tabID       string
		wantStatus  int
		wantActions int32
	}{
		{name: "open tab", tabID: "tab-1", wantStatus: http.StatusOK, wantActions: 1},
		{name: "unknown tab", tabID: "tab-unknown", wantStatus: http.StatusNotFound, wantActions: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alwaysAlive(t)
			o := NewOrchestrator(t.TempDir())
			o.childAuthToken = maintenanceTestToken

			var lookups, actions, refused atomic.Int32
			serve := func(tabs string) *httptest.Server {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") != "Bearer "+maintenanceTestToken {
						refused.Add(1)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/tabs":
						lookups.Add(1)
						_, _ = w.Write([]byte(tabs))
					case r.Method == http.MethodPost && r.URL.Path == "/tabs/tab-1/action":
						actions.Add(1)
						_, _ = w.Write([]byte(`{"success":true}`))
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusTeapot)
					}
				}))
				t.Cleanup(srv.Close)
				return srv
			}
			// Two instances, so the single-running-instance shortcut cannot answer.
			addLaunchedInstance(o, "inst_a", serve(`{"tabs":[{"id":"tab-1"}]}`).URL)
			addLaunchedInstance(o, "inst_b", serve(`{"tabs":[]}`).URL)
			o.instanceMgr.Locator.Register("tab-1", "inst_a")

			o.runMaintenanceOnce(time.Hour, 10000)

			req := httptest.NewRequest(http.MethodPost, "/tabs/"+tc.tabID+"/action", strings.NewReader(`{"kind":"click","ref":"e1"}`))
			req.Header.Set("Content-Type", "application/json")
			req.SetPathValue("id", tc.tabID)
			w := httptest.NewRecorder()
			o.proxyTabRequest(w, req)

			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d; body %s", w.Code, tc.wantStatus, w.Body.String())
			}
			if got := actions.Load(); got != tc.wantActions {
				t.Errorf("actions received = %d, want %d", got, tc.wantActions)
			}
			if got := lookups.Load(); got > 2 {
				t.Errorf("tab lookups = %d, want at most one per instance", got)
			}
			if got := refused.Load(); got != 0 {
				t.Errorf("refused requests = %d, want 0", got)
			}
		})
	}
}
