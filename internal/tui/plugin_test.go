package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestEncodeKeyPressPreservesControlBytesAndModifiers(t *testing.T) {
	cases := []struct {
		name string
		msg  tea.KeyPressMsg
		want string
	}{
		{"ctrl backslash", tea.KeyPressMsg{Code: '\\', Mod: tea.ModCtrl}, "\x1c"},
		{"ctrl close bracket", tea.KeyPressMsg{Code: ']', Mod: tea.ModCtrl}, "\x1d"},
		{"ctrl caret", tea.KeyPressMsg{Code: '^', Mod: tea.ModCtrl}, "\x1e"},
		{"ctrl underscore", tea.KeyPressMsg{Code: '_', Mod: tea.ModCtrl}, "\x1f"},
		{"ctrl at", tea.KeyPressMsg{Code: '@', Mod: tea.ModCtrl}, "\x00"},
		{"ctrl a", tea.KeyPressMsg{Code: 'a', Mod: tea.ModCtrl}, "\x01"},
		{"ctrl shift A", tea.KeyPressMsg{Code: 'A', Mod: tea.ModCtrl}, "\x01"},
		{"ctrl question", tea.KeyPressMsg{Code: '?', Mod: tea.ModCtrl}, "\x7f"},
		{"ctrl alt backslash", tea.KeyPressMsg{Code: '\\', Mod: tea.ModCtrl | tea.ModAlt}, "\x1b\x1c"},
		{"ctrl shift a", tea.KeyPressMsg{Code: 'a', Mod: tea.ModCtrl | tea.ModShift}, "\x1b[27;6;97~"},
		{"ctrl slash", tea.KeyPressMsg{Code: '/', Mod: tea.ModCtrl}, "\x1b[27;5;47~"},
		{"ctrl unicode", tea.KeyPressMsg{Code: 'é', Mod: tea.ModCtrl}, "\x1b[27;5;233~"},

		{"enter", tea.KeyPressMsg{Code: tea.KeyEnter}, "\r"},
		{"shift enter", tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift}, "\x1b[27;2;13~"},
		{"ctrl enter", tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl}, "\x1b[27;5;13~"},
		{"alt enter", tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt}, "\x1b\r"},
		{"ctrl shift enter", tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl | tea.ModShift}, "\x1b[27;6;13~"},

		{"tab", tea.KeyPressMsg{Code: tea.KeyTab}, "\t"},
		{"shift tab", tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}, "\x1b[Z"},
		{"ctrl tab", tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModCtrl}, "\x1b[27;5;9~"},
		{"ctrl shift tab", tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModCtrl | tea.ModShift}, "\x1b[27;6;9~"},
		{"alt tab", tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModAlt}, "\x1b[27;3;9~"},

		{"backspace", tea.KeyPressMsg{Code: tea.KeyBackspace}, "\x7f"},
		{"shift backspace", tea.KeyPressMsg{Code: tea.KeyBackspace, Mod: tea.ModShift}, "\x1b[27;2;127~"},
		{"ctrl backspace", tea.KeyPressMsg{Code: tea.KeyBackspace, Mod: tea.ModCtrl}, "\x1b[27;5;127~"},
		{"alt backspace", tea.KeyPressMsg{Code: tea.KeyBackspace, Mod: tea.ModAlt}, "\x1b\x7f"},

		{"space", tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}, " "},
		{"shift space", tea.KeyPressMsg{Code: tea.KeySpace, Mod: tea.ModShift}, "\x1b[27;2;32~"},
		{"ctrl space", tea.KeyPressMsg{Code: tea.KeySpace, Mod: tea.ModCtrl}, "\x00"},
		{"alt space", tea.KeyPressMsg{Code: tea.KeySpace, Mod: tea.ModAlt}, "\x1b "},
		{"ctrl alt space", tea.KeyPressMsg{Code: tea.KeySpace, Mod: tea.ModCtrl | tea.ModAlt}, "\x1b\x00"},
		{"ctrl shift space", tea.KeyPressMsg{Code: tea.KeySpace, Mod: tea.ModCtrl | tea.ModShift}, "\x1b[27;6;32~"},

		{"f1", tea.KeyPressMsg{Code: tea.KeyF1}, "\x1bOP"},
		{"shift f1", tea.KeyPressMsg{Code: tea.KeyF1, Mod: tea.ModShift}, "\x1b[1;2P"},
		{"ctrl f1", tea.KeyPressMsg{Code: tea.KeyF1, Mod: tea.ModCtrl}, "\x1b[1;5P"},
		{"alt f1", tea.KeyPressMsg{Code: tea.KeyF1, Mod: tea.ModAlt}, "\x1b[1;3P"},
		{"ctrl shift f4", tea.KeyPressMsg{Code: tea.KeyF4, Mod: tea.ModCtrl | tea.ModShift}, "\x1b[1;6S"},
		{"shift f5", tea.KeyPressMsg{Code: tea.KeyF5, Mod: tea.ModShift}, "\x1b[15;2~"},
		{"ctrl alt f12", tea.KeyPressMsg{Code: tea.KeyF12, Mod: tea.ModCtrl | tea.ModAlt}, "\x1b[24;7~"},

		{"up", tea.KeyPressMsg{Code: tea.KeyUp}, "\x1b[A"},
		{"shift up", tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModShift}, "\x1b[1;2A"},
		{"ctrl shift right", tea.KeyPressMsg{Code: tea.KeyRight, Mod: tea.ModCtrl | tea.ModShift}, "\x1b[1;6C"},
		{"home", tea.KeyPressMsg{Code: tea.KeyHome}, "\x1b[H"},
		{"ctrl end", tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl}, "\x1b[1;5F"},
		{"insert", tea.KeyPressMsg{Code: tea.KeyInsert}, "\x1b[2~"},
		{"shift delete", tea.KeyPressMsg{Code: tea.KeyDelete, Mod: tea.ModShift}, "\x1b[3;2~"},
		{"ctrl alt pgup", tea.KeyPressMsg{Code: tea.KeyPgUp, Mod: tea.ModCtrl | tea.ModAlt}, "\x1b[5;7~"},
		{"alt pgdown", tea.KeyPressMsg{Code: tea.KeyPgDown, Mod: tea.ModAlt}, "\x1b[6;3~"},

		{"escape", tea.KeyPressMsg{Code: tea.KeyEscape}, "\x1b"},
		{"alt escape", tea.KeyPressMsg{Code: tea.KeyEscape, Mod: tea.ModAlt}, "\x1b[27;3;27~"},
		{"a", tea.KeyPressMsg{Code: 'a', Text: "a"}, "a"},
		{"shifted text", tea.KeyPressMsg{Code: 'a', Mod: tea.ModShift, ShiftedCode: 'A', Text: "A"}, "A"},
		{"shifted code", tea.KeyPressMsg{Code: 'a', Mod: tea.ModShift, ShiftedCode: 'A'}, "A"},
		{"alt x", tea.KeyPressMsg{Code: 'x', Text: "x", Mod: tea.ModAlt}, "\x1bx"},
		{"alt code", tea.KeyPressMsg{Code: 'x', Mod: tea.ModAlt}, "\x1bx"},
		{"unicode", tea.KeyPressMsg{Code: '你', Text: "你"}, "你"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(encodeKeyPress(tc.msg)); got != tc.want {
				t.Fatalf("encodeKeyPress(%+v) = %q, want %q", tc.msg, got, tc.want)
			}
		})
	}
}
