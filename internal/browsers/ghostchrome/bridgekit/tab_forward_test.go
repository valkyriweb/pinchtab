package bridgekit

import (
	"context"
	"errors"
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

func (*tabForwardBridge) TabContextWithin(wait context.Context, _ string) (*bridge.TabHandle, string, error) {
	return nil, "", wait.Err()
}

func TestBridgeAdapterForwardsCurrentTabID(t *testing.T) {
	adapter := NewBridgeAdapter(&tabForwardBridge{}, &config.RuntimeConfig{})
	if got := adapter.CurrentTabID(); got != "current" {
		t.Fatalf("CurrentTabID = %q, want %q", got, "current")
	}
}

func TestBridgeAdapterForwardsTheCallersWaitLimit(t *testing.T) {
	adapter := NewBridgeAdapter(&tabForwardBridge{}, &config.RuntimeConfig{})
	wait, giveUp := context.WithCancel(context.Background())
	giveUp()
	if _, _, err := bridge.TabContextWithin(wait, adapter, "tab"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the caller's own context error", err)
	}
}
