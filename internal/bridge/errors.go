package bridge

import (
	"errors"
	"fmt"
	"strings"
)

// ErrTabNotResponding is returned when an open tab did not answer in time while
// PinchTab attached to it. The tab stays open and may still answer later, so
// callers can retry. HTTP handlers should map this to 504 Gateway Timeout.
var ErrTabNotResponding = errors.New("tab is not responding: retry later or use another tab")

// errNoTabToEvict is returned when no tracked tab may be closed to make room.
var errNoTabToEvict = errors.New("no tabs to evict")

// TabLimitError is returned when a new tab cannot be created because the
// configured limit has been reached and either the eviction policy is "reject"
// or none of the open tabs may be closed to make room.
// HTTP handlers should map this to 429 Too Many Requests.
type TabLimitError struct {
	Current int
	Max     int
	// Stuck lists open tabs whose attach failed or has not finished. Cleanup
	// never closes them, so only an explicit close frees their slots.
	Stuck []string
}

func (e *TabLimitError) Error() string {
	msg := fmt.Sprintf("tab limit reached (%d/%d)", e.Current, e.Max)
	if len(e.Stuck) > 0 {
		msg += fmt.Sprintf(": PinchTab could not attach to %s and does not close such tabs on its own; close one by ID to free a slot", strings.Join(e.Stuck, ", "))
	}
	return msg
}

// ErrDialogBlocking is returned when a click action is blocked by a
// JavaScript dialog (alert/confirm/prompt) and no --dialog-action was provided.
type ErrDialogBlocking struct {
	DialogType    string
	DialogMessage string
}

func (e *ErrDialogBlocking) Error() string {
	return fmt.Sprintf("click blocked by JavaScript dialog (%s: %q) — use --dialog-action accept|dismiss", e.DialogType, e.DialogMessage)
}
