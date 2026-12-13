package launch

// RestartExitCode is the code layerdeck run exits with on Windows after
// the daemon updated its binary: layerdeck-bg.exe then starts the new one
// at once, where any other failure waits a minute. On Linux and macOS the
// daemon executes the new binary in its own place instead. 75 is
// EX_TEMPFAIL.
const RestartExitCode = 75
