package cli

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/sbraznikov/istari/internal/tui"
)

// themeDir is the directory of the custom themes: themes/ next to the
// config, ~/.config/istari/themes by default (spec section 10.6).
func themeDir(opts *Options) (string, error) {
	path, err := configPath(opts)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "themes"), nil
}

func newThemeCommand(opts *Options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "theme",
		Short: "list and check the themes of istari top",
		Args:  Args(cobra.NoArgs),
	}
	cmd.AddCommand(newThemeListCommand(opts), newThemeCheckCommand())
	return cmd
}

func newThemeCheckCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "check <file>",
		Short: "validate a custom theme and warn about low text contrast",
		Args:  Args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			th, err := tui.LoadThemeFile(args[0])
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			warnings := tui.CheckTheme(th)
			for _, msg := range warnings {
				fmt.Fprintln(w, "warning:", msg)
			}
			if len(warnings) == 0 {
				fmt.Fprintf(w, "theme %s: ok\n", th.Name)
			}
			return nil
		},
	}
}

// themeRow is a theme as istari theme list shows it.
type themeRow struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`            // built-in or custom
	Error string `json:"error,omitempty"` // why a custom theme does not load
}

func newThemeListCommand(opts *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "list the built-in and the custom themes",
		Args:  Args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := themeDir(opts)
			if err != nil {
				return err
			}
			custom, err := tui.CustomThemeNames(dir)
			if err != nil {
				return err
			}
			var list []themeRow
			for _, name := range tui.BuiltinNames() {
				list = append(list, themeRow{Name: name, Kind: "built-in"})
			}
			for _, name := range custom {
				r := themeRow{Name: name, Kind: "custom"}
				if _, err := tui.LoadTheme(dir, name); err != nil {
					r.Error = err.Error()
				}
				list = append(list, r)
			}
			rows := make([][]string, 0, len(list))
			for _, r := range list {
				state := "ok"
				if r.Error != "" {
					state = "invalid"
				}
				rows = append(rows, []string{r.Name, r.Kind, state})
			}
			return render(cmd.OutOrStdout(), opts, list, []string{"THEME", "KIND", "STATE"}, rows)
		},
	}
}
