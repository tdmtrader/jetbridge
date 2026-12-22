// Command jb-launcher is the launcher: the entrypoint of a step pod's main
// container in the JetBridge runtime.
//
// A step pod is the pod that runs one step's container. Web never execs into
// it; the container's command is in the pod spec, and what the step needs
// beyond that (today, its stdin) arrives through the step envelope, a small
// document the launcher pulls from web before it starts the step's process.
// An init container puts this binary into an emptyDir shared with the main
// container, whose command is then
//
//	/jb/jb-launcher [flags] -- <command> [args...]
//
// That init container runs the launcher too, from the jetbridge image, as
//
//	jb-launcher install --to=<path> [--trust-anchor-file=<path>] [--open-dir=<dir>]
//
// which copies the binary to where main runs it, writes the step channel
// trust anchor it was given in JB_STEP_CA to a file main can read and not
// change, and opens the answer directory to whatever user the step runs as.
// It needs no shell and no tool of the image's (install.go).
//
// The launcher does four things and nothing else:
//
//   - fetch the step envelope (when --envelope-url is set), authenticating
//     with the pod's projected token and retrying connection errors and 5xx
//     responses until --envelope-timeout. Over https it speaks TLS 1.3 and
//     verifies the web against --ca-file, the step channel trust anchor the
//     pod was created with; a certificate that anchor does not accept ends
//     the fetch at once, by name, since the anchor will not change. A
//     redirect is never followed;
//   - start the command in its own process group, feeding it the envelope's
//     stdin, optionally capturing its stdout to --stdout-file;
//   - forward SIGTERM and SIGINT to that process group, escalating to
//     SIGKILL after --kill-grace, so that a pod deletion ends the step's
//     whole tree and not just its leader;
//   - exit with the command's exit code (128+signal when it died by signal)
//     and leave a one-line JSON record in the container's termination
//     message for web to read back. The record names, as stopped_by, the
//     first termination signal the launcher forwarded before the command's
//     exit was collected: a command that traps the signal and exits 0 was
//     still told to stop, and only the launcher knows it.
//
// Exit codes 125, 126 and 127 are reserved for the launcher's own failures,
// in the convention of docker run and the POSIX shells: 127 when the command
// was not found, 126 when it could not be executed, 125 for everything else
// (bad usage, envelope fetch failure, exec failure). A command that could
// not be started, or not set up once its envelope was served (stdin staged,
// stdout file opened), still leaves the termination record, with that code
// (it did not run). A launcher sent for an envelope that exits without one
// -- the fetch gave up or was refused, the token or CA could not be read,
// the pod's termination signal ended the fetch -- leaves the record too,
// marked envelope_never_received, with 125 or 128 plus that signal: the web
// may have recorded the start, and the record is what says the command never
// ran. A launcher with no envelope to fetch that fails before the command
// (bad usage) leaves none. Any other code is the step's.
//
// The signal handlers are installed before the token is read, so a SIGTERM
// at any point before the envelope arrives -- the token read, the fetch, a
// backoff -- never kills the launcher by default action: it ends the wait
// and leaves the never-received record.
//
// The binary is stdlib-only and built static (CGO_ENABLED=0) because it runs
// inside the step's image, whatever that image contains.
package launcher
