package bridgekit

import (
	"testing"

	"github.com/pinchtab/pinchtab/internal/bridge"
	"github.com/pinchtab/pinchtab/internal/config"
)

// tabForwardBridge has the optional tab methods that are not on
// bridge.BridgeAPI, so embedding it in the adapter does not expose them.
type tabForwardBridge struct {
	bridge.BridgeAPI
}

func (*tabForwardBridge) CurrentTabID() string { return "current" }

func TestBridgeAdapterForwardsCurrentTabID(t *testing.T) {
	adapter := NewBridgeAdapter(&tabForwardBridge{}, &config.RuntimeConfig{})
	if got := adapter.CurrentTabID(); got != "current" {
		t.Fatalf("CurrentTabID = %q, want %q", got, "current")
	}
}
