package tui

// Role is a color role of spec section 10.6: a component refers to a role,
// and the theme sets the role's color.
type Role string

// The color roles of spec section 10.6.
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
// section 10.6.
func Roles() []Role {
	return []Role{RoleBg, RoleSurface, RoleBorder, RoleText, RoleTextDim, RoleAccent, RoleOK, RoleWarn, RoleErr, RoleReview, RoleInfo, RoleNote}
}

// Color is the value of a role: "#rrggbb" or a terminal color number
// "0"-"255" (spec section 10.6).
type Color string

// Theme gives each color role a color. A theme changes only colors
// (spec section 10.6).
type Theme struct {
	Name   string
	Colors map[Role]Color
}

// BuiltinNames returns the names of the built-in themes; the first one is
// the default (spec section 10.6).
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
		// The terminal's 16 colors, so that the TUI matches the theme the
		// user has already configured in the terminal.
		return map[Role]Color{
			RoleBg: "0", RoleSurface: "8", RoleBorder: "8",
			RoleText: "7", RoleTextDim: "8", RoleAccent: "12",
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
