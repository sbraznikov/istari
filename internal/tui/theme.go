package tui

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// Role is a color role of spec section 10.5: a component refers to a role,
// and the theme sets the role's color.
type Role string

// The color roles of spec section 10.5.
const (
	RoleBg      Role = "bg"
	RoleSurface Role = "surface"
	RoleBorder  Role = "border"
	RoleText    Role = "text"
	RoleTextDim Role = "text_dim"
	RoleAccent  Role = "accent"
	RoleOK      Role = "ok"
	RoleWarn    Role = "warn"
	RoleErr     Role = "err"
	RoleReview  Role = "review"
	RoleInfo    Role = "info"
	RoleNote    Role = "note"
)

// Roles returns the 12 color roles in the order of the table in spec
// section 10.5.
func Roles() []Role {
	return []Role{RoleBg, RoleSurface, RoleBorder, RoleText, RoleTextDim, RoleAccent, RoleOK, RoleWarn, RoleErr, RoleReview, RoleInfo, RoleNote}
}

// Color is the value of a role: "#rrggbb", a terminal color number
// "0"-"255" or ColorDefault (spec section 10.5).
type Color string

// ColorDefault is the color of a role that the TUI does not set: the
// terminal shows its own foreground or background color (spec section 10.5).
const ColorDefault Color = "default"

// Theme gives each color role a color. A theme changes only colors
// (spec section 10.5).
type Theme struct {
	Name   string
	Colors map[Role]Color
}

// BuiltinNames returns the names of the built-in themes; the first one is
// the default (spec section 10.5).
func BuiltinNames() []string {
	return []string{"terminal", "istari-dark", "istari-light"}
}

// Builtin returns the built-in theme with the name name; ok reports whether
// there is one.
func Builtin(name string) (th Theme, ok bool) {
	colors, ok := builtinColors(name)
	if !ok {
		return Theme{}, false
	}
	return Theme{Name: name, Colors: colors}, true
}

// builtinColors returns a new map each time, so that a caller can change
// its theme without a change to the built-in one.
func builtinColors(name string) (map[Role]Color, bool) {
	switch name {
	case "terminal":
		// The terminal's 16 colors, and its own background and foreground,
		// so that the TUI matches the theme the user has already configured
		// in the terminal.
		return map[Role]Color{
			RoleBg: ColorDefault, RoleSurface: "8", RoleBorder: "8",
			RoleText: ColorDefault, RoleTextDim: "8", RoleAccent: "12",
			RoleOK: "2", RoleWarn: "3", RoleErr: "1",
			RoleReview: "5", RoleInfo: "6", RoleNote: "11",
		}, true
	case "istari-dark":
		// The palette of docs/tui/mockups.html.
		return map[Role]Color{
			RoleBg: "#14161b", RoleSurface: "#262b36", RoleBorder: "#303644",
			RoleText: "#d7dae0", RoleTextDim: "#8b93a1", RoleAccent: "#8ab4ff",
			RoleOK: "#8fd694", RoleWarn: "#e6c36a", RoleErr: "#f08a8a",
			RoleReview: "#c3a6ff", RoleInfo: "#7fd6d0", RoleNote: "#f0a875",
		}, true
	case "istari-light":
		// The istari-dark palette with light backgrounds and darker hues.
		return map[Role]Color{
			RoleBg: "#f6f7f9", RoleSurface: "#e4e7ed", RoleBorder: "#c9ced8",
			RoleText: "#1f2329", RoleTextDim: "#5c6370", RoleAccent: "#2f6fdb",
			RoleOK: "#2e8540", RoleWarn: "#946200", RoleErr: "#c62828",
			RoleReview: "#7a4fd1", RoleInfo: "#0f7c76", RoleNote: "#b35a00",
		}, true
	}
	return nil, false
}

// ListedTheme is a theme that ListThemes found. Theme.Name is set also when
// Err tells why a custom theme does not load.
type ListedTheme struct {
	Theme  Theme
	Custom bool
	Err    error
}

