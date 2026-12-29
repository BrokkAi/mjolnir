package worker

// Linux shows the same user every process's environment unless the process
// is not dumpable, and a runner with CAP_SYS_PTRACE reads even that one. So
// the writer carries no marker, which is what the drain sees of a hidden one.
func hiddenWriterEnvironment(string) []string { return nil }
