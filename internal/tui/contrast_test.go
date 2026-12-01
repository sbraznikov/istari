package tui_test

import (
	"slices"
	"testing"

	"github.com/sbraznikov/istari/internal/tui"
)

// The ratios below are the well-known WCAG values: #777777 on white is
// 4.48:1, #767676 on white is 4.54:1.

func TestCheckThemeWarnsWhenTextContrastIsBelowFourAndAHalf(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTheme(t, dir, "pale", "extends = \"istari-light\"\nbg = \"#ffffff\"\ntext = \"#777777\"\ntext_dim = \"#767676\"\n")
	th, err := tui.LoadTheme(dir, "pale")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"text on bg: contrast 4.48:1 is below 4.5:1"}
	if got := tui.CheckTheme(th); !slices.Equal(got, want) {
		t.Errorf("CheckTheme = %q, want %q", got, want)
	}
}

func TestCheckThemeWarnsForDimmedTextToo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTheme(t, dir, "pale", "extends = \"istari-light\"\nbg = \"#ffffff\"\ntext = \"#000000\"\ntext_dim = \"#777777\"\n")
	th, err := tui.LoadTheme(dir, "pale")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"text_dim on bg: contrast 4.48:1 is below 4.5:1"}
	if got := tui.CheckTheme(th); !slices.Equal(got, want) {
		t.Errorf("CheckTheme = %q, want %q", got, want)
	}
}

func TestTheBuiltinRGBThemesHaveEnoughContrast(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"istari-dark", "istari-light"} {
		th, _ := tui.Builtin(name)
		if got := tui.CheckTheme(th); len(got) != 0 {
			t.Errorf("CheckTheme(%s) = %q, want no warnings", name, got)
		}
	}
}

func TestCheckThemeSaysWhenATerminalColorNumberCannotBeChecked(t *testing.T) {
	t.Parallel()
	th, _ := tui.Builtin("terminal")
	want := []string{
		"text on bg: contrast not checked: a terminal color number has no fixed RGB value",
		"text_dim on bg: contrast not checked: a terminal color number has no fixed RGB value",
	}
	if got := tui.CheckTheme(th); !slices.Equal(got, want) {
		t.Errorf("CheckTheme(terminal) = %q, want %q", got, want)
	}
}
