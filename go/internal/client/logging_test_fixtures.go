package client

// CloseFileForTest closes the descriptor of the log's current segment, which
// the log worker otherwise holds until the process exits. A test that removes
// the directory the log is in needs it on Windows, which does not delete an
// open file. Call it after Close, once nothing logs any more: the worker owns
// the descriptor, and a line written afterwards is dropped with a diagnostic.
func (l *ControllerLog) CloseFileForTest() error {
	if open := l.file.file.file; open != nil {
		return open.Close()
	}
	return nil
}
