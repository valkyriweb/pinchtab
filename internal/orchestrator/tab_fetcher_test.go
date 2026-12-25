package orchestrator

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pinchtab/pinchtab/internal/bridge"
)

// Instances refuse /tabs without a token. The tab cache is emptied and refilled
// on every maintenance tick, so a refill that forgets the token leaves it empty
// and makes the instance log a refused request each time.
func TestRunMaintenanceOnceRefillsTabCacheFromInstanceThatNeedsAToken(t *testing.T) {
	for _, tc := range []struct {
		name          string
		childToken    string
		instanceToken string
		want          string
	}{
		{name: "launched instance", childToken: "child-token", want: "Bearer child-token"},
		{name: "attached instance", childToken: "child-token", instanceToken: "attached-token", want: "Bearer attached-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alwaysAlive(t)
			o := NewOrchestrator(t.TempDir())
			o.childAuthToken = tc.childToken

			var refused atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != tc.want {
					refused.Add(1)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"tabs":[{"id":"tab-1","url":"about:blank"}]}`))
			}))
			t.Cleanup(srv.Close)
			o.client = srv.Client()

			inst := &InstanceInternal{
				Instance:  bridge.Instance{ID: "inst_a", Status: "running", URL: srv.URL},
				URL:       srv.URL,
				authToken: tc.instanceToken,
				cmd:       &mockCmd{pid: 1, isAlive: true},
			}
			o.instances["inst_a"] = inst
			o.syncInstanceToManager(&inst.Instance)

			o.runMaintenanceOnce(time.Hour, 10000)

			if got := refused.Load(); got != 0 {
				t.Errorf("instance refused %d request(s) without the right token, want 0", got)
			}
			if got := o.instanceMgr.Locator.CacheSize(); got != 1 {
				t.Errorf("cached tabs after maintenance = %d, want 1", got)
			}
		})
	}
}
