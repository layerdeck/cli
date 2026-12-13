package screen

import (
	tea "charm.land/bubbletea/v2"
)

// Run shows the screen in this terminal until the person quits.
func Run(d Deps, color bool) error {
	_, err := tea.NewProgram(New(d, color)).Run()
	return err
}