// ListThemes returns the built-in themes, then the custom themes in dir, the
// <name>.toml files, sorted. A missing dir has no custom themes. When dir
// cannot be searched, the list has the built-in themes and err tells why.
func ListThemes(dir string) (list []ListedTheme, err error) {
	for _, name := range BuiltinNames() {
		th, _ := Builtin(name) // a name from BuiltinNames is always found
		list = append(list, ListedTheme{Theme: th})
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.toml"))
	if err != nil {
		return list, err
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".toml")
		th, err := LoadTheme(dir, name)
		th.Name = name
		list = append(list, ListedTheme{Theme: th, Custom: true, Err: err})
	}
	return list, nil
}

// LoadTheme returns the theme with the name name: a built-in theme, or the
// custom theme in the file dir/<name>.toml (spec section 10.5).
func LoadTheme(dir, name string) (Theme, error) {
	if th, ok := Builtin(name); ok {
		return th, nil
	}
	path := filepath.Join(dir, name+".toml")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return Theme{}, fmt.Errorf("no theme %s: give a built-in theme (%s) or write %s", name, strings.Join(BuiltinNames(), ", "), path)
	}
	return LoadThemeFile(path)
}

// LoadThemeFile reads a custom theme from the file path; the theme's name is
// the file name without ".toml". Each key is a role with a color, "#rrggbb",
// a terminal color number 0-255 or "default". With
// extends = "<built-in theme>" the file sets only the roles it overrides;
// without it, the file sets all 12.
func LoadThemeFile(path string) (Theme, error) {
	name := strings.TrimSuffix(filepath.Base(path), ".toml")
	var keys map[string]any
	if _, err := toml.DecodeFile(path, &keys); err != nil {
		return Theme{}, fmt.Errorf("theme %s: %v", name, err)
	}
	th := Theme{Name: name, Colors: map[Role]Color{}}
	if v, ok := keys["extends"]; ok {
		base, isString := v.(string)
		colors, found := builtinColors(base)
		if !isString || !found {
			return Theme{}, fmt.Errorf("theme %s: extends %v is not a built-in theme (%s)", name, v, strings.Join(BuiltinNames(), ", "))
		}
		th.Colors = colors
		delete(keys, "extends")
	}
	var errs []error
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		if !slices.Contains(Roles(), Role(k)) {
			errs = append(errs, fmt.Errorf("theme %s: %s is not a color role", name, k))
			continue
		}
		c, err := parseColor(keys[k])
		if err != nil {
			errs = append(errs, fmt.Errorf("theme %s: %s: %v", name, k, err))
			continue
		}
		th.Colors[Role(k)] = c
	}
	for _, r := range Roles() {
		if _, ok := th.Colors[r]; !ok {
			errs = append(errs, fmt.Errorf("theme %s: role %s has no color; set it or extend a built-in theme", name, r))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return Theme{}, err
	}
	return th, nil
}

var hexRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// parseColor accepts "#rrggbb", a terminal color number 0-255 as an
// integer or a string, or "default".
func parseColor(v any) (Color, error) {
	switch v := v.(type) {
	case string:
		if v == string(ColorDefault) {
			return ColorDefault, nil
		}
		if hexRe.MatchString(v) {
			return Color(strings.ToLower(v)), nil
		}
		if n, err := strconv.Atoi(v); err == nil {
			return parseColor(int64(n))
		}
	case int64:
		if v >= 0 && v <= 255 {
			return Color(strconv.FormatInt(v, 10)), nil
		}
	}
	return "", fmt.Errorf("%v is not a color: give \"#rrggbb\", a terminal color number 0-255 or \"default\"", v)
}

// inboxTheme uses the approved terminal palette for the default dark theme.
func inboxTheme(th Theme) Theme {
	if th.Name != "" && th.Name != "istari-dark" && th.Name != "terminal" {
		return th
	}
	return Theme{Name: "inbox", Colors: map[Role]Color{
		RoleBg: "#101010", RoleSurface: "#0e2b28", RoleBorder: "#333333", RoleText: "#eeeeee", RoleTextDim: "#aaaaaa", RoleAccent: "#2dd4bf", RoleWarn: "#ffb224", RoleOK: "#4ade80", RoleErr: "#ff8080", RoleReview: "#2dd4bf", RoleInfo: "#2dd4bf", RoleNote: "#ffb224",
	}}
}
