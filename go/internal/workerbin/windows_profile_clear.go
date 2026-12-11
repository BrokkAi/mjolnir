package workerbin

// workerCommandClearWindowsProfile removes staged configuration without
// removing protected native state.
type workerCommandClearWindowsProfile struct {
	home      string
	clear     []string
	protected []string
}
