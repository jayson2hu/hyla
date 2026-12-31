package settings

import (
	"runtime"
	"testing"

	"github.com/egoist/mygo/ui"
)

// TestKeyCombo checks the shortcut the window shows while recording: the
// system's own spelling of a combination, and nothing for keys that type alone.
func TestKeyCombo(t *testing.T) {
	tests := []struct {
		name            string
		mods            ui.Modifiers
		key             ui.Key
		mac, everywhere string
	}{
		{"the shortcut modifier and shift", ui.Cmd | ui.Shift, ui.KeyP, "⇧⌘P", "Ctrl+Shift+P"},
		{"control and alt", ui.Ctrl | ui.Alt, ui.KeyK, "⌃⌥K", "Ctrl+Alt+K"},
		{"a function key with a modifier", ui.Cmd, ui.KeyF5, "⌘F5", "Ctrl+F5"},
		{"a function key alone", 0, ui.KeyF5, "", ""},
		{"a key typed alone", 0, ui.KeyA, "", ""},
		{"a letter with shift alone", ui.Shift, ui.KeyA, "", ""},
		{"a key no shortcut names", ui.Cmd, ui.KeyUnknown, "", ""},
	}
	mac := runtime.GOOS == "darwin"
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.everywhere
			if mac {
				want = tc.mac
			}
			if got := KeyCombo(tc.mods, tc.key); got != want {
				t.Fatalf("KeyCombo(%v, %v) = %q, want %q", tc.mods, tc.key, got, want)
			}
		})
	}
}
