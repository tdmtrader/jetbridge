package steps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/concourse/concourse/atc/worker/jetbridge"
	"github.com/creack/pty"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// localExecutor runs real commands on the host. root optionally supplies a
// resource image and a filesystem for tar's pod-absolute paths; present models
// which containers exist. With client, destinations and tar mount paths are
// resolved against actual pod objects. These options do not record calls. Kubernetes scheduling,
// mount namespaces and the remote exec transport still require cluster tests.
type localExecutor struct {
	root           string
	failure        string
	present        map[string]bool
	client         kubernetes.Interface
	supervisorRoot string
}

// finishPausePod is the kubelet's half of a pause container's end: with no
// kubelet here, the status it would publish is published through the status
// subresource. Without a client there is no Pod to update, and nothing runs.
func (l localExecutor) finishPausePod(ctx context.Context, namespace, podName string) error {
	if l.client == nil {
		return nil
	}
	pods := l.client.CoreV1().Pods(namespace)
	pod, err := pods.Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	terminated := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}
	statuses := pod.Status.ContainerStatuses[:0:0]
	sawMain := false
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "main" {
			status.State, status.Ready, sawMain = terminated, false, true
		}
		statuses = append(statuses, status)
	}
	if !sawMain {
		statuses = append(statuses, corev1.ContainerStatus{Name: "main", State: terminated})
	}
	pod.Status.ContainerStatuses = statuses
	pod.Status.Phase = corev1.PodSucceeded
	_, err = pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{})
	return err
}

func (l localExecutor) ExecInPod(
	ctx context.Context, namespace, podName string, container string, command []string,
	stdin io.Reader, stdout, stderr io.Writer, tty bool, attrs jetbridge.ExecAttrs,
) error {
	// The exec that ends a finished Run task's pause container signals PID 1.
	// On this host that is not a pause shell -- in a CI task it is the
	// launcher, and the signal ends the brine job -- so it is never run. What
	// a kubelet would make of it is written instead: main terminated with 0,
	// the Pod Succeeded.
	if jetbridge.IsPausePodFinish(command, attrs) {
		return l.finishPausePod(ctx, namespace, podName)
	}
	if l.failure != "" {
		return errors.New(l.failure)
	}
	if l.present != nil && !l.present[container] {
		return fmt.Errorf("container %q not found in pod (has: %s)", container, strings.Join(sortedKeys(l.present), ", "))
	}
	if len(command) == 0 {
		return fmt.Errorf("empty command")
	}
	var pod *corev1.Pod
	if l.client != nil {
		var err error
		pod, err = l.client.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		found := false
		for _, c := range pod.Spec.Containers {
			found = found || c.Name == container
		}
		if !found {
			return fmt.Errorf("container %q does not exist in pod %q", container, podName)
		}
	}
	args := append([]string(nil), command...)
	if err := scopeSupervisor(args, l.supervisorRoot); err != nil {
		return err
	}
	if l.root != "" {
		program := filepath.Join(l.root, filepath.Clean("/"+args[0]))
		if _, err := os.Stat(program); err == nil {
			args[0] = program
		}
		for i := 1; i < len(args); i++ {
			if command[i-1] == "-C" {
				args[i] = filepath.Join(l.root, filepath.Clean("/"+args[i]))
				if err := os.MkdirAll(args[i], 0o755); err != nil {
					return fmt.Errorf("prepare %q: %w", args[i], err)
				}
			}
		}
	}
	if pod != nil {
		for i := 1; i < len(args); i++ {
			if command[i-1] == "-C" {
				var err error
				args[i], err = podHostDir(pod, podName, command[i])
				if err != nil {
					return err
				}
				if err := os.MkdirAll(args[i], 0o755); err != nil {
					return err
				}
			}
		}
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1")
	cmd.WaitDelay = 2 * time.Second
	// Cancellation kills descendants too, including a supervisor's log tail.
	// Every command owns a process group (or, for a PTY, a new session).
	cleanup := func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.Cancel = cleanup
	defer func() { _ = cleanup() }()
	// Past here the command is started, as a kubelet starts it once it has
	// accepted the exec.
	if attrs.Accepted != nil {
		attrs.Accepted()
	}
	if tty {
		// pty.Start establishes the session and controlling terminal itself.
		terminal, err := pty.Start(cmd)
		if err != nil {
			return fmt.Errorf("allocate pty: %w", err)
		}
		defer terminal.Close()
		if stdin != nil {
			go func() {
				_, _ = io.Copy(terminal, stdin)
				// End canonical input, including a final line without a newline.
				_, _ = terminal.Write([]byte{4, 4})
			}()
		}
		if stdout == nil {
			stdout = io.Discard
		}
		drained := make(chan struct{})
		go func() { _, _ = io.Copy(stdout, terminal); close(drained) }()
		err = cmd.Wait()
		_ = cleanup()
		<-drained
		return execExitError(ctx, err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var captured bytes.Buffer
	if stderr == nil {
		stderr = &captured
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err := execExitError(ctx, cmd.Run())
	if err != nil && captured.Len() > 0 {
		return fmt.Errorf("exec %v: %w: %s", command, err, strings.TrimSpace(captured.String()))
	}
	return err
}

const supervisorStateDirectory = "supervisor"

// resourceStatePrefix is where a resource command's session keeps its state,
// including an exact resource command's exit journal.
const resourceStatePrefix = "/tmp/concourse-resource-"

// scopeSupervisor maps the pod's /tmp state into an owned fixture workspace.
// Preserve the production-generated basename (process ID and command hash, or
// execution identity), and the rest of the script byte-for-byte. A resource
// session names its state as an argument rather than in a script header; both
// spellings land in the same directory, so the journal a resource session
// writes is the one a later read or cancel script finds. Never inspect or
// delete host state.
func scopeSupervisor(args []string, root string) error {
	if root == "" {
		return nil
	}
	for i, arg := range args {
		if !strings.HasPrefix(arg, resourceStatePrefix) {
			continue
		}
		if filepath.Dir(arg) != "/tmp" || filepath.Clean(arg) != arg || strings.ContainsAny(arg, "'\r\n") {
			return fmt.Errorf("unsafe resource state mapping %q into %q", arg, root)
		}
		args[i] = filepath.Join(root, supervisorStateDirectory, filepath.Base(arg))
	}
	if len(args) != 3 || args[0] != "sh" || args[1] != "-c" || !strings.HasPrefix(args[2], "S=") {
		return nil
	}
	header, body, ok := strings.Cut(args[2], "\n")
	if !ok || !strings.HasPrefix(header, "S='") || !strings.HasSuffix(header, "'") {
		return fmt.Errorf("unsupported supervisor state assignment %q", header)
	}
	state := header[3 : len(header)-1]
	if !filepath.IsAbs(root) || filepath.Clean(root) == "/" ||
		filepath.Dir(state) != "/tmp" || filepath.Clean(state) != state || strings.ContainsAny(state, "'\r\n") {
		return fmt.Errorf("unsafe supervisor state mapping %q into %q", state, root)
	}
	mapped := filepath.Join(root, supervisorStateDirectory, filepath.Base(state))
	args[2] = "S='" + strings.ReplaceAll(mapped, "'", "'\\''") + "'\n" + body
	return nil
}

func execExitError(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return &jetbridge.ExecExitError{ExitCode: exitErr.ExitCode()}
	}
	return err
}
